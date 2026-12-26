package policyserve

import (
	"context"
	"testing"
	"time"

	"github.com/nats-io/jwt/v2"
	"github.com/nats-io/nkeys"

	"github.com/bogworks/mash/internal/apply"
	"github.com/bogworks/mash/internal/policyapply"
)

// The two user-revoking writes of the issuer, each given what is owed.
var revokingWrites = map[string]func(*Issuer, string, time.Time, policyapply.OwedRevocations) (string, bool, error){
	"RevokeUsers": func(i *Issuer, user string, at time.Time, owed policyapply.OwedRevocations) (string, bool, error) {
		return i.RevokeUsers(context.Background(), newSender, []string{user}, at, false, owed)
	},
	"RemoveEndpoint": func(i *Issuer, user string, at time.Time, owed policyapply.OwedRevocations) (string, bool, error) {
		return i.RemoveEndpoint(context.Background(), newSender, user, at, nil, false, nil, owed)
	},
}

// #3029: the record signed puts back what the servers' record lost, and the write is done only when neither the record
// the servers apply nor any copy one stores lacks a revocation owed.
func TestRevokingWritesPutBackLostRevocations(t *testing.T) {
	for name, write := range revokingWrites {
		t.Run(name, func(t *testing.T) {
			w, start, user := removeWorld(t)
			at := time.Now().Add(time.Hour).Truncate(time.Second)
			u, _ := nkeys.CreateUser()
			other := pubOf(u)
			inForce := reSign(t, w, start, func(ac *jwt.AccountClaims) { ac.RevokeAt(other, time.Unix(100, 0)) })
			owed, err := policyapply.ReadOwedRevocations(context.Background(), inForce, nil, []string{user}, at)
			if err != nil {
				t.Fatal(err)
			}
			// A copy that revokes the write's own key and not the other one, older than the record signed next.
			stale := reSign(t, w, start, func(ac *jwt.AccountClaims) { ac.RevokeAt(user, at) })
			time.Sleep(1100 * time.Millisecond)
			tok, done, err := write(w.issuer(newMemCluster(start, "s1")), user, at, owed)
			if err != nil || done {
				t.Fatalf("done %v, err %v", done, err)
			}
			if got := decode(t, tok); got.Revocations[other] != 100 || got.Revocations[user] != at.Unix() {
				t.Fatalf("revocations %v", got.Revocations)
			}

			again, done, err := write(w.issuer(newMemCluster(tok, "s1")), user, at, owed)
			if err != nil || !done || again != tok {
				t.Errorf("nothing lacks one: done %v, err %v", done, err)
			}

			// The servers apply tok; one stored copy lost the other key's revocation.
			cl := newMemCluster(tok, "s1")
			cl.unknown = stale
			out, done, err := write(w.issuer(cl), user, at, owed)
			if err != nil || done {
				t.Fatalf("a stored copy lacks one: done %v, err %v", done, err)
			}
			if got := decode(t, out).Revocations[other]; got != 100 {
				t.Errorf("the other key is revoked at %d", got)
			}
		})
	}
}

// #3029: a rerun of a finished delete is done when the current key's date reaches the time asked for and is no earlier than
// the record in force has it. A run dated later raises it. A server that applies or stores an earlier one gets that date back.
func TestRemoveEndpointRerunPutsBackALoweredDate(t *testing.T) {
	w, start, user := removeWorld(t)
	at := time.Now().Add(2 * time.Hour).Truncate(time.Second)
	remove := func(cl *memCluster, at time.Time, owed policyapply.OwedRevocations) (string, bool, error) {
		return w.issuer(cl).RemoveEndpoint(context.Background(), newSender, user, at, nil, false, nil, owed)
	}
	finished, _, err := remove(newMemCluster(start, "s1"), at, policyapply.OwedRevocations{})
	if err != nil {
		t.Fatal(err)
	}
	lowered := reSign(t, w, finished, func(ac *jwt.AccountClaims) { ac.Revocations[user] = at.Unix() - 3600 })
	time.Sleep(1100 * time.Millisecond) // the lowered copy is older than the record applied
	finished = reSign(t, w, finished, func(*jwt.AccountClaims) {})
	stored := newMemCluster(finished, "s1")
	stored.unknown = lowered
	for name, tc := range map[string]struct {
		cl   *memCluster
		done bool
	}{
		"nothing lowered":      {newMemCluster(finished, "s1"), true},
		"applied lowered":      {newMemCluster(lowered, "s1"), false},
		"a stored one lowered": {stored, false},
	} {
		for run, when := range map[string]time.Time{"a later run": at.Add(time.Hour), "a run dated earlier": at.Add(-90 * time.Minute)} {
			owed, err := policyapply.ReadOwedRevocations(context.Background(), finished, nil, []string{user}, when)
			if err != nil {
				t.Fatal(err)
			}
			tok, done, err := remove(tc.cl, when, owed)
			if err != nil || done != (tc.done && !when.After(at)) {
				t.Fatalf("%s, %s: done %v, err %v", name, run, done, err)
			}
			if got, want := decode(t, tok).Revocations[user], max(at.Unix(), when.Unix()); got != want {
				t.Errorf("%s, %s: revoked at %d, want %d", name, run, got, want)
			}
		}
	}
}

// A post-quantum user key is listed by an ID: a delete finds its revocation by that, so its rerun is done and a later
// revocation of it is not lowered.
func TestRemoveEndpointFindsAPostQuantumKeysRevocation(t *testing.T) {
	w, start, _ := removeWorld(t)
	kp, err := nkeys.CreatePairWithAlg(nkeys.PrefixByteUser, nkeys.AlgMLDSA44)
	if err != nil {
		t.Fatal(err)
	}
	user := pubOf(kp)
	at := time.Now().Add(time.Hour).Truncate(time.Second)
	remove := func(from string, at time.Time) (string, bool, error) {
		return w.issuer(newMemCluster(from, "s1")).RemoveEndpoint(context.Background(), newSender, user, at, nil, false, nil,
			policyapply.OwedRevocations{})
	}
	tok, done, err := remove(start, at)
	if err != nil || done {
		t.Fatalf("done %v, err %v", done, err)
	}
	if again, done, err := remove(tok, at); err != nil || !done || again != tok {
		t.Errorf("rerun: done %v, err %v", done, err)
	}
	// Revoked later, with the scoped key still there.
	late := reSign(t, w, start, func(ac *jwt.AccountClaims) { ac.RevokeAt(user, at.Add(2*time.Hour)) })
	out, done, err := remove(late, at)
	if err != nil || done {
		t.Fatalf("later: done %v, err %v", done, err)
	}
	if got := decode(t, out).Revocations[apply.RevocationKey(user)]; got != at.Add(2*time.Hour).Unix() {
		t.Errorf("revoked at %d, want %d", got, at.Add(2*time.Hour).Unix())
	}
}
