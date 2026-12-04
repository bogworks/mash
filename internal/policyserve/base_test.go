package policyserve

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/nats-io/jwt/v2"
	"github.com/nats-io/nkeys"

	"github.com/bogworks/mash/internal/apply"
)

// baseResolver answers the applied and stored views with fixed data.
type baseResolver struct {
	applied map[string]apply.Applied
	stored  []string
}

func (r baseResolver) Lookup(context.Context, string) (string, error) { return "", nil }
func (r baseResolver) LookupAll(context.Context, string, int) ([]string, error) {
	return r.stored, nil
}
func (r baseResolver) AppliedAll(context.Context, string) (map[string]apply.Applied, error) {
	return r.applied, nil
}
func (baseResolver) Servers(context.Context) (apply.ServerSet, error) { return apply.ServerSet{}, nil }
func (baseResolver) Push(context.Context, string, []string) ([]apply.ServerAck, error) {
	return nil, nil
}

type baseWorld struct {
	iss *Issuer
	op  nkeys.KeyPair
}

func newBaseWorld(t *testing.T, servers int) *baseWorld {
	t.Helper()
	op, _ := nkeys.CreateOperator()
	acct, _ := nkeys.CreateAccount()
	trust, err := apply.NewTrust(pubOf(op), "")
	if err != nil {
		t.Fatal(err)
	}
	return &baseWorld{op: op, iss: &Issuer{Ctx: context.Background(), Account: pubOf(acct), Trust: trust, Servers: servers, Owner: "foo"}}
}

// record signs an account record with the given name (a different name is a different jti) by signer.
func (w *baseWorld) record(t *testing.T, name string, signer nkeys.KeyPair) (tok, jti string) {
	t.Helper()
	ac := jwt.NewAccountClaims(w.iss.Account)
	ac.Name = name
	tok, err := ac.Encode(signer)
	if err != nil {
		t.Fatal(err)
	}
	c, err := jwt.DecodeAccountClaims(tok)
	if err != nil {
		t.Fatal(err)
	}
	return tok, c.ID
}

func TestBaseAllServersAgree(t *testing.T) {
	w := newBaseWorld(t, 2)
	tok, jti := w.record(t, "one", w.op)
	w.iss.Resolver = baseResolver{applied: map[string]apply.Applied{"A": {JWT: tok}, "B": {JWT: tok}}}
	c, err := w.iss.current(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if c.ID != jti {
		t.Fatalf("got jti %s want %s", c.ID, jti)
	}
}

func TestBaseServersDisagree(t *testing.T) {
	w := newBaseWorld(t, 2)
	t1, j1 := w.record(t, "one", w.op)
	t2, j2 := w.record(t, "two", w.op)
	w.iss.Resolver = baseResolver{applied: map[string]apply.Applied{"SRVAAA": {Name: "alpha", JWT: t1}, "SRVBBB": {JWT: t2}}}
	_, err := w.iss.current(context.Background())
	if err == nil {
		t.Fatal("want an error")
	}
	m := err.Error()
	for _, want := range []string{"SRVAAA", "SRVBBB", "alpha", j1[:8], j2[:8], "disagree", "nothing is written", "never picks"} {
		if !strings.Contains(m, want) {
			t.Errorf("message lacks %q: %s", want, m)
		}
	}
	for _, tok := range []string{t1, t2, j1, j2} {
		if strings.Contains(m, tok) {
			t.Errorf("message holds %q", tok)
		}
	}
}

func TestBaseServerError(t *testing.T) {
	w := newBaseWorld(t, 2)
	tok, _ := w.record(t, "one", w.op)
	w.iss.Resolver = baseResolver{applied: map[string]apply.Applied{"SRVAAA": {JWT: tok}, "SRVBBB": {Name: "bravo", Err: "boom"}}}
	_, err := w.iss.current(context.Background())
	if err == nil || !strings.Contains(err.Error(), "SRVBBB") || !strings.Contains(err.Error(), "bravo") {
		t.Fatalf("want a refusal naming the server: %v", err)
	}
}

func TestBaseNoneLoadedStoredCopiesAgree(t *testing.T) {
	w := newBaseWorld(t, 2)
	tok, jti := w.record(t, "one", w.op)
	w.iss.Resolver = baseResolver{
		applied: map[string]apply.Applied{"A": {NotLoaded: true}, "B": {NotLoaded: true}},
		stored:  []string{tok, tok},
	}
	c, err := w.iss.current(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if c.ID != jti {
		t.Fatalf("got jti %s want %s", c.ID, jti)
	}
}

func TestBaseNoneLoadedStoredCopiesDiffer(t *testing.T) {
	w := newBaseWorld(t, 2)
	t1, _ := w.record(t, "one", w.op)
	t2, _ := w.record(t, "two", w.op)
	for name, stored := range map[string][]string{"differ": {t1, t2}, "empty": {t1, ""}, "none": nil} {
		w.iss.Resolver = baseResolver{applied: map[string]apply.Applied{"A": {NotLoaded: true}, "B": {NotLoaded: true}}, stored: stored}
		if _, err := w.iss.current(context.Background()); err == nil {
			t.Errorf("%s: want a refusal", name)
		}
	}
}

func TestBaseNoneLoadedStoredFailsTrust(t *testing.T) {
	w := newBaseWorld(t, 2)
	other, _ := nkeys.CreateOperator()
	tok, _ := w.record(t, "one", other)
	w.iss.Resolver = baseResolver{
		applied: map[string]apply.Applied{"A": {NotLoaded: true}, "B": {NotLoaded: true}},
		stored:  []string{tok, tok},
	}
	if _, err := w.iss.current(context.Background()); err == nil {
		t.Fatal("want a refusal")
	}
}

func TestBaseFewerAnswersThanServers(t *testing.T) {
	w := newBaseWorld(t, 3)
	tok, _ := w.record(t, "one", w.op)
	w.iss.Resolver = baseResolver{applied: map[string]apply.Applied{"A": {JWT: tok}, "B": {JWT: tok}}}
	_, err := w.iss.current(context.Background())
	if err == nil || !strings.Contains(err.Error(), "2 of 3") {
		t.Fatalf("want a refusal saying 2 of 3: %v", err)
	}
}

type errResolver struct{ baseResolver }

func (errResolver) AppliedAll(context.Context, string) (map[string]apply.Applied, error) {
	return nil, errors.New("no transport")
}

func TestBaseAppliedAllError(t *testing.T) {
	w := newBaseWorld(t, 1)
	w.iss.Resolver = errResolver{}
	if _, err := w.iss.current(context.Background()); err == nil {
		t.Fatal("want an error")
	}
}

func partialWorld(t *testing.T) (w *baseWorld, tIn, tPend, tOther, jIn, jPend, jOther string) {
	t.Helper()
	w = newBaseWorld(t, 3)
	tIn, jIn = w.record(t, "in-force", w.op)
	tPend, jPend = w.record(t, "pending", w.op)
	tOther, jOther = w.record(t, "other", w.op)
	w.iss.Partial = &PartialState{InForce: jIn, Pending: jPend}
	return
}

func TestBasePartialTakesPendingRecord(t *testing.T) {
	w, tIn, tPend, _, _, jPend, _ := partialWorld(t)
	w.iss.Resolver = baseResolver{applied: map[string]apply.Applied{"A": {JWT: tIn}, "B": {JWT: tPend}, "C": {JWT: tIn}}}
	c, err := w.iss.current(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if c.ID != jPend || !w.iss.Mixed() {
		t.Fatalf("jti %s mixed %v", c.ID, w.iss.Mixed())
	}
	// A later agreeing read clears Mixed.
	w.iss.Resolver = baseResolver{applied: map[string]apply.Applied{"A": {JWT: tPend}, "B": {JWT: tPend}, "C": {JWT: tPend}}}
	if _, err := w.iss.current(context.Background()); err != nil || w.iss.Mixed() {
		t.Fatalf("err %v mixed %v", err, w.iss.Mixed())
	}
}

func TestBasePartialThirdRecordStops(t *testing.T) {
	w, tIn, tPend, tOther, _, _, jOther := partialWorld(t)
	w.iss.Resolver = baseResolver{applied: map[string]apply.Applied{"A": {JWT: tIn}, "B": {JWT: tPend}, "SRVCCC": {JWT: tOther}}}
	_, err := w.iss.current(context.Background())
	if err == nil || !strings.Contains(err.Error(), "SRVCCC") || !strings.Contains(err.Error(), jOther[:8]) || !strings.Contains(err.Error(), "neither as in force nor as pending") {
		t.Fatalf("err = %v", err)
	}
	if w.iss.Mixed() {
		t.Fatal("mixed")
	}
}

func TestBaseDisagreeWithoutPartialStops(t *testing.T) {
	w, tIn, tPend, _, _, _, _ := partialWorld(t)
	w.iss.Partial = nil
	w.iss.Resolver = baseResolver{applied: map[string]apply.Applied{"A": {JWT: tIn}, "B": {JWT: tPend}, "C": {JWT: tIn}}}
	if _, err := w.iss.current(context.Background()); err == nil || !strings.Contains(err.Error(), "disagree") {
		t.Fatalf("err = %v", err)
	}
}

// Partial is set but no server holds the pending record: the servers disagree on records outside the pair, so stop.
func TestBasePartialNoServerHoldsPending(t *testing.T) {
	w, tIn, _, tOther, _, _, _ := partialWorld(t)
	w.iss.Resolver = baseResolver{applied: map[string]apply.Applied{"A": {JWT: tIn}, "B": {JWT: tOther}, "C": {JWT: tIn}}}
	if _, err := w.iss.current(context.Background()); err == nil || w.iss.Mixed() {
		t.Fatalf("want a stop, err = %v", err)
	}
}

func TestPerServerRows(t *testing.T) {
	w, tIn, tPend, _, jIn, jPend, _ := partialWorld(t)
	w.iss.Resolver = baseResolver{applied: map[string]apply.Applied{"B": {Name: "bravo", JWT: tPend}, "A": {JWT: tIn}, "C": {NotLoaded: true}}}
	rows, err := w.iss.PerServer(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := []ServerRecord{{"A", "", jIn[:8], true}, {"B", "bravo", jPend[:8], true}, {"C", "", "", false}}
	if len(rows) != 3 || rows[0] != want[0] || rows[1] != want[1] || rows[2] != want[2] {
		t.Fatalf("rows = %+v", rows)
	}
	w.iss.Resolver = baseResolver{applied: map[string]apply.Applied{"A": {JWT: tIn}, "B": {Err: "boom"}, "C": {JWT: tIn}}}
	if _, err := w.iss.PerServer(context.Background()); err == nil {
		t.Fatal("want a refusal")
	}
}
