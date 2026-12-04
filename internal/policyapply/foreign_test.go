package policyapply

import (
	"context"
	"testing"

	"github.com/nats-io/jwt/v2"
	"github.com/nats-io/nkeys"

	"github.com/bogworks/mash/internal/listset"
)

// addForeignScoped adds another tool's scoped signing key (a template with its own permissions) to tok, re-signed by
// the account key, and returns the token and the key.
func addForeignScoped(t *testing.T, k keys, tok, role, allow string) (string, string) {
	t.Helper()
	kp, _ := nkeys.CreateAccount()
	pub, _ := kp.PublicKey()
	claims, err := jwt.DecodeAccountClaims(tok)
	if err != nil {
		t.Fatal(err)
	}
	sc := jwt.NewUserScope()
	sc.Key, sc.Role = pub, role
	sc.Template.Permissions.Pub.Allow.Add(allow)
	claims.SigningKeys.AddScopedSigner(sc)
	out, err := claims.Encode(k.acct)
	if err != nil {
		t.Fatal(err)
	}
	return out, pub
}

func scopeOf(t *testing.T, tok, pub string) string {
	t.Helper()
	claims, err := jwt.DecodeAccountClaims(tok)
	if err != nil {
		t.Fatal(err)
	}
	sc, _ := claims.SigningKeys.GetScope(pub)
	if sc == nil {
		t.Fatalf("key %.8s is not a scoped signer", pub)
	}
	return ScopeKey(sc)
}

func TestGenerationOfForeignSigners(t *testing.T) {
	k := newKeys(t)
	c := compile(t, set1())
	base := k.build(t, c)
	tok, pub := addForeignScoped(t, k, base, "tool.role", "tool.>")
	want := scopeOf(t, tok, pub)
	// The same key and role with a wider template.
	claims, err := jwt.DecodeAccountClaims(tok)
	if err != nil {
		t.Fatal(err)
	}
	sc, _ := claims.SigningKeys.GetScope(pub)
	sc.(*jwt.UserScope).Template.Permissions.Pub.Allow.Add("more.>")
	claims.SigningKeys.AddScopedSigner(sc)
	widened, err := claims.Encode(k.acct)
	if err != nil {
		t.Fatal(err)
	}
	// A foreign key under the role of a template group, beside mash's key for it.
	clash, clashPub := addForeignScoped(t, k, base, "foo.c", "clash.>")
	clashScope := map[string]string{clashPub: scopeOf(t, clash, clashPub)}
	for name, tc := range map[string]struct {
		tok     string
		signers map[string]string
		foreign map[string]string
		want    bool
	}{
		"listed with its scope":          {tok, k.signers, map[string]string{pub: want}, true},
		"not listed":                     {tok, k.signers, nil, false},
		"scope differs from the list":    {widened, k.signers, map[string]string{pub: want}, false},
		"listed key missing":             {base, k.signers, map[string]string{pub: want}, false},
		"listed as a plain key":          {k.buildWith(t, c, k.signers, []string{pub}), k.signers, map[string]string{pub: want}, false},
		"also listed as mash's own":      {tok, map[string]string{"foo.c": pub}, map[string]string{pub: want}, false},
		"role of a group, mash's by key": {clash, k.signers, clashScope, true},
		"role of a group, not listed":    {clash, k.signers, nil, false},
		"role of a group, no Signers":    {clash, nil, nil, false},
	} {
		cands := []Candidate{{Generation: 1, Compiled: c, Signers: tc.signers, Foreign: tc.foreign}}
		if _, ok := GenerationOf(tc.tok, cands); ok != tc.want {
			t.Errorf("%s: read = %v, want %v", name, ok, tc.want)
		}
	}
	// A foreign key alone under a template group's role never stands in for mash's key.
	gone := k.build(t, compile(t, listset.ListSet{Owner: "foo"}))
	standIn, standPub := addForeignScoped(t, k, gone, "foo.c", "clash.>")
	cands := []Candidate{{Generation: 1, Compiled: c, Signers: k.signers, Foreign: map[string]string{standPub: scopeOf(t, standIn, standPub)}}}
	if _, ok := GenerationOf(standIn, cands); ok {
		t.Error("a foreign key under mash's role stood in for mash's key")
	}
}

// Another tool's scoped signing key in the account JWT: the first generation and a narrowing second one both apply,
// and the final JWT carries the key with its scope unchanged.
func TestApplyNarrowsBesideAnotherToolsScopedKey(t *testing.T) {
	w, l, deps := applyWorld(t)
	var pub string
	w.j1, pub = addForeignScoped(t, w.k, w.j1, "tool.role", "tool.>")
	want := scopeOf(t, w.j1, pub)
	w.cluster = newCluster(w.j1, w.servers...)
	w.prober.cluster = w.cluster
	deps.Cluster, deps.Prober = w.cluster, w.prober
	deps.ForeignSigners = map[string]string{pub: want}
	// carry is mash's JWT for c with the foreign key copied unchanged from the account JWT the servers hold.
	carry := func(c *listset.Compiled, revoked ...string) string {
		base, err := jwt.DecodeAccountClaims(w.j1)
		if err != nil {
			t.Fatal(err)
		}
		sc, _ := base.SigningKeys.GetScope(pub)
		out, err := jwt.DecodeAccountClaims(w.k.build(t, c, revoked...))
		if err != nil {
			t.Fatal(err)
		}
		out.SigningKeys.AddScopedSigner(sc)
		tok, err := out.Encode(w.k.acct)
		if err != nil {
			t.Fatal(err)
		}
		return tok
	}
	deps.Signer = SignerFuncs{
		SignFn:         func(_ listset.Record, c *listset.Compiled) (string, error) { return carry(c, w.k.revoked), nil },
		SignPreviousFn: func(_ PreviousClaims, revoked []string) (string, error) { return carry(w.c1, revoked...), nil },
	}
	// The first generation.
	first := NewMemLedger(listset.Record{})
	deps.Ledger = first
	afterPush := deps.AfterPush
	deps.AfterPush = nil
	st, err := Apply(context.Background(), ApplyRequest{ListSet: set1(), Received: []byte("bytes-1"), Generation: 1}, deps)
	if err != nil || st.Generation != 1 || st.State != StateApplied {
		t.Fatalf("first generation: %+v %v", st, err)
	}
	if rec, _ := first.InForce(); rec.Generation != 1 {
		t.Fatalf("first generation not committed: %d", rec.Generation)
	}
	// The narrowing second generation, from generation 1 in force.
	deps.Ledger = l
	deps.AfterPush = func(ctx context.Context) (map[string][]string, []string, string, error) {
		rev, nc, _, err := afterPush(ctx)
		return rev, nc, carry(w.c2, w.k.revoked), err
	}
	st, err = Apply(context.Background(), applyReq(), deps)
	if err != nil {
		t.Fatal(err)
	}
	if st.State != StateApplied || !st.InForce || st.Generation != 2 {
		t.Fatalf("second generation: %+v", st)
	}
	if rec, _ := l.InForce(); rec.Generation != 2 {
		t.Fatalf("second generation not committed: %d", rec.Generation)
	}
	got, _ := l.InForceJWT()
	if scopeOf(t, got, pub) != want {
		t.Error("the final JWT changed the foreign key's scope")
	}
	// Without ForeignSigners the same apply is refused.
	deps.ForeignSigners = nil
	w.cluster = newCluster(w.j1, w.servers...)
	w.prober.cluster = w.cluster
	deps.Cluster, deps.Prober = w.cluster, w.prober
	set := set1()
	deps.Ledger = NewMemLedgerWith(w.rec1(), InForceDetail{JWT: w.j1, ListSet: &set})
	if st, err := Apply(context.Background(), applyReq(), deps); err == nil && st.State == StateApplied {
		t.Fatalf("applied without ForeignSigners: %+v", st)
	}
}
