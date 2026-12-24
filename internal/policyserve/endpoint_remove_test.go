package policyserve

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/jwt/v2"
	"github.com/nats-io/nkeys"

	"github.com/bogworks/mash/internal/apply"
	"github.com/bogworks/mash/internal/policyapply"
)

// removeWorld is an epWorld and a record that carries the new endpoint's key too, with a user key to revoke.
func removeWorld(t *testing.T) (*epWorld, string, string) {
	t.Helper()
	w := newEpWorld(t)
	tok, _, err := w.issuer(newMemCluster(w.start, "s1")).AddEndpoint(context.Background(), w.template)
	if err != nil {
		t.Fatal(err)
	}
	u, _ := nkeys.CreateUser()
	return w, tok, pubOf(u)
}

func sameScope(t *testing.T, a, b *jwt.AccountClaims, k string) {
	t.Helper()
	x, _ := a.SigningKeys.GetScope(k)
	y, _ := b.SigningKeys.GetScope(k)
	if y == nil || policyapply.ScopeKey(x) != policyapply.ScopeKey(y) {
		t.Errorf("key %.8s changed", k)
	}
}

// AT-012: one key removed, one revocation added, everything else carried unchanged.
func TestRemoveEndpointRemovesOneKeyAndRevokes(t *testing.T) {
	w, start, user := removeWorld(t)
	time.Sleep(1100 * time.Millisecond) // the record id hashes the issue second: the removal must not share the start's
	iss := w.issuer(newMemCluster(start, "s1"))
	at := time.Now().Add(time.Hour).Truncate(time.Second)
	tok, done, err := iss.RemoveEndpoint(context.Background(), newSender, user, at, nil, false, nil, policyapply.OwedRevocations{})
	if err != nil || done {
		t.Fatalf("done = %v, err = %v", done, err)
	}
	// The compare before the push reads the record again: unmoved, it is the one the removal was built from.
	if now, err := iss.AppliedNow(context.Background()); err != nil || now != start || iss.SignedFrom() != start {
		t.Errorf("applied now %.16s (err %v), signed from %.16s, want the start record", now, err, iss.SignedFrom())
	}
	before, after := decode(t, start), decode(t, tok)
	if len(after.SigningKeys.Keys()) != len(before.SigningKeys.Keys())-1 || after.SigningKeys.Contains(w.newKey) {
		t.Fatalf("keys %v", after.SigningKeys.Keys())
	}
	if !after.SigningKeys.Contains(w.plain) {
		t.Error("the plain key was dropped")
	}
	for _, k := range []string{w.foreign, w.ownKey, w.keptKey} {
		sameScope(t, before, after, k)
	}
	if after.Revocations[user] != at.Unix() {
		t.Errorf("revocation %d, want %d", after.Revocations[user], at.Unix())
	}
	if len(after.Revocations) != len(before.Revocations)+1 || after.Revocations[w.revoked] != before.Revocations[w.revoked] {
		t.Errorf("revocations %v", after.Revocations)
	}
	if parts := apply.ChangedParts(before, after); !slices.Equal(parts, []string{"revocations", "signing keys"}) {
		t.Errorf("changed parts %v", parts)
	}
	// Changes names parts, as for AddEndpoint: nothing while the servers apply the record it built from, then the
	// parts the removal moved once they apply the new one.
	if got, err := iss.Changes(context.Background()); err != nil || got != nil {
		t.Errorf("changes %v, %v", got, err)
	}
	cl2 := newMemCluster(tok, "s1")
	iss.Cluster, iss.Resolver = cl2, cl2
	got, err := iss.Changes(context.Background())
	if err != nil || !slices.Equal(got, []string{"revocations", "signing keys"}) {
		t.Errorf("changes %v, %v", got, err)
	}
}

// A rerun over a record without the key and with a revocation that reaches the time asked for is done.
func TestRemoveEndpointRerunIsDone(t *testing.T) {
	w, start, user := removeWorld(t)
	at := time.Now().Add(time.Hour)
	tok, _, err := w.issuer(newMemCluster(start, "s1")).RemoveEndpoint(context.Background(), newSender, user, at, nil, false, nil, policyapply.OwedRevocations{})
	if err != nil {
		t.Fatal(err)
	}
	tok2, done, err := w.issuer(newMemCluster(tok, "s1")).RemoveEndpoint(context.Background(), newSender, user, at, nil, false, nil, policyapply.OwedRevocations{})
	if err != nil || !done || tok2 != tok {
		t.Fatalf("done %v err %v same %v", done, err, tok2 == tok)
	}
}

// The endpoint had two user keys, and a delete that was stopped revoked the first. The second one's older revocation,
// which a renewal left, does not cover its credential: the rerun raises it.
func TestRemoveEndpointRerunRaisesAnOlderRevocation(t *testing.T) {
	w, start, user := removeWorld(t)
	kp, err := nkeys.CreateUser()
	if err != nil {
		t.Fatal(err)
	}
	second, err := kp.PublicKey()
	if err != nil {
		t.Fatal(err)
	}
	at := time.Now().Add(time.Hour).Truncate(time.Second)
	ac := decode(t, start)
	ac.Revocations.Revoke(second, at.Add(-2*time.Hour))
	if start, err = ac.Encode(w.op); err != nil {
		t.Fatal(err)
	}
	tok, _, err := w.issuer(newMemCluster(start, "s1")).RemoveEndpoint(context.Background(), newSender, user, at, nil, false, nil, policyapply.OwedRevocations{})
	if err != nil {
		t.Fatal(err)
	}
	tok2, done, err := w.issuer(newMemCluster(tok, "s1")).RemoveEndpoint(context.Background(), newSender, second, at, nil, false, nil, policyapply.OwedRevocations{})
	if err != nil || done {
		t.Fatalf("done %v err %v", done, err)
	}
	after := decode(t, tok2)
	if after.Revocations[second] != at.Unix() || after.Revocations[user] != at.Unix() {
		t.Errorf("revocations %v, want both at %d", after.Revocations, at.Unix())
	}
	if parts := apply.ChangedParts(decode(t, tok), after); !slices.Equal(parts, []string{"revocations"}) {
		t.Errorf("changed parts %v", parts)
	}
}

func TestRemoveEndpointOnlyRevocation(t *testing.T) {
	w, _, user := removeWorld(t)
	at := time.Now().Add(time.Hour).Truncate(time.Second)
	// w.start never carried the new endpoint's key
	tok, done, err := w.issuer(newMemCluster(w.start, "s1")).RemoveEndpoint(context.Background(), newSender, user, at, nil, false, nil, policyapply.OwedRevocations{})
	if err != nil || done {
		t.Fatalf("done %v err %v", done, err)
	}
	before, after := decode(t, w.start), decode(t, tok)
	if after.Revocations[user] != at.Unix() || !slices.Equal(slices.Sorted(slices.Values(after.SigningKeys.Keys())), slices.Sorted(slices.Values(before.SigningKeys.Keys()))) {
		t.Errorf("revocations %v keys %v", after.Revocations, after.SigningKeys.Keys())
	}
	if parts := apply.ChangedParts(before, after); !slices.Equal(parts, []string{"revocations"}) {
		t.Errorf("changed parts %v", parts)
	}
}

// At done, servers that hold different records refuse: the removal is not proved on every server.
func TestRemoveEndpointMixedRefusedAtDone(t *testing.T) {
	w, start, user := removeWorld(t)
	at := time.Now().Add(time.Hour)
	time.Sleep(1100 * time.Millisecond) // distinct record ids need distinct issue seconds
	pend, _, err := w.issuer(newMemCluster(start, "s1")).RemoveEndpoint(context.Background(), newSender, user, at, nil, false, nil, policyapply.OwedRevocations{})
	if err != nil {
		t.Fatal(err)
	}
	cl := newMemCluster(start, "s1", "s2")
	cl.jwts["s2"] = pend
	iss := w.issuer(cl)
	iss.Partial = &PartialState{InForce: start, Pending: pend}
	_, done, err := iss.RemoveEndpoint(context.Background(), newSender, user, at, nil, false, nil, policyapply.OwedRevocations{})
	if err == nil || done || !strings.Contains(err.Error(), "the servers hold different records") {
		t.Fatalf("done %v err %v", done, err)
	}
}

func TestRemoveEndpointRefusals(t *testing.T) {
	w, start, user := removeWorld(t)
	ctx := context.Background()
	at := time.Now().Add(time.Hour)
	if _, _, err := w.issuer(newMemCluster(start, "s1")).RemoveEndpoint(ctx, "bar.d.y", user, at, nil, false, nil, policyapply.OwedRevocations{}); err == nil || !strings.Contains(err.Error(), "not an endpoint of owner") {
		t.Errorf("wrong owner: %v", err)
	}
}

// reSign is start with edit applied, signed by the operator.
func reSign(t *testing.T, w *epWorld, start string, edit func(*jwt.AccountClaims)) string {
	t.Helper()
	ac := decode(t, start)
	edit(ac)
	tok, err := ac.Encode(w.op)
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

// ADR 0204: a scoped key that is not in the key store is another tool's, whatever its role says. The delete removes
// mash's key and carries the other, also when mash's key is already gone.
func TestRemoveEndpointCarriesAForeignKeyNamedLikeTheEndpoint(t *testing.T) {
	w, start, user := removeWorld(t)
	other := pubOf(newEndpointKey())
	foreign := func(ac *jwt.AccountClaims) {
		sc := jwt.NewUserScope()
		sc.Key, sc.Role = other, newSender
		sc.Template.Pub.Allow.Add("theirs")
		ac.SigningKeys.AddScopedSigner(sc)
	}
	at := time.Now().Add(time.Hour)
	for name, from := range map[string]string{"with mash's key": start, "without it": w.start} {
		from = reSign(t, w, from, foreign)
		tok, done, err := w.issuer(newMemCluster(from, "s1")).RemoveEndpoint(context.Background(), newSender, user, at, nil, false, nil, policyapply.OwedRevocations{})
		if err != nil || done {
			t.Fatalf("%s: done %v, err %v", name, done, err)
		}
		after := decode(t, tok)
		if after.SigningKeys.Contains(w.newKey) || !after.SigningKeys.Contains(other) {
			t.Fatalf("%s: keys %v", name, after.SigningKeys.Keys())
		}
		sameScope(t, decode(t, from), after, other)
	}
}

// Mash's key under another role, or with no scope, would stay trusted after the delete: an error, nothing signed,
// whether or not the user key is revoked already.
func TestRemoveEndpointRefusesItsKeyUnderAnotherScope(t *testing.T) {
	w, start, user := removeWorld(t)
	at := time.Now().Add(time.Hour)
	for name, edit := range map[string]func(*jwt.AccountClaims){
		"another role": func(ac *jwt.AccountClaims) {
			sc := jwt.NewUserScope()
			sc.Key, sc.Role = w.newKey, "someone.else"
			ac.SigningKeys.AddScopedSigner(sc)
		},
		"no scope": func(ac *jwt.AccountClaims) {
			delete(ac.SigningKeys, w.newKey)
			ac.SigningKeys.Add(w.newKey)
		},
	} {
		for _, revoked := range []bool{false, true} {
			from := reSign(t, w, start, func(ac *jwt.AccountClaims) {
				edit(ac)
				if revoked {
					ac.Revoke(user)
				}
			})
			tok, done, err := w.issuer(newMemCluster(from, "s1")).RemoveEndpoint(context.Background(), newSender, user, at, nil, false, nil, policyapply.OwedRevocations{})
			if err == nil || done || tok != "" || !strings.Contains(err.Error(), "under another role or with no scope") {
				t.Errorf("%s, revoked %v: done %v, err %v", name, revoked, done, err)
			}
		}
	}
}

func TestRemoveEndpointNeverLowersARevocation(t *testing.T) {
	w, start, user := removeWorld(t)
	late := time.Now().Add(3 * time.Hour).Truncate(time.Second)
	ac := decode(t, start)
	ac.Revocations.Revoke(user, late)
	tok, err := ac.Encode(w.op)
	if err != nil {
		t.Fatal(err)
	}
	out, done, err := w.issuer(newMemCluster(tok, "s1")).RemoveEndpoint(context.Background(), newSender, user, late.Add(-2*time.Hour), nil, false, nil, policyapply.OwedRevocations{})
	if err != nil || done {
		t.Fatalf("done %v err %v", done, err)
	}
	after := decode(t, out)
	if after.Revocations[user] != late.Unix() || after.SigningKeys.Contains(w.newKey) {
		t.Errorf("revocation %d, want %d; key present %v", after.Revocations[user], late.Unix(), after.SigningKeys.Contains(w.newKey))
	}
}

// With keys named by the record in force, only those go: the key store's key, another tool's under the same role with
// other permissions, stays (#2706).
func TestRemoveEndpointRemovesOnlyWhatTheRecordNames(t *testing.T) {
	w, start, user := removeWorld(t)
	time.Sleep(1100 * time.Millisecond)
	iss := w.issuer(newMemCluster(start, "s1"))
	tok, done, err := iss.RemoveEndpoint(context.Background(), newSender, user, time.Now(), []string{w.foreign}, false, nil, policyapply.OwedRevocations{})
	if err == nil || done || tok != "" {
		t.Fatalf("a named key under another role: done = %v, err = %v", done, err)
	}
	other := jwt.NewUserScope()
	kp, _ := nkeys.CreateAccount()
	other.Key, other.Role = pubOf(kp), newSender
	other.Template.Pub.Allow.Add("other.>")
	ac := decode(t, start)
	ac.SigningKeys.AddScopedSigner(other)
	with, err := ac.Encode(w.op)
	if err != nil {
		t.Fatal(err)
	}
	// The key store holds w.newKey; the record names other.Key in its place.
	tok, done, err = w.issuer(newMemCluster(with, "s1")).RemoveEndpoint(context.Background(), newSender, user, time.Now(),
		[]string{other.Key}, false, nil, policyapply.OwedRevocations{})
	if err != nil || done {
		t.Fatalf("done = %v, err = %v", done, err)
	}
	after := decode(t, tok)
	if after.SigningKeys.Contains(other.Key) || !after.SigningKeys.Contains(w.newKey) {
		t.Errorf("keys %v", after.SigningKeys.Keys())
	}
}

// Two keys alike and the key file in place: only the key store's goes, the other is another tool's (#2706).
func TestRemoveEndpointKeepsAKeyLikeTheStoresOwn(t *testing.T) {
	w, start, user := removeWorld(t)
	time.Sleep(1100 * time.Millisecond)
	ac := decode(t, start)
	mine, _ := ac.SigningKeys.GetScope(w.newKey)
	kp, _ := nkeys.CreateAccount()
	alike := *(mine.(*jwt.UserScope))
	alike.Key = pubOf(kp)
	ac.SigningKeys.AddScopedSigner(&alike)
	with, err := ac.Encode(w.op)
	if err != nil {
		t.Fatal(err)
	}
	tok, done, err := w.issuer(newMemCluster(with, "s1")).RemoveEndpoint(context.Background(), newSender, user, time.Now(),
		[]string{w.newKey, alike.Key}, false, nil, policyapply.OwedRevocations{})
	if err != nil || done {
		t.Fatalf("done = %v, err = %v", done, err)
	}
	after := decode(t, tok)
	if after.SigningKeys.Contains(w.newKey) || !after.SigningKeys.Contains(alike.Key) {
		t.Errorf("keys %v", after.SigningKeys.Keys())
	}
}

// The rerun of a removal that replaced the record but did not finish: a key of the role that the record holds stays,
// though the key file now holds it; one no record holds, as a half-done create leaves, goes (#2706).
func TestRemoveEndpointRerunOfAFinishedWrite(t *testing.T) {
	w, start, user := removeWorld(t)
	time.Sleep(1100 * time.Millisecond)
	ac := decode(t, start)
	ac.Revocations = jwt.RevocationList{}
	at := time.Now()
	ac.Revocations.Revoke(user, at)
	with, err := ac.Encode(w.op)
	if err != nil {
		t.Fatal(err)
	}
	// w.newKey is the key the file holds, and it is in the account.
	tok, done, err := w.issuer(newMemCluster(with, "s1")).RemoveEndpoint(context.Background(), newSender, user, at,
		nil, true, []string{w.newKey}, policyapply.OwedRevocations{})
	if err != nil || !done || tok != with {
		t.Fatalf("recorded: done = %v, err = %v", done, err)
	}
	tok, done, err = w.issuer(newMemCluster(with, "s1")).RemoveEndpoint(context.Background(), newSender, user, time.Now(),
		nil, true, nil, policyapply.OwedRevocations{})
	if err != nil || done {
		t.Fatalf("unrecorded: done = %v, err = %v", done, err)
	}
	if decode(t, tok).SigningKeys.Contains(w.newKey) {
		t.Error("the unrecorded key was left")
	}
}

// Without a key for the endpoint in the key store (one made while the policy switch was off has none) only the user key
// is revoked, every signing key stays, and a rerun for the same time signs nothing.
func TestRemoveEndpointWithoutAStoredKeyOnlyRevokes(t *testing.T) {
	w, start, user := removeWorld(t)
	delete(w.keys.endpoints, newSender)
	at := time.Now().Add(time.Hour).Truncate(time.Second)
	tok, done, err := w.issuer(newMemCluster(start, "s1")).RemoveEndpoint(context.Background(), newSender, user, at, nil, true, nil, policyapply.OwedRevocations{})
	if err != nil || done {
		t.Fatalf("done %v err %v", done, err)
	}
	before, after := decode(t, start), decode(t, tok)
	if parts := apply.ChangedParts(before, after); !slices.Equal(parts, []string{"revocations"}) || after.Revocations[user] != at.Unix() {
		t.Errorf("changed parts %v, revocations %v", parts, after.Revocations)
	}
	if again, done, err := w.issuer(newMemCluster(tok, "s1")).RemoveEndpoint(context.Background(), newSender, user, at, nil, true, nil, policyapply.OwedRevocations{}); err != nil || !done || again != tok {
		t.Errorf("rerun: done %v err %v", done, err)
	}
}
