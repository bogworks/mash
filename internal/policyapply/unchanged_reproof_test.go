package policyapply

import (
	"context"
	"strings"
	"testing"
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

// One of two servers that does not answer leaves the in-force generation partial.
func TestUnchangedReproofSilentServer(t *testing.T) {
	w, _, _, deps := reproofWorld(t)
	delete(w.cluster.jwts, "s2")
	st, err := reproof(deps)
	if err == nil || !strings.Contains(err.Error(), "s2") || st.State != StatePartial {
		t.Fatalf("%+v %v", st, err)
	}
	if st.Proof == nil || len(st.Proof.ByApplied) != 1 || st.Proof.ByApplied[0] != "s1" {
		t.Errorf("proof %+v", st.Proof)
	}
}
