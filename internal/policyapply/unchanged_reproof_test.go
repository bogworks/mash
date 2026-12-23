package policyapply

import (
	"context"
	"strings"
	"testing"

	"github.com/nats-io/jwt/v2"
	"github.com/nats-io/nkeys"
)

// reproofWorld is a ledger with generation 1 in force whose stored JWT revokes one key, and the Apply dependencies.
// Applying set1 again is the unchanged path.
func reproofWorld(t *testing.T) (*world, string, string, ApplyDeps) {
	t.Helper()
	w := newWorld(t)
	set := set1()
	revoked := freshUserPub(t)
	tok := w.k.buildAt(t, w.c1, map[string]int64{revoked: 1000})
	l := NewMemLedgerWith(w.rec1(), InForceDetail{JWT: tok, ListSet: &set})
	w.cluster.jwts["s1"], w.cluster.jwts["s2"] = tok, tok
	return w, tok, revoked, ApplyDeps{
		Ledger: l, Cluster: w.cluster, Prober: w.prober, Witnesses: w.wit,
		Account: w.k.acctPub, Trust: w.k.trust(t), Signers: w.k.signers, Now: fixedNow,
	}
}

func reproof(deps ApplyDeps) (Status, error) {
	return Apply(context.Background(), ApplyRequest{ListSet: set1(), Received: []byte("bytes-1")}, deps)
}

// After a real apply the gate revokes its probe credentials, so a server holds a newer JWT: the same keys and scopes,
// the in-force revocations and more. That server is proved (REQ-011).
func TestUnchangedReproofServerHoldsNewerJWT(t *testing.T) {
	w, tok, revoked, deps := reproofWorld(t)
	newer := w.k.buildAt(t, w.c1, map[string]int64{revoked: 1000, freshUserPub(t): 2000})
	if newer == tok {
		t.Fatal("test setup: same JWT")
	}
	w.cluster.jwts["s1"], w.cluster.jwts["s2"] = newer, tok
	st, err := reproof(deps)
	if err != nil || st.State != StateUnchanged || st.Proof == nil || len(st.Proof.ByApplied) != 2 {
		t.Fatalf("%+v %v", st, err)
	}
	if len(w.cluster.pushes) != 0 {
		t.Error("pushed")
	}
}

// A server whose signing key carries another permission is not proved.
func TestUnchangedReproofDifferentPermission(t *testing.T) {
	w, _, revoked, deps := reproofWorld(t)
	c := cloneCompiled(w.c1)
	c.Endpoints[0].Permissions.Pub.Allow = append(c.Endpoints[0].Permissions.Pub.Allow, "extra.>")
	w.cluster.jwts["s2"] = w.k.buildAt(t, c, map[string]int64{revoked: 1000})
	st, err := reproof(deps)
	if err == nil || !strings.Contains(err.Error(), "s2") || st.State != StatePartial {
		t.Fatalf("%+v %v", st, err)
	}
	if len(st.Failing) != 1 || st.Failing[0].Server != "s2" || st.Failing[0].Check != CheckProof {
		t.Errorf("failing %+v", st.Failing)
	}
}

// A server that lacks a revocation the in-force JWT has, or holds it at an earlier time, is not proved.
func TestUnchangedReproofMissingRevocation(t *testing.T) {
	for name, lowered := range map[string]bool{"missing": false, "lowered": true} {
		w, _, revoked, deps := reproofWorld(t)
		at := map[string]int64{}
		if lowered {
			at[revoked] = 999
		}
		w.cluster.jwts["s1"] = w.k.buildAt(t, w.c1, at)
		st, err := reproof(deps)
		if err == nil || !strings.Contains(err.Error(), "s1") || st.State != StatePartial {
			t.Fatalf("%s: %+v %v", name, st, err)
		}
		if len(st.Failing) != 1 || st.Failing[0].Server != "s1" {
			t.Errorf("%s: failing %+v", name, st.Failing)
		}
	}
}

// The proof of the write (ProveWrite) stands: a server it proves is not judged again, and the unchanged path keeps the
// stored-record fallback for a server that has not loaded the account.
func TestUnchangedReproofKeepsTheWriteProof(t *testing.T) {
	w, _, _, deps := reproofWorld(t)
	w.cluster.notLoaded = map[string]bool{"s2": true}
	st, err := reproof(deps)
	if err != nil || st.State != StateUnchanged {
		t.Fatalf("%+v %v", st, err)
	}
	if st.Proof == nil || len(st.Proof.ByApplied) != 1 || st.Proof.ByApplied[0] != "s1" {
		t.Errorf("proof %+v", st.Proof)
	}
}

// A held JWT that differs from the committed one in a claim other than jti, iat and revocations is another
// generation, not a re-signing: it is not proved.
func TestUnchangedReproofChangedLimits(t *testing.T) {
	w, _, revoked, deps := reproofWorld(t)
	claims, err := jwt.DecodeAccountClaims(w.k.buildAt(t, w.c1, map[string]int64{revoked: 1000, freshUserPub(t): 2000}))
	if err != nil {
		t.Fatal(err)
	}
	claims.Limits.Conn = 7
	changed, err := claims.Encode(w.k.acct)
	if err != nil {
		t.Fatal(err)
	}
	w.cluster.jwts["s1"] = changed
	st, err := reproof(deps)
	if err == nil || st.State != StatePartial || len(st.Failing) != 1 || st.Failing[0].Server != "s1" {
		t.Fatalf("%+v %v", st, err)
	}
	if !strings.Contains(st.Failing[0].Detail, "not the committed generation") {
		t.Errorf("detail %q", st.Failing[0].Detail)
	}
}

// A held JWT with an added signing key is not proved.
func TestUnchangedReproofAddedSigningKey(t *testing.T) {
	w, _, revoked, deps := reproofWorld(t)
	claims, err := jwt.DecodeAccountClaims(w.k.buildAt(t, w.c1, map[string]int64{revoked: 1000, freshUserPub(t): 2000}))
	if err != nil {
		t.Fatal(err)
	}
	kp, _ := nkeys.CreateAccount()
	pub, _ := kp.PublicKey()
	claims.SigningKeys.Add(pub)
	changed, err := claims.Encode(w.k.acct)
	if err != nil {
		t.Fatal(err)
	}
	w.cluster.jwts["s1"] = changed
	st, err := reproof(deps)
	if err == nil || st.State != StatePartial || len(st.Failing) != 1 || st.Failing[0].Server != "s1" {
		t.Fatalf("%+v %v", st, err)
	}
}

// A server that has not loaded the account holds its record in its store. After a real apply that record is the
// re-signed JWT, so it is proved by the stored records when one reply per judged server passes HoldsCommitted.
func TestUnchangedReproofIdleServerStoredResigned(t *testing.T) {
	w, _, revoked, deps := reproofWorld(t)
	newer := w.k.buildAt(t, w.c1, map[string]int64{revoked: 1000, freshUserPub(t): 2000})
	w.cluster.jwts["s2"] = "" // has not loaded the account
	w.cluster.stored = map[string]string{"s1": newer, "s2": newer}
	st, err := reproof(deps)
	if err != nil || st.State != StateUnchanged || st.Proof == nil {
		t.Fatalf("%+v %v", st, err)
	}
	if len(st.Proof.ByStored) != 1 || st.Proof.ByStored[0] != "s2" || len(st.Proof.ByApplied) != 1 {
		t.Errorf("proof %+v", st.Proof)
	}
}

// A stored reply whose Limits claim changed is another generation: the idle server is not proved.
func TestUnchangedReproofIdleServerStoredChangedLimits(t *testing.T) {
	w, _, revoked, deps := reproofWorld(t)
	newer := w.k.buildAt(t, w.c1, map[string]int64{revoked: 1000, freshUserPub(t): 2000})
	claims, err := jwt.DecodeAccountClaims(newer)
	if err != nil {
		t.Fatal(err)
	}
	claims.Limits.Conn = 7
	changed, err := claims.Encode(w.k.acct)
	if err != nil {
		t.Fatal(err)
	}
	w.cluster.jwts["s2"] = "" // has not loaded the account
	w.cluster.stored = map[string]string{"s1": newer, "s2": changed}
	st, err := reproof(deps)
	if err == nil || st.State != StatePartial {
		t.Fatalf("%+v %v", st, err)
	}
}

// Fewer stored replies than judged servers do not tie a reply to the idle server: it is not proved.
func TestUnchangedReproofIdleServerStoredCountMismatch(t *testing.T) {
	w, _, revoked, deps := reproofWorld(t)
	newer := w.k.buildAt(t, w.c1, map[string]int64{revoked: 1000, freshUserPub(t): 2000})
	w.cluster.jwts["s2"] = "" // has not loaded the account
	w.cluster.stored = map[string]string{"s1": newer}
	st, err := reproof(deps)
	if err == nil || st.State != StatePartial {
		t.Fatalf("%+v %v", st, err)
	}
}

// A responder outside the judged servers answers the lookup too: the lookup is not stopped at the judged count, so the
// extra reply is seen and no stored record is tied to the idle server (a fast stray reply must not stand in for the
// idle server's own, stale one).
func TestUnchangedReproofIdleServerUnidentifiedResponder(t *testing.T) {
	w, _, revoked, deps := reproofWorld(t)
	newer := w.k.buildAt(t, w.c1, map[string]int64{revoked: 1000, freshUserPub(t): 2000})
	w.cluster.jwts["s2"] = "" // has not loaded the account
	w.cluster.stored = map[string]string{"s1": newer, "s2": newer, "s3": newer}
	st, err := reproof(deps)
	if err == nil || st.State != StatePartial {
		t.Fatalf("%+v %v", st, err)
	}
	if st.Proof != nil && len(st.Proof.ByStored) != 0 {
		t.Errorf("proved by stored record: %+v", st.Proof)
	}
}
