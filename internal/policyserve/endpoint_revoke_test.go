package policyserve

import (
	"context"
	"github.com/nats-io/nkeys"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/jwt/v2"

	"github.com/bogworks/mash/internal/apply"
	"github.com/bogworks/mash/internal/policyapply"
)

// RevokeUsers adds one revocation and changes nothing else; the endpoint's scoped key stays.
func TestRevokeUserAddsOnlyTheRevocation(t *testing.T) {
	w, start, user := removeWorld(t) // start carries the endpoint's scoped key
	time.Sleep(1100 * time.Millisecond)
	iss := w.issuer(newMemCluster(start, "s1"))
	at := time.Now().Add(time.Hour).Truncate(time.Second)
	tok, done, err := iss.RevokeUsers(context.Background(), newSender, []string{user}, at, false, policyapply.OwedRevocations{})
	if err != nil || done {
		t.Fatalf("done %v err %v", done, err)
	}
	before, after := decode(t, start), decode(t, tok)
	if !slices.Equal(slices.Sorted(slices.Values(after.SigningKeys.Keys())), slices.Sorted(slices.Values(before.SigningKeys.Keys()))) {
		t.Fatalf("keys %v", after.SigningKeys.Keys())
	}
	for _, k := range []string{w.newKey, w.foreign, w.ownKey, w.keptKey} {
		sameScope(t, before, after, k)
	}
	if !after.SigningKeys.Contains(w.plain) {
		t.Error("the plain key was dropped")
	}
	if after.Revocations[user] != at.Unix() || len(after.Revocations) != len(before.Revocations)+1 || after.Revocations[w.revoked] != before.Revocations[w.revoked] {
		t.Errorf("revocations %v", after.Revocations)
	}
	if parts := apply.ChangedParts(before, after); !slices.Equal(parts, []string{"revocations"}) {
		t.Errorf("changed parts %v", parts)
	}
	if got, err := iss.Changes(context.Background()); err != nil || got != nil {
		t.Errorf("changes %v, %v", got, err)
	}
	cl2 := newMemCluster(tok, "s1")
	iss.Cluster, iss.Resolver = cl2, cl2
	got, err := iss.Changes(context.Background())
	if err != nil || !slices.Equal(got, []string{"revocations"}) {
		t.Errorf("changes %v, %v", got, err)
	}
}

// A rerun after a proved push has a later time: it pushes the revocation again, raised, with the same key entry and
// no new revocation entry (the list does not grow).
func TestRevokeUserRerunAfterAProvedPushRaisesTheRevocation(t *testing.T) {
	w, start, user := removeWorld(t)
	at := time.Now().Add(time.Hour).Truncate(time.Second)
	tok, done, err := w.issuer(newMemCluster(start, "s1")).RevokeUsers(context.Background(), newSender, []string{user}, at, false, policyapply.OwedRevocations{})
	if err != nil || done {
		t.Fatalf("first: done %v err %v", done, err)
	}
	tok2, done, err := w.issuer(newMemCluster(tok, "s1")).RevokeUsers(context.Background(), newSender, []string{user}, at.Add(time.Hour), false, policyapply.OwedRevocations{})
	if err != nil || done || tok2 == tok {
		t.Fatalf("done %v err %v same %v", done, err, tok2 == tok)
	}
	ac, first := decode(t, tok2), decode(t, tok)
	if got := ac.Revocations[user]; got != at.Add(time.Hour).Unix() {
		t.Errorf("revocation %d, want %d", got, at.Add(time.Hour).Unix())
	}
	if len(ac.Revocations) != len(first.Revocations) || len(ac.SigningKeys) != len(first.SigningKeys) {
		t.Errorf("revocations %d (was %d), keys %d (was %d)", len(ac.Revocations), len(first.Revocations), len(ac.SigningKeys), len(first.SigningKeys))
	}
}

// A revocation at the same time or later than at is done, with the record the servers agree on.
func TestRevokeUserRevocationAtOrAfterAtIsDone(t *testing.T) {
	w, start, user := removeWorld(t)
	at := time.Now().Add(time.Hour).Truncate(time.Second)
	tok, _, err := w.issuer(newMemCluster(start, "s1")).RevokeUsers(context.Background(), newSender, []string{user}, at, false, policyapply.OwedRevocations{})
	if err != nil {
		t.Fatal(err)
	}
	tok2, done, err := w.issuer(newMemCluster(tok, "s1")).RevokeUsers(context.Background(), newSender, []string{user}, at, false, policyapply.OwedRevocations{})
	if err != nil || !done || tok2 != tok {
		t.Fatalf("done %v err %v same %v", done, err, tok2 == tok)
	}
}

// A key that already carries an older revocation (a migrated key: the migration revoked it before its same-key
// credential) is not done: the revocation is raised to at and pushed, and everything else is unchanged.
func TestRevokeUserAnOlderRevocationIsRaised(t *testing.T) {
	w, start, user := removeWorld(t)
	at := time.Now().Add(time.Hour).Truncate(time.Second)
	old := at.Add(-30 * time.Minute)
	ac := decode(t, start)
	ac.Revocations.Revoke(user, old)
	tok, err := ac.Encode(w.op)
	if err != nil {
		t.Fatal(err)
	}
	out, done, err := w.issuer(newMemCluster(tok, "s1")).RevokeUsers(context.Background(), newSender, []string{user}, at, false, policyapply.OwedRevocations{})
	if err != nil || done || out == tok {
		t.Fatalf("done %v err %v same %v", done, err, out == tok)
	}
	got := decode(t, out)
	if got.Revocations[user] != at.Unix() {
		t.Errorf("revocation %d, want %d", got.Revocations[user], at.Unix())
	}
	if len(got.Revocations) != len(ac.Revocations) || len(got.SigningKeys) != len(ac.SigningKeys) {
		t.Errorf("revocations %d (was %d), keys %d (was %d)", len(got.Revocations), len(ac.Revocations), len(got.SigningKeys), len(ac.SigningKeys))
	}
}

// A revocation already at a later time is neither lowered nor rewritten: the call is done.
func TestRevokeUserNeverLowersARevocation(t *testing.T) {
	w, start, user := removeWorld(t)
	late := time.Now().Add(3 * time.Hour).Truncate(time.Second)
	ac := decode(t, start)
	ac.Revocations.Revoke(user, late)
	tok, err := ac.Encode(w.op)
	if err != nil {
		t.Fatal(err)
	}
	out, done, err := w.issuer(newMemCluster(tok, "s1")).RevokeUsers(context.Background(), newSender, []string{user}, late.Add(-2*time.Hour), false, policyapply.OwedRevocations{})
	if err != nil || !done || out != tok {
		t.Fatalf("done %v err %v same %v", done, err, out == tok)
	}
	if got := decode(t, out).Revocations[user]; got != late.Unix() {
		t.Errorf("revocation %d, want %d", got, late.Unix())
	}
}

// An account without the endpoint's scoped key (never migrated) is refused.
func TestRevokeUserWithoutScopedKeyRefused(t *testing.T) {
	w, _, user := removeWorld(t)
	_, done, err := w.issuer(newMemCluster(w.start, "s1")).RevokeUsers(context.Background(), newSender, []string{user}, time.Now().Add(time.Hour), false, policyapply.OwedRevocations{})
	if err == nil || done || !strings.Contains(err.Error(), "has no scoped key in the account") {
		t.Fatalf("done %v err %v", done, err)
	}
}

// ADR 0204: a scoped key that is not in the key store is another tool's, whatever its role says. The reissue carries it
// unchanged; it does not stand in for mash's own key when that is gone.
func TestRevokeUserCarriesAForeignKeyNamedLikeTheEndpoint(t *testing.T) {
	w, start, user := removeWorld(t)
	other := pubOf(newEndpointKey())
	foreign := func(ac *jwt.AccountClaims) {
		sc := jwt.NewUserScope()
		sc.Key, sc.Role = other, newSender
		sc.Template.Pub.Allow.Add("theirs")
		ac.SigningKeys.AddScopedSigner(sc)
	}
	at := time.Now().Add(time.Hour)
	from := reSign(t, w, start, foreign)
	tok, done, err := w.issuer(newMemCluster(from, "s1")).RevokeUsers(context.Background(), newSender, []string{user}, at, false, policyapply.OwedRevocations{})
	if err != nil || done {
		t.Fatalf("done %v, err %v", done, err)
	}
	before, after := decode(t, from), decode(t, tok)
	sameScope(t, before, after, other)
	sameScope(t, before, after, w.newKey)
	if parts := apply.ChangedParts(before, after); !slices.Equal(parts, []string{"revocations"}) {
		t.Errorf("changed parts %v", parts)
	}
	_, _, err = w.issuer(newMemCluster(reSign(t, w, w.start, foreign), "s1")).RevokeUsers(context.Background(), newSender, []string{user}, at, false, policyapply.OwedRevocations{})
	if err == nil || !strings.Contains(err.Error(), "has no scoped key in the account") {
		t.Errorf("without mash's key: %v", err)
	}
}

// Mash's key under another role, or with no scope, gives the new credential other rights: an error, nothing signed,
// whether or not the old user key is revoked already.
func TestRevokeUserRefusesItsKeyUnderAnotherScope(t *testing.T) {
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
					ac.Revocations.Revoke(user, at)
				}
			})
			tok, done, err := w.issuer(newMemCluster(from, "s1")).RevokeUsers(context.Background(), newSender, []string{user}, at, false, policyapply.OwedRevocations{})
			if err == nil || done || tok != "" || !strings.Contains(err.Error(), "under another role or with no scope") {
				t.Errorf("%s, revoked %v: done %v, err %v", name, revoked, done, err)
			}
		}
	}
}

func TestRevokeUserMixedRefusedAtDone(t *testing.T) {
	w, start, user := removeWorld(t)
	at := time.Now().Add(time.Hour)
	time.Sleep(1100 * time.Millisecond)
	pend, _, err := w.issuer(newMemCluster(start, "s1")).RevokeUsers(context.Background(), newSender, []string{user}, at, false, policyapply.OwedRevocations{})
	if err != nil {
		t.Fatal(err)
	}
	cl := newMemCluster(start, "s1", "s2")
	cl.jwts["s2"] = pend
	iss := w.issuer(cl)
	iss.Partial = &PartialState{InForce: start, Pending: pend}
	_, done, err := iss.RevokeUsers(context.Background(), newSender, []string{user}, at, false, policyapply.OwedRevocations{})
	if err == nil || done || !strings.Contains(err.Error(), "the servers hold different records") {
		t.Fatalf("done %v err %v", done, err)
	}
}

func TestRevokeUserWrongOwnerRefused(t *testing.T) {
	w, start, user := removeWorld(t)
	if _, _, err := w.issuer(newMemCluster(start, "s1")).RevokeUsers(context.Background(), "bar.d.y", []string{user}, time.Now().Add(time.Hour), false, policyapply.OwedRevocations{}); err == nil || !strings.Contains(err.Error(), "not an endpoint of owner") {
		t.Errorf("wrong owner: %v", err)
	}
}

// Several keys go in one record, each revoked at the same time; the write is done only when all of them are. The keys
// of an endpoint that has no scoped key any more can be revoked with keysOnly alone.
func TestRevokeUsersSeveralKeys(t *testing.T) {
	ctx := context.Background()
	w, start, user := removeWorld(t)
	u, _ := nkeys.CreateUser()
	earlier := pubOf(u)
	at := time.Now().Add(time.Hour).Truncate(time.Second)
	one, done, err := w.issuer(newMemCluster(start, "s1")).RevokeUsers(ctx, newSender, []string{user}, at, false, policyapply.OwedRevocations{})
	if err != nil || done {
		t.Fatalf("one key: done %v err %v", done, err)
	}
	both, done, err := w.issuer(newMemCluster(one, "s1")).RevokeUsers(ctx, newSender, []string{user, earlier}, at, false, policyapply.OwedRevocations{})
	if err != nil || done {
		t.Fatalf("one of two revoked: done %v err %v", done, err)
	}
	if got := decode(t, both).Revocations; got[user] != at.Unix() || got[earlier] != at.Unix() {
		t.Errorf("revocations %v", got)
	}
	if _, done, err = w.issuer(newMemCluster(both, "s1")).RevokeUsers(ctx, newSender, []string{user, earlier}, at, false, policyapply.OwedRevocations{}); err != nil || !done {
		t.Errorf("both revoked: done %v err %v", done, err)
	}
	gone := w.issuer(newMemCluster(w.start, "s1")) // w.start has no scoped key for the endpoint
	if _, _, err := gone.RevokeUsers(ctx, newSender, []string{user}, at, false, policyapply.OwedRevocations{}); err == nil {
		t.Error("a reissue went on without the scoped key")
	}
	tok, done, err := gone.RevokeUsers(ctx, newSender, []string{user, earlier}, at, true, policyapply.OwedRevocations{})
	if err != nil || done {
		t.Fatalf("keysOnly: done %v err %v", done, err)
	}
	if got := decode(t, tok).Revocations; got[user] != at.Unix() || got[earlier] != at.Unix() {
		t.Errorf("keysOnly: revocations %v", got)
	}
}

// A server that applies the revocation and stores a record without it, or with an older one, is not done: the write is
// pushed again, and only when no copy lacks it is there nothing to do.
func TestRevokeUserRepairsAStoredCopyThatLostTheRevocation(t *testing.T) {
	ctx := context.Background()
	w, start, user := removeWorld(t)
	at := time.Now().Add(time.Hour).Truncate(time.Second)
	time.Sleep(1100 * time.Millisecond) // each record is issued in a later second than the one before
	older, _, err := w.issuer(newMemCluster(start, "s1")).RevokeUsers(ctx, newSender, []string{user}, at.Add(-time.Minute), false, policyapply.OwedRevocations{})
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(1100 * time.Millisecond)
	good, _, err := w.issuer(newMemCluster(older, "s1")).RevokeUsers(ctx, newSender, []string{user}, at, false, policyapply.OwedRevocations{})
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(1100 * time.Millisecond)
	for name, tc := range map[string]struct {
		stored string
		done   bool
	}{"none": {start, false}, "older": {older, false}, "same": {good, true}} {
		t.Run(name, func(t *testing.T) {
			cl := newMemCluster(good, "s1")
			cl.unknown = tc.stored
			tok, done, err := w.issuer(cl).RevokeUsers(ctx, newSender, []string{user}, at, false, policyapply.OwedRevocations{})
			if err != nil || done != tc.done || (tok == good) != tc.done {
				t.Fatalf("done %v, err %v, the same record %v", done, err, tok == good)
			}
			if got := decode(t, tok).Revocations[user]; got != at.Unix() {
				t.Errorf("revoked at %d, want %d", got, at.Unix())
			}
		})
	}
	t.Run("a stored copy is not read", func(t *testing.T) {
		cl := newMemCluster(good, "s1", "s2")
		iss := w.issuer(cl)
		iss.Resolver, iss.Servers = quietCluster{memCluster: cl, oneStored: true}, 2
		if _, done, err := iss.RevokeUsers(ctx, newSender, []string{user}, at, false, policyapply.OwedRevocations{}); err == nil || done {
			t.Fatalf("done %v, err %v", done, err)
		}
	})
}

// A post-quantum key is in the revocation list by its ID.
func TestRevokeUserPostQuantumKeyIsDone(t *testing.T) {
	ctx := context.Background()
	w, start, _ := removeWorld(t)
	kp, err := nkeys.CreatePairWithAlg(nkeys.PrefixByteUser, nkeys.AlgMLDSA44)
	if err != nil {
		t.Fatal(err)
	}
	user := pubOf(kp)
	at := time.Now().Add(time.Hour).Truncate(time.Second)
	tok, done, err := w.issuer(newMemCluster(start, "s1")).RevokeUsers(ctx, newSender, []string{user}, at, false, policyapply.OwedRevocations{})
	if err != nil || done || decode(t, tok).Revocations[apply.RevocationKey(user)] != at.Unix() {
		t.Fatalf("done %v, err %v", done, err)
	}
	if _, done, err := w.issuer(newMemCluster(tok, "s1")).RevokeUsers(ctx, newSender, []string{user}, at, false, policyapply.OwedRevocations{}); err != nil || !done {
		t.Fatalf("again: done %v, err %v", done, err)
	}
}
