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
)

// record encodes an account record signed by sign; tag and the nanosecond issue time make records differ in jti.
func record(t *testing.T, sign nkeys.KeyPair, acct, tag string) string {
	t.Helper()
	c := jwt.NewAccountClaims(acct)
	c.Name = tag
	c.IssuedAt = time.Now().UnixNano()
	tok, err := c.Encode(sign)
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

type viewFake struct {
	applied map[string]Applied
	stored  []string
}

func (v viewFake) AppliedAll(context.Context, string) (map[string]Applied, error) {
	return v.applied, nil
}
func (v viewFake) LookupAll(context.Context, string, int) ([]string, error) { return v.stored, nil }

// expectFake records the expect the proof asks the lookup with.
type expectFake struct {
	viewFake
	expect *int
}

func (v expectFake) LookupAll(_ context.Context, _ string, expect int) ([]string, error) {
	*v.expect = expect
	return v.stored, nil
}

// errLookup answers the lookup with the given copies and an error, like NATS.LookupAll when a reply was dropped.
type errLookup struct {
	viewFake
	err error
}

func (v errLookup) LookupAll(context.Context, string, int) ([]string, error) { return v.stored, v.err }

// A dropped reply may have been an extra responder: the stored replies that did arrive equal the judged set, but the
// proof must not count them as the whole answer.
func TestProveRefusesAStoredLookupThatReturnedAnError(t *testing.T) {
	ks, _ := setup(t)
	op, _, _ := ks.Operator()
	_, acct, _ := ks.Account()
	trust, _ := LoadTrust(ks)
	want := record(t, op, acct, "new")
	listed := []ServerRef{{ID: "I1", Name: "s1"}, {ID: "I2", Name: "s2"}}
	v := errLookup{
		viewFake: viewFake{
			applied: map[string]Applied{"I1": {Name: "s1", NotLoaded: true}, "I2": {Name: "s2", NotLoaded: true}},
			stored:  []string{want, want},
		},
		err: errors.New("reply refused"),
	}
	p, err := Prove(context.Background(), v, acct, want, listed, trust)
	if err == nil || !strings.Contains(err.Error(), "reply refused") {
		t.Fatalf("got %+v %v, want the lookup error", p, err)
	}
	if p.Proved() != 0 {
		t.Fatalf("proved %d servers on a lookup that dropped a reply", p.Proved())
	}
}

func TestProveRules(t *testing.T) {
	ks, _ := setup(t)
	op, _, _ := ks.Operator()
	_, acct, _ := ks.Account()
	trust, _ := LoadTrust(ks)
	want := record(t, op, acct, "new")
	old := record(t, op, acct, "old")
	foreign, _ := nkeys.CreateOperator()
	bad := record(t, foreign, acct, "bad")
	s2 := []string{"s1", "s2"}
	listed := []ServerRef{{ID: "s1", Name: "s1"}, {ID: "s2", Name: "s2"}}
	localFail := "the pushed record fails the local check"

	cases := []struct {
		name      string
		pushed    string
		applied   map[string]Applied
		stored    []string
		byApplied []string
		byStored  []string
		notProved map[string]string // server -> reason prefix
		wantAll   bool
	}{
		{name: "all loaded and match", pushed: want, applied: map[string]Applied{"s1": {JWT: want}, "s2": {JWT: want}},
			byApplied: s2, wantAll: true},
		{name: "one loaded with another jti", pushed: want, applied: map[string]Applied{"s1": {JWT: want}, "s2": {JWT: old}},
			byApplied: []string{"s1"}, notProved: map[string]string{"s2": "applies another record"}},
		{name: "one not loaded, stored is the pushed record", pushed: want, applied: map[string]Applied{"s1": {JWT: want}, "s2": {NotLoaded: true}},
			stored: []string{want, want}, byApplied: []string{"s1"}, byStored: []string{"s2"}, wantAll: true},
		{name: "none loaded, stored is the pushed record", pushed: want, applied: map[string]Applied{"s1": {NotLoaded: true}, "s2": {NotLoaded: true}},
			stored: []string{want, want}, byStored: s2, wantAll: true},
		{name: "not loaded, stored differs", pushed: want, applied: map[string]Applied{"s1": {JWT: want}, "s2": {NotLoaded: true}},
			stored: []string{want, old}, byApplied: []string{"s1"}, notProved: map[string]string{"s2": "has not loaded the account, and a stored record is not the pushed one"}},
		{name: "not loaded, too few stored answers", pushed: want, applied: map[string]Applied{"s1": {NotLoaded: true}, "s2": {NotLoaded: true}},
			stored: []string{want}, notProved: map[string]string{"s1": "has not loaded the account, and only 1 of 2", "s2": "has not loaded the account, and only 1 of 2"}},
		{name: "not loaded and the pushed record fails the local check", pushed: bad, applied: map[string]Applied{"s1": {NotLoaded: true}, "s2": {NotLoaded: true}},
			stored: []string{bad, bad}, notProved: map[string]string{"s1": localFail, "s2": localFail}},
		{name: "silent server", pushed: want, applied: map[string]Applied{"s1": {JWT: want}},
			byApplied: []string{"s1"}, notProved: map[string]string{"s2": "did not answer"}},
		{name: "other error", pushed: want, applied: map[string]Applied{"s1": {JWT: want}, "s2": {Err: "code 500 boom"}},
			byApplied: []string{"s1"}, notProved: map[string]string{"s2": "answered with an error: code 500 boom"}},
		{name: "answer without a record", pushed: want, applied: map[string]Applied{"s1": {JWT: want}, "s2": {}},
			byApplied: []string{"s1"}, notProved: map[string]string{"s2": "answered with no record"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p, err := Prove(context.Background(), viewFake{c.applied, c.stored}, acct, c.pushed, listed, trust)
			if err != nil {
				t.Fatal(err)
			}
			if p.All() != c.wantAll || strings.Join(p.ByApplied, ",") != strings.Join(c.byApplied, ",") || strings.Join(p.ByStored, ",") != strings.Join(c.byStored, ",") {
				t.Fatalf("proof %+v", p)
			}
			if len(p.NotProved) != len(c.notProved) {
				t.Fatalf("not proved %v, want %v", p.NotProved, c.notProved)
			}
			for s, prefix := range c.notProved {
				if !strings.HasPrefix(p.NotProved[s], prefix) {
					t.Fatalf("%s: %q, want prefix %q", s, p.NotProved[s], prefix)
				}
			}
		})
	}
}

// A pushed record that fails the local check is not proved by a server that reports the same token.
func TestProveRefusesAFailingPushedRecordEvenWhenAServerAppliesIt(t *testing.T) {
	ks, _ := setup(t)
	_, acct, _ := ks.Account()
	trust, _ := LoadTrust(ks)
	signer, _ := nkeys.CreateAccount()
	bad := record(t, signer, acct, "bad")
	listed := []ServerRef{{ID: "s1", Name: "s1"}}
	v := viewFake{applied: map[string]Applied{"s1": {JWT: bad}}}
	p, err := Prove(context.Background(), v, acct, bad, listed, trust)
	if err != nil {
		t.Fatal(err)
	}
	if p.All() || len(p.ByApplied) != 0 || len(p.ByStored) != 0 {
		t.Fatalf("proof %+v", p)
	}
	if !strings.HasPrefix(p.NotProved["s1"], "the pushed record fails the local check: ") {
		t.Fatalf("%q", p.NotProved["s1"])
	}
}

func TestProveJudgesEveryResponder(t *testing.T) {
	ks, _ := setup(t)
	op, _, _ := ks.Operator()
	_, acct, _ := ks.Account()
	trust, _ := LoadTrust(ks)
	want, old := record(t, op, acct, "new"), record(t, op, acct, "old")
	listed := []ServerRef{{ID: "I1", Name: "s1"}}
	ctx := context.Background()

	t.Run("unlisted responder with an old jti is not proved", func(t *testing.T) {
		v := viewFake{applied: map[string]Applied{"I1": {Name: "s1", JWT: want}, "I2": {Name: "s2", JWT: old}}}
		p, err := Prove(ctx, v, acct, want, listed, trust)
		if err != nil || p.All() || len(p.ByApplied) != 1 || !strings.HasPrefix(p.NotProved["s2"], "applies another record") {
			t.Fatalf("%+v %v", p, err)
		}
	})
	t.Run("the pushed jti with another token is not proved", func(t *testing.T) {
		// The last signature character carries two unused bits: flipping the lowest one gives another token string that
		// decodes to the same record and signature.
		const alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_"
		b := []byte(want)
		b[len(b)-1] = alphabet[strings.IndexByte(alphabet, b[len(b)-1])^1]
		if string(b) == want {
			t.Fatal("token not changed")
		}
		v := viewFake{applied: map[string]Applied{"I1": {Name: "s1", JWT: string(b)}}}
		p, err := Prove(ctx, v, acct, want, listed, trust)
		if err != nil || p.All() || len(p.ByApplied) != 0 || !strings.HasPrefix(p.NotProved["s1"], "applies another record (jti ") {
			t.Fatalf("%+v %v", p, err)
		}
	})
	t.Run("unlisted responder with the pushed jti is proved", func(t *testing.T) {
		v := viewFake{applied: map[string]Applied{"I1": {Name: "s1", JWT: want}, "I2": {Name: "s2", JWT: want}}}
		p, err := Prove(ctx, v, acct, want, listed, trust)
		if err != nil || !p.All() || strings.Join(p.ByApplied, ",") != "s1,s2" {
			t.Fatalf("%+v %v", p, err)
		}
	})
	t.Run("unlisted responder with an error is not proved", func(t *testing.T) {
		v := viewFake{applied: map[string]Applied{"I1": {Name: "s1", JWT: want}, "I2": {Name: "s2", Err: "code 500 boom"}}}
		p, err := Prove(ctx, v, acct, want, listed, trust)
		if err != nil || p.All() || !strings.HasPrefix(p.NotProved["s2"], "answered with an error") {
			t.Fatalf("%+v %v", p, err)
		}
	})
	t.Run("two responders with one name are both judged and shown with their ids", func(t *testing.T) {
		v := viewFake{applied: map[string]Applied{"I1": {Name: "n", JWT: want}, "I2": {Name: "n", JWT: old}}}
		p, err := Prove(ctx, v, acct, want, []ServerRef{{ID: "I1", Name: "n"}}, trust)
		if err != nil || p.All() || strings.Join(p.ByApplied, ",") != "n (I1)" || !strings.HasPrefix(p.NotProved["n (I2)"], "applies another record") {
			t.Fatalf("%+v %v", p, err)
		}
	})
	t.Run("a responder with no name is shown by its id", func(t *testing.T) {
		v := viewFake{applied: map[string]Applied{"I1": {JWT: want}}}
		p, err := Prove(ctx, v, acct, want, nil, trust)
		if err != nil || !p.All() || strings.Join(p.ByApplied, ",") != "I1" {
			t.Fatalf("%+v %v", p, err)
		}
	})
	t.Run("an unlisted server's lookup reply does not stand in for a listed server that never answers the lookup", func(t *testing.T) {
		// A is listed and has not loaded the account; its stored record is not known to be the pushed one: only C's
		// reply (C is unlisted, loaded, applies the pushed record) arrived. 1 reply for 2 judged servers.
		v := viewFake{applied: map[string]Applied{"A": {Name: "a", NotLoaded: true}, "C": {Name: "c", JWT: want}}, stored: []string{want}}
		p, err := Prove(ctx, v, acct, want, []ServerRef{{ID: "A", Name: "a"}}, trust)
		if err != nil || p.All() || len(p.ByStored) != 0 || !strings.Contains(p.NotProved["a"], "only 1 of 2 servers answered the lookup of the stored record") {
			t.Fatalf("%+v %v", p, err)
		}
		if strings.Join(p.ByApplied, ",") != "c" {
			t.Fatalf("%+v", p)
		}
	})
	t.Run("every judged server answers the lookup with the pushed record: proved, and the lookup is the full window", func(t *testing.T) {
		got := 0
		v := expectFake{viewFake{applied: map[string]Applied{"A": {Name: "a", NotLoaded: true}, "C": {Name: "c", NotLoaded: true}}, stored: []string{want, want}}, &got}
		p, err := Prove(ctx, v, acct, want, []ServerRef{{ID: "A", Name: "a"}}, trust)
		if err != nil || !p.All() || strings.Join(p.ByStored, ",") != "a,c" {
			t.Fatalf("%+v %v", p, err)
		}
		if got != LookupFullWindow {
			t.Fatalf("the lookup was asked with expect %d, not LookupFullWindow", got)
		}
	})
	t.Run("more lookup replies than judged servers prove none by stored record", func(t *testing.T) {
		v := viewFake{applied: map[string]Applied{"I1": {Name: "s1", NotLoaded: true}}, stored: []string{want, want}}
		p, err := Prove(ctx, v, acct, want, listed, trust)
		if err != nil || p.All() || len(p.ByStored) != 0 || !strings.Contains(p.NotProved["s1"], "1 unidentified responder(s)") {
			t.Fatalf("%+v %v", p, err)
		}
	})
	t.Run("the stored rule counts every judged server", func(t *testing.T) {
		v := viewFake{applied: map[string]Applied{"I1": {Name: "s1", NotLoaded: true}, "I2": {Name: "s2", NotLoaded: true}}, stored: []string{want}}
		p, err := Prove(ctx, v, acct, want, listed, trust)
		if err != nil || p.All() || !strings.Contains(p.NotProved["s1"], "only 1 of 2") {
			t.Fatalf("%+v %v", p, err)
		}
	})
}

func TestProveLines(t *testing.T) {
	p := WriteProof{ByApplied: []string{"s1", "s2"}, ByStored: []string{"s3"}}
	got := strings.Join(p.ProvedLines(), "\n")
	if got != "proved by applied record: s1, s2\nproved by stored record: s3" {
		t.Fatalf("%q", got)
	}
	if len((WriteProof{ByStored: []string{"a"}}).ProvedLines()) != 1 {
		t.Fatal("an empty list gets no line")
	}
}

func TestCheckBeforePushRefusesAnotherSigner(t *testing.T) {
	ks, _ := setup(t)
	op, _, _ := ks.Operator()
	_, acct, _ := ks.Account()
	trust, _ := LoadTrust(ks)
	if err := CheckBeforePush(record(t, op, acct, "ok"), acct, trust); err != nil {
		t.Fatal(err)
	}
	other, _ := nkeys.CreateAccount()
	err := CheckBeforePush(record(t, other, acct, "x"), acct, trust)
	if err == nil || !strings.Contains(err.Error(), "not an accepted issuer") {
		t.Fatalf("%v", err)
	}
	// a signing key the operator JWT permits is accepted
	sk, _ := nkeys.CreateOperator()
	skPub, _ := sk.PublicKey()
	opPub, _ := op.PublicKey()
	oc := jwt.NewOperatorClaims(opPub)
	oc.SigningKeys.Add(skPub)
	opJWT, err := oc.Encode(op)
	if err != nil {
		t.Fatal(err)
	}
	tr, err := NewTrust(opPub, opJWT)
	if err != nil {
		t.Fatal(err)
	}
	if err := CheckBeforePush(record(t, sk, acct, "sk"), acct, tr); err != nil {
		t.Fatal(err)
	}
}

// The base of the next write is the record with the newest iat among the records the servers apply and the stored
// copies that pass the local check.
// tokenWithID is tokenAt with the record ID forced to jti, so two different records can share one.
func tokenWithID(t *testing.T, op nkeys.KeyPair, cl *jwt.AccountClaims, iat int64, jti string) string {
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
	m["jti"] = jti
	raw, _ = json.Marshal(m)
	signing := parts[0] + "." + base64.RawURLEncoding.EncodeToString(raw)
	sig, err := op.Sign([]byte(signing))
	if err != nil {
		t.Fatal(err)
	}
	return signing + "." + base64.RawURLEncoding.EncodeToString(sig)
}

func TestLookupBaseFromAppliedRecords(t *testing.T) {
	ks, op, acct := baseEnv(t)
	trust, _ := LoadTrust(ks)
	cl := jwt.NewAccountClaims(acct)
	old, mid, newest := tokenAt(t, op, cl, 1000), tokenAt(t, op, cl, 2000), tokenAt(t, op, cl, 3000)
	foreign, _ := nkeys.CreateOperator()
	bad := tokenAt(t, foreign, cl, 4000)
	ctx := context.Background()
	mk := func(applied map[string]Applied, stored []string) *fake {
		f := &fake{token: old, applied: applied}
		if stored != nil {
			f.all = stored
		}
		return f
	}

	t.Run("a newer stored record is the base, and the output says so", func(t *testing.T) {
		f := mk(map[string]Applied{"s1": {JWT: mid}, "s2": {NotLoaded: true}}, []string{newest, newest})
		b, err := lookupBase(ctx, f, acct, trust, 2, nil, "x")
		if err != nil || b.token != newest || b.short != "" ||
			b.warn != "the base is a stored copy newer than any record a server applies (iat 1970-01-01T00:50:00Z)" {
			t.Fatalf("%v %+v", err, b)
		}
	})
	t.Run("a newer stored record that fails the local check is skipped", func(t *testing.T) {
		f := mk(map[string]Applied{"s1": {JWT: mid}, "s2": {NotLoaded: true}}, []string{bad, mid})
		b, err := lookupBase(ctx, f, acct, trust, 2, nil, "x")
		if err != nil || b.token != mid || b.warn != "" {
			t.Fatalf("%v %+v", err, b)
		}
	})
	t.Run("the same iat with a different record, applied and stored, is refused", func(t *testing.T) {
		cl2 := jwt.NewAccountClaims(acct)
		cl2.Name = "other"
		other := tokenAt(t, op, cl2, 2000)
		f := mk(map[string]Applied{"s1": {JWT: mid}, "s2": {NotLoaded: true}}, []string{other, other})
		if _, err := lookupBase(ctx, f, acct, trust, 2, nil, "x"); err == nil || !strings.Contains(err.Error(), "distinct account JWTs issued at the same time") {
			t.Fatalf("%v", err)
		}
	})
	t.Run("the same jti with another token, applied and stored, is refused", func(t *testing.T) {
		cl1 := jwt.NewAccountClaims(acct)
		cl2 := jwt.NewAccountClaims(acct)
		cl2.Name = "other"
		appliedTok := tokenWithID(t, op, cl1, 2000, "same-jti")
		storedTok := tokenWithID(t, op, cl2, 2000, "same-jti")
		f := mk(map[string]Applied{"s1": {JWT: appliedTok}, "s2": {NotLoaded: true}}, []string{storedTok, storedTok})
		if _, err := lookupBase(ctx, f, acct, trust, 2, nil, "x"); err == nil || !strings.Contains(err.Error(), "the records differ") {
			t.Fatalf("%v", err)
		}
		// the same token applied and stored is accepted
		f = mk(map[string]Applied{"s1": {JWT: appliedTok}, "s2": {NotLoaded: true}}, []string{appliedTok, appliedTok})
		if b, err := lookupBase(ctx, f, acct, trust, 2, nil, "x"); err != nil || b.token != appliedTok {
			t.Fatalf("%v %+v", err, b)
		}
	})
	t.Run("the same record applied and stored is one record", func(t *testing.T) {
		f := mk(map[string]Applied{"s1": {JWT: mid}, "s2": {JWT: mid}}, []string{mid, mid})
		b, err := lookupBase(ctx, f, acct, trust, 2, nil, "x")
		if err != nil || b.token != mid || b.warn != "" || b.short != "" {
			t.Fatalf("%v %+v", err, b)
		}
	})
	t.Run("loaded servers disagree: the newest", func(t *testing.T) {
		f := mk(map[string]Applied{"s1": {JWT: old}, "s2": {JWT: newest}, "s3": {JWT: mid}}, nil)
		b, err := lookupBase(ctx, f, acct, trust, 3, nil, "x")
		if err != nil || b.token != newest || !strings.Contains(b.warn, "2 of 3 servers hold an older copy") {
			t.Fatalf("%v %+v", err, b)
		}
	})
	t.Run("loaded servers with the same iat and different records are refused", func(t *testing.T) {
		cl2 := jwt.NewAccountClaims(acct)
		cl2.Name = "other"
		other := tokenAt(t, op, cl2, 2000)
		f := mk(map[string]Applied{"s1": {JWT: mid}, "s2": {JWT: other}}, nil)
		if _, err := lookupBase(ctx, f, acct, trust, 2, nil, "x"); err == nil || !strings.Contains(err.Error(), "distinct account JWTs issued at the same time") {
			t.Fatalf("%v", err)
		}
	})
	t.Run("none loaded: the stored record", func(t *testing.T) {
		f := mk(map[string]Applied{"s1": {NotLoaded: true}, "s2": {NotLoaded: true}}, []string{mid, mid})
		b, err := lookupBase(ctx, f, acct, trust, 2, nil, "x")
		if err != nil || b.token != mid {
			t.Fatalf("%v %+v", err, b)
		}
	})
	t.Run("none loaded and the stored record fails the local check: error", func(t *testing.T) {
		f := mk(map[string]Applied{"s1": {NotLoaded: true}}, []string{bad})
		if _, err := lookupBase(ctx, f, acct, trust, 1, nil, "x"); err == nil || !strings.Contains(err.Error(), "not an accepted issuer") {
			t.Fatalf("%v", err)
		}
	})
	t.Run("an applied record that fails the local check: error", func(t *testing.T) {
		f := mk(map[string]Applied{"s1": {JWT: bad}}, nil)
		if _, err := lookupBase(ctx, f, acct, trust, 1, nil, "x"); err == nil || !strings.Contains(err.Error(), "not an accepted issuer") {
			t.Fatalf("%v", err)
		}
	})
	t.Run("a server that cannot report its record: error", func(t *testing.T) {
		f := mk(map[string]Applied{"s1": {JWT: mid}, "s2": {Err: "code 500 boom"}}, nil)
		if _, err := lookupBase(ctx, f, acct, trust, 2, nil, "x"); err == nil || !strings.Contains(err.Error(), "s2 could not report") {
			t.Fatalf("%v", err)
		}
	})
	t.Run("a silent server is a short answer", func(t *testing.T) {
		f := mk(map[string]Applied{"s1": {JWT: mid}}, nil)
		b, err := lookupBase(ctx, f, acct, trust, 2, nil, "x")
		if err != nil || !strings.Contains(b.short, "only 1 of 2 servers answered the account record request") {
			t.Fatalf("%v %+v", err, b)
		}
	})
	t.Run("a short stored answer is still a short answer", func(t *testing.T) {
		f := mk(map[string]Applied{"s1": {NotLoaded: true}, "s2": {NotLoaded: true}}, []string{mid})
		b, err := lookupBase(ctx, f, acct, trust, 2, nil, "x")
		if err != nil || !strings.Contains(b.short, "only 1 of 2 servers answered the account lookup") {
			t.Fatalf("%v %+v", err, b)
		}
	})
}

func TestCurrentAccountClaimsUsesTheNewestRecord(t *testing.T) {
	ks, op, acct := baseEnv(t)
	trust, _ := LoadTrust(ks)
	cl := jwt.NewAccountClaims(acct)
	applied, stored := tokenAt(t, op, cl, 1000), tokenAt(t, op, cl, 2000)
	f := &fake{token: stored, applied: map[string]Applied{"s1": {JWT: applied}}}
	got, err := CurrentAccountClaims(context.Background(), f, acct, trust, 0)
	if err != nil || got.IssuedAt != 2000 {
		t.Fatalf("%v %+v", err, got)
	}
}

// appliesPush is a fake whose s1 applies the pushed record and whose s2 has not loaded the account.
type appliesPush struct{ *fake }

func (a *appliesPush) AppliedAll(context.Context, string) (map[string]Applied, error) {
	a.fake.mu.Lock()
	defer a.fake.mu.Unlock()
	return map[string]Applied{"s1": {Name: "s1", JWT: a.fake.token}, "s2": {Name: "s2", NotLoaded: true}}, nil
}

// RevokeUsers reports which servers were proved by which record.
func TestRevokeUsersReportsHowEachServerWasProved(t *testing.T) {
	ks, fk := setup(t)
	fk.servers = ServerSet{Names: []string{"s1", "s2"}, Expected: 2}
	fk.acks = []ServerAck{{Server: "s1", Code: 200}, {Server: "s2", Code: 200}}
	fk.applyPush = true
	res, err := RevokeUsers(context.Background(), RevokeParams{Keys: ks, Resolver: &appliesPush{fake: fk}, Servers: 2, VerifyTries: 2, VerifyWait: 1}, []string{userKey(t)})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(res.ByApplied, ",") != "s1" || strings.Join(res.ByStored, ",") != "s2" {
		t.Fatalf("%+v", res)
	}
}

// laterApplies is a fake whose s1 applies the older record until a push, then the pushed one, and whose s2 has not
// loaded the account.
type laterApplies struct {
	*fake
	older string
}

func (a *laterApplies) AppliedAll(context.Context, string) (map[string]Applied, error) {
	a.fake.mu.Lock()
	defer a.fake.mu.Unlock()
	tok := a.older
	if a.fake.pushes > 0 {
		tok = a.fake.token
	}
	return map[string]Applied{"s1": {Name: "s1", JWT: tok}, "s2": {Name: "s2", NotLoaded: true}}, nil
}

// A revocation that reached only a server that has not loaded the account survives the next write.
func TestRevokeUsersKeepsRevocationsOfANewerStoredCopy(t *testing.T) {
	ks, fk := setup(t)
	op, _, _ := ks.Operator()
	_, acct, _ := ks.Account()
	earlier, now := userKey(t), userKey(t)
	cl := jwt.NewAccountClaims(acct)
	older := tokenAt(t, op, cl, 1000)
	cl.Revocations = jwt.RevocationList{earlier: 1500}
	fk.token = tokenAt(t, op, cl, 2000) // the stored copy of s2
	fk.servers = ServerSet{Names: []string{"s1", "s2"}, Expected: 2}
	fk.acks = []ServerAck{{Server: "s1", Code: 200}, {Server: "s2", Code: 200}}
	fk.applyPush = true
	res, err := RevokeUsers(context.Background(), RevokeParams{Keys: ks, Resolver: &laterApplies{fake: fk, older: older}, Servers: 2, VerifyTries: 2, VerifyWait: 1}, []string{now})
	if err != nil {
		t.Fatal(err)
	}
	if !revokedIn(t, fk.lastPush, earlier) || !revokedIn(t, fk.lastPush, now) {
		t.Fatal("the pushed record lost a revocation")
	}
	if !strings.Contains(res.Warning, "the base is a stored copy newer than any record a server applies") {
		t.Fatalf("warning %q", res.Warning)
	}
}
