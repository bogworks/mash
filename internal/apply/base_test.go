package apply

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/jwt/v2"
	"github.com/nats-io/nkeys"

	"github.com/bogworks/mash/internal/ctlkeys"
)

// tokenAt re-issues claims signed by op with the issued-at iat (Encode always stamps the present second), so a test can
// hold copies of different ages in the same second.
func tokenAt(t *testing.T, op nkeys.KeyPair, cl *jwt.AccountClaims, iat int64) string {
	t.Helper()
	tok, err := cl.Encode(op)
	if err != nil {
		t.Fatal(err)
	}
	parts := strings.Split(tok, ".")
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	m["iat"] = iat
	delete(m, "jti")
	raw, _ = json.Marshal(m)
	signing := parts[0] + "." + base64.RawURLEncoding.EncodeToString(raw)
	sig, err := op.Sign([]byte(signing))
	if err != nil {
		t.Fatal(err)
	}
	out := signing + "." + base64.RawURLEncoding.EncodeToString(sig)
	if got, err := jwt.DecodeAccountClaims(out); err != nil || got.IssuedAt != iat {
		t.Fatalf("tokenAt built an unreadable token: %v", err)
	}
	return out
}

// multi answers LookupAll with the given copies, one per server, whatever was pushed; a push replaces the copies of
// the servers in healed (the others keep the old copy: a server that missed the update).
type multi struct {
	*fake
	copies []string
	healed map[int]bool
	calls  int
	// onCall, when set, may replace the copies before the n-th LookupAll answers.
	onCall func(n int, m *multi)
}

func (m *multi) LookupAll(_ context.Context, _ string, _ int) ([]string, error) {
	m.fake.mu.Lock()
	defer m.fake.mu.Unlock()
	m.calls++
	if m.onCall != nil {
		m.onCall(m.calls, m)
	}
	out := append([]string(nil), m.copies...)
	if m.fake.pushes > 0 {
		for i := range out {
			if m.healed[i] {
				out[i] = m.fake.lastPush
			}
		}
	}
	return out, nil
}

func baseEnv(t *testing.T) (ks *ctlkeys.Authority, op nkeys.KeyPair, acct string) {
	t.Helper()
	ks, _ = setup(t)
	op, _, _ = ks.Operator()
	_, acct, _ = ks.Account()
	return
}

func TestLookupBasePicksTheNewestNotTheFirst(t *testing.T) {
	ks, op, acct := baseEnv(t)
	cl := jwt.NewAccountClaims(acct)
	old, mid, newest := tokenAt(t, op, cl, 1000), tokenAt(t, op, cl, 2000), tokenAt(t, op, cl, 3000)
	trust, _ := LoadTrust(ks)
	for _, order := range [][]string{{old, mid, newest}, {newest, old, mid}, {mid, newest, old}} {
		b, err := lookupBase(context.Background(), &multi{fake: &fake{}, copies: order}, acct, trust, 3, nil, "look up")
		if err != nil || b.token != newest {
			t.Fatalf("%v %v", err, b.token == newest)
		}
		if !strings.Contains(b.warn, "2 of 3 servers hold an older copy (iat 1970-01-01T00:16:40Z, 1970-01-01T00:33:20Z); building from the newest") {
			t.Fatalf("warn %q", b.warn)
		}
	}
	// agreement: no warning; no JWT anywhere: empty token, no error; a server with none counts as older
	b, err := lookupBase(context.Background(), &multi{fake: &fake{}, copies: []string{newest, newest}}, acct, trust, 2, nil, "x")
	if err != nil || b.token != newest || b.warn != "" {
		t.Fatalf("%v %+v", err, b)
	}
	b, err = lookupBase(context.Background(), &multi{fake: &fake{}, copies: []string{"", ""}}, acct, trust, 2, nil, "x")
	if err != nil || b.token != "" {
		t.Fatalf("%v %+v", err, b)
	}
	b, _ = lookupBase(context.Background(), &multi{fake: &fake{}, copies: []string{newest, ""}}, acct, trust, 2, nil, "x")
	if !strings.Contains(b.warn, "1 of 2 servers hold an older copy (iat no JWT)") {
		t.Fatalf("%q", b.warn)
	}
}

func TestLookupBaseRefusesSameIatDifferentContentAndForeignReplies(t *testing.T) {
	ks, op, acct := baseEnv(t)
	cl := jwt.NewAccountClaims(acct)
	a := tokenAt(t, op, cl, 5000)
	cl.Name = "other"
	b := tokenAt(t, op, cl, 5000)
	trust, _ := LoadTrust(ks)
	_, err := lookupBase(context.Background(), &multi{fake: &fake{}, copies: []string{a, b, a}}, acct, trust, 3, nil, "x")
	if err == nil || !strings.Contains(err.Error(), "2 distinct account JWTs issued at the same time") {
		t.Fatalf("%v", err)
	}
	// an unverifiable stored copy is skipped, and the valid one is the base
	foreign, _ := nkeys.CreateOperator()
	cl.Name = ""
	bad := tokenAt(t, foreign, cl, 1)
	got, err := lookupBase(context.Background(), &multi{fake: &fake{}, copies: []string{a, bad}}, acct, trust, 2, nil, "x")
	if err != nil || got.token != a {
		t.Fatalf("%v", err)
	}
}

// revoke builds from the newest copy too: a stale server's copy, from before the user was revoked, does not undo it.
func TestRevokeDoesNotResurrectFromAStaleServer(t *testing.T) {
	ks, fk := setup(t)
	op, _, _ := ks.Operator()
	_, acct, _ := ks.Account()
	u1, u2 := userKey(t), userKey(t)
	newCl := jwt.NewAccountClaims(acct)
	newCl.Revocations = jwt.RevocationList{}
	newCl.Revocations.Revoke(u1, revokeAt) // an earlier revocation the stale server missed
	newest := tokenAt(t, op, newCl, 2000)
	stale := tokenAt(t, op, jwt.NewAccountClaims(acct), 1000)
	fk.token = newest
	fk.servers = ServerSet{Names: []string{"s1", "s2"}, Expected: 2}
	fk.acks = []ServerAck{{Server: "s1", Code: 200}, {Server: "s2", Code: 200}}
	m := &multi{fake: fk, copies: []string{stale, newest}, healed: map[int]bool{0: true, 1: true}}
	res, err := RevokeUsers(context.Background(), RevokeParams{Keys: ks, Resolver: m, VerifyTries: 1, Now: func() time.Time { return revokeAt.Add(time.Hour) }}, []string{u2})
	if err != nil || !strings.Contains(res.Warning, "1 of 2 servers hold an older copy") {
		t.Fatalf("%v %+v", err, res)
	}
	if !revokedIn(t, fk.lastPush, u1) || !revokedIn(t, fk.lastPush, u2) {
		t.Fatal("the push lost the earlier revocation or the new one")
	}
	// and the same-iat ambiguity refuses revoke as well
	a := tokenAt(t, op, jwt.NewAccountClaims(acct), 3000)
	cl := jwt.NewAccountClaims(acct)
	cl.Name = "x"
	b := tokenAt(t, op, cl, 3000)
	pushes := fk.pushes
	_, err = RevokeUsers(context.Background(), RevokeParams{Keys: ks, Resolver: &multi{fake: fk, copies: []string{a, b}}}, []string{u2})
	if err == nil || !strings.Contains(err.Error(), "issued at the same time") || fk.pushes != pushes {
		t.Fatalf("%v", err)
	}
}

func TestShortRefusalSaysHowToFixTheCount(t *testing.T) {
	s := shortRefusal("only 2 of 3 servers answered the account lookup")
	for _, w := range []string{"only 2 of 3", "run mashctl init --config"} {
		if !strings.Contains(s, w) {
			t.Errorf("%q lacks %q", s, w)
		}
	}
}

// An unlisted server that answers the applied-record request cannot stand in for a listed server that is silent, even
// when the number of answers equals the number expected.
func TestRevokeUsersRefusesSilentListedServer(t *testing.T) {
	ks, fk := setup(t)
	fk.servers = ServerSet{
		Names:    []string{"nA", "nB"},
		Servers:  []ServerRef{{ID: "A", Name: "nA"}, {ID: "B", Name: "nB"}},
		Expected: 2,
	}
	fk.applied = map[string]Applied{"A": {Name: "nA", NotLoaded: true}, "C": {Name: "nC", NotLoaded: true}}
	fk.acks = []ServerAck{{Server: "nA", Code: 200}, {Server: "nB", Code: 200}}
	_, err := RevokeUsers(context.Background(), RevokeParams{Keys: ks, Resolver: fk, Servers: 2, Now: func() time.Time { return revokeAt }}, []string{userKey(t)})
	if err == nil || !strings.Contains(err.Error(), "server nB did not answer the account record request") {
		t.Fatalf("%v", err)
	}
	if fk.pushes != 0 {
		t.Fatalf("pushed %d times", fk.pushes)
	}
}

// windowed answers LookupAll like the real resolver: with a count it stops after that many replies (the first ones,
// the fast servers), with LookupFullWindow it returns every reply. No server has loaded the account.
type windowed struct {
	*fake
	copies []string
	asked  []int
}

func (w *windowed) LookupAll(_ context.Context, _ string, expect int) ([]string, error) {
	w.asked = append(w.asked, expect)
	if expect < 0 || expect > len(w.copies) {
		return append([]string(nil), w.copies...), nil
	}
	return append([]string(nil), w.copies[:expect]...), nil
}

// The base lookup collects every stored copy over the full window: with the expected count the fast replies, all the
// older record, would end the lookup before the slow server that holds a newer record with one more revocation.
func TestLookupBaseCollectsStoredCopiesOverTheFullWindow(t *testing.T) {
	ks, op, acct := baseEnv(t)
	trust, _ := LoadTrust(ks)
	cl := jwt.NewAccountClaims(acct)
	older := tokenAt(t, op, cl, 1000)
	cl.Revocations = jwt.RevocationList{}
	cl.Revocations.Revoke("UREVOKEDBYTHENEWERRECORD", time.Unix(2500, 0))
	newer := tokenAt(t, op, cl, 3000)
	w := &windowed{fake: &fake{}, copies: []string{older, older, newer}}
	b, err := lookupBase(context.Background(), w, acct, trust, 2, nil, "look up")
	if err != nil {
		t.Fatal(err)
	}
	if b.token != newer {
		t.Fatalf("the base is not the newer record: the lookup stopped early (asked %v)", w.asked)
	}
	if _, ok := b.claims.Revocations["UREVOKEDBYTHENEWERRECORD"]; !ok {
		t.Fatal("the newer record's revocation was dropped")
	}
	if len(w.asked) != 1 || w.asked[0] != LookupFullWindow {
		t.Fatalf("the lookup was asked with %v, not LookupFullWindow", w.asked)
	}
}

// partial answers LookupAll with the replies it has and an error, like NATS.LookupAll when a reply was dropped.
type partial struct {
	*fake
	copies []string
	err    error
}

func (p *partial) LookupAll(context.Context, string, int) ([]string, error) {
	return append([]string(nil), p.copies...), p.err
}

// A reply that was dropped (refused, malformed, oversized, a transport error) may have been the newest record: the
// write is refused even though another server's reply came.
func TestLookupBaseRefusesPartialRepliesWithError(t *testing.T) {
	ks, op, acct := baseEnv(t)
	trust, _ := LoadTrust(ks)
	stored := tokenAt(t, op, jwt.NewAccountClaims(acct), 1000)
	p := &partial{fake: &fake{}, copies: []string{stored}, err: errors.New("refused reply")}
	_, err := lookupBase(context.Background(), p, acct, trust, 2, nil, "look up")
	if err == nil || !strings.Contains(err.Error(), "refused reply") {
		t.Fatalf("got %v, want the refusal", err)
	}
}

// A server that joined after the server count answers the applied request: its stored copy is expected too (#2906).
func TestLookupBaseExpectsACopyOfEveryServerThatApplies(t *testing.T) {
	ks, op, acct := baseEnv(t)
	trust, err := LoadTrust(ks)
	if err != nil {
		t.Fatal(err)
	}
	tok := tokenAt(t, op, jwt.NewAccountClaims(acct), 1000)
	_, fk := setup(t)
	fk.token, fk.all = tok, []string{tok, tok}
	fk.applied = map[string]Applied{"s1": {Name: "s1", JWT: tok}, "s2": {Name: "s2", JWT: tok}, "s3": {Name: "s3", JWT: tok}}
	b, err := lookupBase(context.Background(), fk, acct, trust, 2, nil, "read")
	if err != nil {
		t.Fatal(err)
	}
	if want := "only 2 of 3 servers answered the account lookup"; b.short != want {
		t.Fatalf("short %q, want %q", b.short, want)
	}
}

// A server that does not answer gives fewer replies and no error: that is a shortfall, not a refusal.
func TestLookupBaseSilentServerIsOnlyAShortfall(t *testing.T) {
	ks, op, acct := baseEnv(t)
	trust, _ := LoadTrust(ks)
	stored := tokenAt(t, op, jwt.NewAccountClaims(acct), 1000)
	f := &fake{applied: map[string]Applied{"s1": {Name: "s1", NotLoaded: true}, "s2": {Name: "s2", NotLoaded: true}}}
	p := &partial{fake: f, copies: []string{stored}}
	b, err := lookupBase(context.Background(), p, acct, trust, 2, nil, "look up")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(b.short, "only 1 of 2 servers answered the account lookup") {
		t.Fatalf("short = %q", b.short)
	}
}

func TestLookupBaseAppliedTieSettledOnlyAtTheOverallNewest(t *testing.T) {
	ks, op, acct := baseEnv(t)
	trust, _ := LoadTrust(ks)
	cl := jwt.NewAccountClaims(acct)
	a := tokenAt(t, op, cl, 2000)
	cl.Name = "other"
	b := tokenAt(t, op, cl, 2000)
	cl.Name = "third"
	c := tokenAt(t, op, cl, 2000)
	cl.Name = "newer"
	newer := tokenAt(t, op, cl, 3000)
	ctx := context.Background()
	applied := map[string]Applied{"s1": {JWT: a}, "s2": {JWT: b}}
	mk := func(stored []string) *fake { return &fake{token: a, applied: applied, all: stored} }

	got, err := lookupBase(ctx, mk([]string{newer, newer}), acct, trust, 2, nil, "x")
	if err != nil || got.token != newer ||
		got.warn != "the base is a stored copy newer than any record a server applies (iat 1970-01-01T00:50:00Z)" {
		t.Fatalf("%v %+v", err, got)
	}
	for name, stored := range map[string][]string{"equal tokens": {a, b}, "older": {tokenAt(t, op, jwt.NewAccountClaims(acct), 1000), a}} {
		_, err := lookupBase(ctx, mk(stored), acct, trust, 2, nil, "x")
		if err == nil || !strings.Contains(err.Error(), "2 distinct account JWTs issued at the same time") {
			t.Fatalf("%s: %v", name, err)
		}
	}
	_, err = lookupBase(ctx, mk([]string{c, c}), acct, trust, 2, nil, "x")
	if err == nil || !strings.Contains(err.Error(), "3 distinct account JWTs issued at the same time") {
		t.Fatalf("%v", err)
	}
}

func TestLookupBaseNewerStoredCopyKeepsTiedRevocations(t *testing.T) {
	ks, op, acct := baseEnv(t)
	trust, _ := LoadTrust(ks)
	k, _ := nkeys.CreateUser()
	kp, _ := k.PublicKey()
	cl := jwt.NewAccountClaims(acct)
	cl.Revocations = jwt.RevocationList{kp: 1500}
	a := tokenAt(t, op, cl, 2000)
	cl = jwt.NewAccountClaims(acct)
	cl.Name = "other"
	b := tokenAt(t, op, cl, 2000)
	ctx := context.Background()
	applied := map[string]Applied{"s1": {JWT: a}, "s2": {JWT: b}}
	try := func(rev jwt.RevocationList) (baseJWT, error) {
		n := jwt.NewAccountClaims(acct)
		n.Name = "newer"
		n.Revocations = rev
		stored := tokenAt(t, op, n, 3000)
		f := &fake{token: a, applied: applied, all: []string{stored, stored}}
		return lookupBase(ctx, f, acct, trust, 2, nil, "x")
	}
	want := "x: the stored account record (iat 1970-01-01T00:50:00Z) does not keep the revocation of key " + kp + " that a server applies; refusing to write from it"
	for name, rev := range map[string]jwt.RevocationList{"missing": nil, "older": {kp: 1400}} {
		if _, err := try(rev); err == nil || err.Error() != want {
			t.Fatalf("%s: %v", name, err)
		}
	}
	for name, rev := range map[string]jwt.RevocationList{"equal": {kp: 1500}, "later": {kp: 1600}} {
		got, err := try(rev)
		if err != nil || got.claims == nil || got.claims.IssuedAt != 3000 {
			t.Fatalf("%s: %v %+v", name, err, got)
		}
	}
}

func TestLookupBaseNewerStoredCopyKeepsOlderAppliedRevocations(t *testing.T) {
	ks, op, acct := baseEnv(t)
	trust, _ := LoadTrust(ks)
	k, _ := nkeys.CreateUser()
	kp, _ := k.PublicKey()
	cl := jwt.NewAccountClaims(acct)
	cl.Revocations = jwt.RevocationList{kp: 1500}
	a := tokenAt(t, op, cl, 1000)
	cl = jwt.NewAccountClaims(acct)
	cl.Name = "b"
	b := tokenAt(t, op, cl, 2000)
	cl = jwt.NewAccountClaims(acct)
	cl.Name = "c"
	c := tokenAt(t, op, cl, 2000)
	ctx := context.Background()
	applied := map[string]Applied{"s1": {JWT: a}, "s2": {JWT: b}, "s3": {JWT: c}}
	try := func(rev jwt.RevocationList) (baseJWT, error) {
		n := jwt.NewAccountClaims(acct)
		n.Name = "newer"
		n.Revocations = rev
		stored := tokenAt(t, op, n, 3000)
		f := &fake{token: b, applied: applied, all: []string{stored, stored, stored}}
		return lookupBase(ctx, f, acct, trust, 3, nil, "x")
	}
	want := "x: the stored account record (iat 1970-01-01T00:50:00Z) does not keep the revocation of key " + kp + " that a server applies; refusing to write from it"
	if _, err := try(nil); err == nil || err.Error() != want {
		t.Fatalf("%v", err)
	}
	got, err := try(jwt.RevocationList{kp: 1500})
	if err != nil || got.claims == nil || got.claims.IssuedAt != 3000 {
		t.Fatalf("%v %+v", err, got)
	}
}
