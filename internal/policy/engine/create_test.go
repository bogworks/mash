package engine

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/nats-io/jwt/v2"
	"github.com/nats-io/nkeys"

	"github.com/bogworks/mash/internal/listset"
	"github.com/bogworks/mash/internal/policyapply"
)

type fakeKeys struct{ made map[string]nkeys.KeyPair }

func (k *fakeKeys) EndpointKey(sender string, create bool) (nkeys.KeyPair, error) {
	if kp, ok := k.made[sender]; ok {
		return fresh(kp), nil
	}
	if !create {
		return nil, errors.New("no key")
	}
	kp, _ := nkeys.CreateAccount()
	if k.made == nil {
		k.made = map[string]nkeys.KeyPair{}
	}
	k.made[sender] = kp
	return fresh(kp), nil
}

// fresh is a copy of kp that the caller may wipe.
func fresh(kp nkeys.KeyPair) nkeys.KeyPair {
	seed, _ := kp.Seed()
	out, _ := nkeys.FromSeed(seed)
	return out
}

// fakeAdder answers every AddEndpoint with done: the account already carries the key.
type fakeAdder struct {
	calls int
	tok   string // the account JWT the servers agree on
}

func (f *fakeAdder) SignedFrom() string                         { return "" }
func (f *fakeAdder) AppliedNow(context.Context) (string, error) { return "", nil }
func (f *fakeAdder) AddEndpoint(context.Context, listset.EndpointTemplate) (string, bool, error) {
	f.calls++
	return f.tok, true, nil
}

type createWorld struct {
	ledger *policyapply.MemLedger
	rec    listset.Record
	ls     listset.ListSet
	rcv    []byte
	adder  *fakeAdder
	keys   *fakeKeys
	d      createDeps
}

func newCreateWorld(t *testing.T, withReceived bool) *createWorld {
	t.Helper()
	gf := listset.GroupFile{Schema: listset.GroupsSchema, Owner: "acme",
		Rules: []listset.FileRule{{Verbs: []listset.Verb{listset.Mail}, From: "dev", To: "ops"}}, Exceptions: []listset.FileException{}}
	rcv, err := json.Marshal(gf)
	if err != nil {
		t.Fatal(err)
	}
	ls, err := listset.Lower(gf, []string{"acme.dev.a", "acme.ops.b"})
	if err != nil {
		t.Fatal(err)
	}
	rec, _, err := listset.Accept(listset.Record{}, ls, rcv)
	if err != nil {
		t.Fatal(err)
	}
	d := policyapply.InForceDetail{JWT: "jwt-in-force", ListSet: &ls}
	if withReceived {
		d.Received = rcv
	}
	w := &createWorld{ledger: policyapply.NewMemLedgerWith(rec, d), rec: rec, ls: ls, rcv: rcv, adder: &fakeAdder{tok: "jwt-agreed"}, keys: &fakeKeys{}}
	w.d = createDeps{Ledger: w.ledger, Keys: w.keys, Adder: w.adder, Owner: "acme", Servers: 2,
		List: func(context.Context) ([]string, error) { return []string{"acme.dev.a", "acme.ops.b"}, nil }}
	return w
}

func TestCreateEndpointRefusals(t *testing.T) {
	ctx := context.Background()
	t.Run("generation moved", func(t *testing.T) {
		w := newCreateWorld(t, true)
		_, err := createEndpoint(ctx, w.d, "acme.dev.c", w.rec.Generation+1)
		var mv *CreateMovedError
		if !errors.As(err, &mv) || mv.Now != w.rec.Generation {
			t.Fatalf("err = %v", err)
		}
		if w.adder.calls != 0 {
			t.Error("the account was read")
		}
	})
	t.Run("pending generation", func(t *testing.T) {
		w := newCreateWorld(t, true)
		if err := w.ledger.SetPending(listset.Record{Generation: w.rec.Generation + 1}); err != nil {
			t.Fatal(err)
		}
		_, err := createEndpoint(ctx, w.d, "acme.dev.c", w.rec.Generation)
		var pe *CreatePendingError
		if !errors.As(err, &pe) || pe.Generation != w.rec.Generation+1 {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("no policy file in the ledger", func(t *testing.T) {
		w := newCreateWorld(t, false)
		_, err := createEndpoint(ctx, w.d, "acme.dev.c", w.rec.Generation)
		if !errors.Is(err, policyapply.ErrNoReceivedInForce) || !strings.Contains(err.Error(), "apply the policy file again") {
			t.Fatalf("err = %v", err)
		}
		if _, ok := w.keys.made["acme.dev.c"]; ok {
			t.Error("a key was made")
		}
	})
}

func TestCreateEndpointReplacesRecordAtSameGeneration(t *testing.T) {
	w := newCreateWorld(t, true)
	res, err := createEndpoint(context.Background(), w.d, "acme.dev.c", w.rec.Generation)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Done || res.Generation != int(w.rec.Generation) || res.Proved != 2 || res.Servers != 2 {
		t.Errorf("result %+v", res)
	}
	rec, err := w.ledger.InForce()
	if err != nil {
		t.Fatal(err)
	}
	if rec.Generation != w.rec.Generation || rec.Received != w.rec.Received {
		t.Errorf("record %+v, was %+v", rec, w.rec)
	}
	ls, ok, _ := w.ledger.InForceListSet()
	if !ok || rec.Content != listset.DigestListSet(ls) || ls.Base != w.ls.Base {
		t.Errorf("content digest or base: ok %v base %d, was %d", ok, ls.Base, w.ls.Base)
	}
	c, err := listset.Compile(ls)
	if err != nil || rec.Signed != listset.DigestCompiled(c) || len(c.Endpoints) != 3 {
		t.Errorf("signed digest, err %v, %d endpoints", err, len(c.Endpoints))
	}
	if rec.Content == w.rec.Content || rec.Signed == w.rec.Signed {
		t.Error("the digests did not change")
	}
	if jwt, _ := w.ledger.InForceJWT(); jwt != "jwt-agreed" {
		t.Errorf("the JWT of a done create is %q", jwt)
	}
	if got, _ := w.ledger.InForceReceived(); string(got) != string(w.rcv) {
		t.Error("the file in force changed")
	}
	kp, err := res.Scoped(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if pub, _ := kp.PublicKey(); pub == "" || w.keys.made["acme.dev.c"] == nil {
		t.Error("no scoped key")
	}
	// The group dev is in a rule, so the only warning could be the size one: none on a small account.
	if len(res.Warnings) != 0 {
		t.Errorf("warnings %q", res.Warnings)
	}
	// Run again: the template is in force, so the record is left as it is.
	before, _ := w.ledger.InForce()
	if _, err := createEndpoint(context.Background(), w.d, "acme.dev.c", w.rec.Generation); err != nil {
		t.Fatal(err)
	}
	if after, _ := w.ledger.InForce(); after != before {
		t.Error("the rerun changed the record")
	}
}

func TestCreateEndpointWarnsOfUncoveredGroup(t *testing.T) {
	w := newCreateWorld(t, true)
	res, err := createEndpoint(context.Background(), w.d, "acme.qa.c", w.rec.Generation)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"warning: group qa is in no rule: acme.qa.c can neither mail nor prompt, nor be mailed or prompted",
		`hint: to let it work, add to "rules" in the policy file: { "verbs": ["mail"], "from": "qa", "to": "dev" }`,
	}
	if strings.Join(res.Warnings, "\n") != strings.Join(want, "\n") {
		t.Errorf("warnings %q", res.Warnings)
	}
}

func TestCreateEndpointRefusesAChangedOtherTemplate(t *testing.T) {
	// A join never changes another template by itself. The refusal guards a list set in force that does not match the
	// file kept with it: the file here lets every group mail every group, the list set was lowered from a narrower one.
	old := listset.GroupFile{Schema: listset.GroupsSchema, Owner: "acme", Exceptions: []listset.FileException{},
		Rules: []listset.FileRule{{Verbs: []listset.Verb{listset.Mail}, From: "dev", To: "ops"}}}
	cur := listset.GroupFile{Schema: listset.GroupsSchema, Owner: "acme", Exceptions: []listset.FileException{},
		Rules: []listset.FileRule{{Verbs: []listset.Verb{listset.Mail}, From: "*", To: "*"}}}
	rcvOld, _ := json.Marshal(old)
	rcvCur, _ := json.Marshal(cur)
	ls, err := listset.Lower(old, []string{"acme.dev.a", "acme.ops.b"})
	if err != nil {
		t.Fatal(err)
	}
	rec, _, err := listset.Accept(listset.Record{}, ls, rcvOld)
	if err != nil {
		t.Fatal(err)
	}
	w := newCreateWorld(t, true)
	w.d.Ledger = policyapply.NewMemLedgerWith(rec, policyapply.InForceDetail{JWT: "j", ListSet: &ls, Received: rcvCur})
	_, err = createEndpoint(context.Background(), w.d, "acme.qa.c", rec.Generation)
	var tc *listset.TemplateChangeError
	if !errors.As(err, &tc) || len(tc.Endpoints) == 0 {
		t.Fatalf("err = %v", err)
	}
	if w.adder.calls != 0 || len(w.keys.made) != 0 {
		t.Error("the account was read or a key was made")
	}
}

// A rerun after a crash between the proved write and ReplaceInForce: the servers already agree on a record that
// carries the endpoint's key, the ledger still holds the old JWT and a list set without the endpoint. The ledger
// must end with the servers' record, not the old one.
func TestCreateEndpointRerunStoresTheAgreedJWT(t *testing.T) {
	w := newCreateWorld(t, true)
	kp, err := w.keys.EndpointKey("acme.dev.c", true)
	if err != nil {
		t.Fatal(err)
	}
	pub, _ := kp.PublicKey()
	kp.Wipe()
	acct, _ := nkeys.CreateAccount()
	apub, _ := acct.PublicKey()
	ac := jwt.NewAccountClaims(apub)
	sc := jwt.NewUserScope()
	sc.Key, sc.Role = pub, "acme.dev.c"
	ac.SigningKeys.AddScopedSigner(sc)
	tok, err := ac.Encode(acct)
	if err != nil {
		t.Fatal(err)
	}
	w.adder.tok = tok
	if old, _ := w.ledger.InForceJWT(); old != "jwt-in-force" {
		t.Fatalf("old JWT %q", old)
	}
	if _, err := createEndpoint(context.Background(), w.d, "acme.dev.c", w.rec.Generation); err != nil {
		t.Fatal(err)
	}
	got, _ := w.ledger.InForceJWT()
	if got == "jwt-in-force" || got != tok {
		t.Fatalf("the ledger kept %q, not the servers' record", got)
	}
	c, err := jwt.DecodeAccountClaims(got)
	if err != nil || !c.SigningKeys.Contains(pub) {
		t.Fatalf("the stored JWT lacks the key (err %v)", err)
	}
}
