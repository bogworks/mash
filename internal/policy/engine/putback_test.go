package engine

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/nats-io/jwt/v2"
	"github.com/nats-io/nkeys"

	"github.com/bogworks/mash/internal/admin"
	"github.com/bogworks/mash/internal/apply"
	"github.com/bogworks/mash/internal/listset"
	"github.com/bogworks/mash/internal/store"
)

func userPub() string {
	u, _ := nkeys.CreateUser()
	p, _ := u.PublicKey()
	return p
}

// lostTwo is a record in force that revokes the earlier keys alice and bob at 100, and the record the servers hold,
// which lost both revocations.
func lostTwo(t *testing.T, w *createWorld) (committed, have, alice, bob string) {
	t.Helper()
	alice, bob = userPub(), userPub()
	have = w.keyedToken(t, threeEndpoints...)
	ac, err := jwt.DecodeAccountClaims(have)
	must(t, err)
	ac.RevokeAt(alice, time.Unix(100, 0))
	ac.RevokeAt(bob, time.Unix(100, 0))
	committed, err = ac.Encode(w.op)
	must(t, err)
	w.commit(committed)
	const at = "1970-01-01T00:01:40Z"
	w.issued.recs = []store.Issued{{PublicKey: alice, RevokedAt: at}, {PublicKey: bob, RevokedAt: at}}
	return committed, have, alice, bob
}

func revokes(t *testing.T, tok string, want map[string]int64) {
	t.Helper()
	ac, err := jwt.DecodeAccountClaims(tok)
	must(t, err)
	for k, at := range want {
		if got := ac.Revocations[k]; got != at {
			t.Errorf("%.8s revoked at %d, want %d", k, got, at)
		}
	}
}

// #3029: one stale write lost the revocations of two endpoints' keys. Each write repairs both, whichever endpoint it
// is for.
func TestOneWritePutsBackEveryLostRevocation(t *testing.T) {
	ctx := context.Background()
	at := time.Unix(200, 0)
	reissue := func(t *testing.T) (w *reissueWorld, alice, bob string) {
		w = newReissueWorld(t, threeEndpoints, "s1", "s2")
		_, have, alice, bob := lostTwo(t, w.createWorld)
		w.rd.Ledger = w.ledger
		w.cl = newFakeCluster(have, "s1", "s2")
		w.rd.Cluster = w.cl
		w.rev.from, w.rev.signer = have, w.op
		return w, alice, bob
	}
	t.Run("reissue", func(t *testing.T) {
		w, alice, bob := reissue(t)
		user := userPub()
		res, err := reissueEndpoint(ctx, w.rd, "acme.dev.c", w.rec.Generation, reissueOnce(user))
		must(t, err)
		if res.PutBack != 2 || w.cl.pushes != 1 {
			t.Errorf("put back %d, pushes %d", res.PutBack, w.cl.pushes)
		}
		revokes(t, w.cl.applied["s1"], map[string]int64{alice: 100, bob: 100, user: 100})
	})
	t.Run("a reissue that cancels one of them", func(t *testing.T) {
		w, alice, bob := reissue(t)
		user := userPub()
		var res ReissueEndpointResult
		res, err := reissueEndpoint(ctx, w.rd, "acme.dev.c", w.rec.Generation,
			func(ctx context.Context, _ func(context.Context) (nkeys.KeyPair, error), write ReissueWriteFunc) error {
				_, err := write(ctx, []string{user, alice}, at, func(context.Context) error { return nil })
				return err
			})
		must(t, err)
		if res.PutBack != 1 {
			t.Errorf("put back %d, want the other one", res.PutBack)
		}
		revokes(t, w.cl.applied["s1"], map[string]int64{alice: 200, bob: 100, user: 200})
	})
	t.Run("the earlier keys of a deleted endpoint", func(t *testing.T) {
		w, alice, bob := reissue(t)
		unlock, err := w.ledger.Lock(ctx)
		must(t, err)
		defer unlock()
		got, err := cancelKeys(ctx, w.rd, "acme.dev.gone", w.rec.Generation, []string{alice}, at, func(context.Context) error { return nil })
		must(t, err)
		if got.PutBack != 1 || w.cl.pushes != 1 {
			t.Errorf("put back %d, pushes %d", got.PutBack, w.cl.pushes)
		}
		revokes(t, w.cl.applied["s1"], map[string]int64{alice: 200, bob: 100})
	})
	t.Run("delete", func(t *testing.T) {
		w := newDeleteWorld(t, threeEndpoints, "s1", "s2")
		_, have, alice, bob := lostTwo(t, w.createWorld)
		w.dd.Ledger = w.ledger
		w.serversHold(have, have)
		w.rem.signer = w.op
		// A damaged entry of another endpoint's key does not stop the delete.
		w.issued.damaged = []error{&admin.DamagedEntryError{Key: userPub(), Reason: "unreadable entry"}}
		user := userPub()
		res, err := deleteHeld(ctx, w.dd, "acme.dev.c", w.rec.Generation, func(ctx context.Context, write DeleteWriteFunc) error {
			_, err := write(ctx, []string{user}, at, func(context.Context) error { return nil })
			return err
		})
		must(t, err)
		if res.PutBack != 2 || w.cl.pushes != 1 {
			t.Errorf("put back %d, pushes %d", res.PutBack, w.cl.pushes)
		}
		revokes(t, w.cl.applied["s1"], map[string]int64{alice: 100, bob: 100, user: 200})
	})
}

// A record that no longer fits with the revocations put back is refused before the servers change.
func TestPutBackOverTheSizeLimitPushesNothing(t *testing.T) {
	for _, lost := range []bool{false, true} {
		w := newReissueWorld(t, threeEndpoints, "s1", "s2")
		_, have, _, _ := lostTwo(t, w.createWorld)
		if !lost {
			w.commit(have)
			w.issued.recs = nil
		}
		w.rd.Ledger = w.ledger
		w.cl = newFakeCluster(have, "s1", "s2")
		w.rd.Cluster = w.cl
		w.rev.from, w.rev.signer = have, w.op
		// Room for the reissue's own revocation and no other.
		user := userPub()
		ac, err := jwt.DecodeAccountClaims(have)
		must(t, err)
		ac.RevokeAt(user, time.Unix(100, 0))
		own, err := ac.Encode(w.op)
		must(t, err)
		w.rd.Limits = []listset.ServerLimits{{Server: "s1", MaxAccountJWT: len(own)}}
		_, err = reissueEndpoint(context.Background(), w.rd, "acme.dev.c", w.rec.Generation, reissueOnce(user))
		if !lost {
			if err != nil || w.cl.pushes != 1 {
				t.Fatalf("nothing lost: err %v, pushes %d", err, w.cl.pushes)
			}
			continue
		}
		var se *CreateSizeError
		if !errors.As(err, &se) || w.cl.pushes != 0 || w.ledger.replaced != 0 {
			t.Fatalf("err %v, pushes %d, replacements %d", err, w.cl.pushes, w.ledger.replaced)
		}
	}
}

// A create puts nothing back: it goes on refusing, and says when lost revocations are all that differs.
func TestCreateRefusesLostRevocations(t *testing.T) {
	for _, tc := range []struct {
		name string
		held []string
		only bool
	}{
		{"revocations alone", []string{"acme.dev.a", "acme.ops.b"}, true},
		{"a scoped key too", []string{"acme.dev.a"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newCreateWorld(t, true)
			committed, err := jwt.DecodeAccountClaims(w.keyedToken(t, "acme.dev.a", "acme.ops.b"))
			must(t, err)
			u := userPub()
			committed.RevokeAt(u, time.Unix(100, 0))
			tok, err := committed.Encode(w.op)
			must(t, err)
			w.commit(tok)
			w.issued.recs = []store.Issued{{PublicKey: u, RevokedAt: "1970-01-01T00:01:40Z"}}
			have := w.keyedToken(t, tc.held...)
			w.adder.from, w.adder.tok, w.adder.done = have, have, false
			w.cl = newFakeCluster(have, "s1", "s2")
			w.d.Cluster = w.cl
			_, err = createEndpoint(context.Background(), w.d, "acme.dev.c", w.rec.Generation, nil)
			var re *CreateRecordError
			if !errors.As(err, &re) || re.OnlyRevocations != tc.only || w.cl.pushes != 0 {
				t.Fatalf("err = %v (%+v), pushes %d", err, re, w.cl.pushes)
			}
		})
	}
}

// A revocation list names a post-quantum key by its ID: a create refuses a record that lost its revocation, and goes
// through once the revocation is back.
func TestCreateFindsAPostQuantumKeysRevocation(t *testing.T) {
	kp, err := nkeys.CreatePairWithAlg(nkeys.PrefixByteUser, nkeys.AlgMLDSA44)
	must(t, err)
	pub, err := kp.PublicKey()
	must(t, err)
	w := newCreateWorld(t, true)
	ac, err := jwt.DecodeAccountClaims(w.keyedToken(t, "acme.dev.a", "acme.ops.b"))
	must(t, err)
	lost, err := ac.Encode(w.op)
	must(t, err)
	ac.RevokeAt(pub, time.Unix(100, 0))
	repaired, err := ac.Encode(w.op)
	must(t, err)
	w.commit(repaired)
	w.issued.recs = []store.Issued{{PublicKey: pub, RevokedAt: "1970-01-01T00:01:40Z"}}
	// What the signer makes of the repaired record: the new endpoint's key added, the rest carried.
	added, err := jwt.DecodeAccountClaims(w.keyedToken(t, threeEndpoints...))
	must(t, err)
	ac.SigningKeys = added.SigningKeys
	next, err := ac.Encode(w.op)
	must(t, err)
	create := func(have string) error {
		w.adder.from, w.adder.tok, w.adder.done = have, next, false
		w.cl = newFakeCluster(have, "s1", "s2")
		w.d.Cluster = w.cl
		_, err := createEndpoint(context.Background(), w.d, "acme.dev.c", w.rec.Generation, nil)
		return err
	}
	var re *CreateRecordError
	if err := create(lost); !errors.As(err, &re) || !re.OnlyRevocations || w.cl.pushes != 0 {
		t.Fatalf("lost: err %v, pushes %d", err, w.cl.pushes)
	}
	if err := create(repaired); err != nil || w.cl.pushes != 1 {
		t.Fatalf("repaired: err %v, pushes %d", err, w.cl.pushes)
	}
	inForce, err := w.ledger.InForceJWT()
	must(t, err)
	for _, tok := range []string{w.cl.applied["s1"], w.cl.applied["s2"], inForce} {
		revokes(t, tok, map[string]int64{apply.RevocationKey(pub): 100})
	}
}

// #3029: a delete stopped after its push and before the ledger was updated, with an earlier key's revocation lost
// since. The rerun finishes: the scoped key being gone is the removal itself.
func TestStoppedDeleteWithALostEarlierKeyFinishes(t *testing.T) {
	w := newDeleteWorld(t, threeEndpoints, "s1", "s2")
	user, earlier := userPub(), userPub()
	ac, err := jwt.DecodeAccountClaims(w.keyedToken(t, threeEndpoints...))
	must(t, err)
	ac.RevokeAt(earlier, time.Unix(100, 0))
	committed, err := ac.Encode(w.op)
	must(t, err)
	w.commit(committed)
	w.dd.Ledger = w.ledger
	ac, err = jwt.DecodeAccountClaims(w.keyedToken(t, "acme.dev.a", "acme.ops.b"))
	must(t, err)
	ac.RevokeAt(user, time.Unix(150, 0))
	have, err := ac.Encode(w.op)
	must(t, err)
	w.serversHold(have, have)
	w.rem.signer = w.op
	w.issued.recs = []store.Issued{{PublicKey: user}, {PublicKey: earlier, RevokedAt: "1970-01-01T00:01:40Z"}}

	res, err := deleteHeld(context.Background(), w.dd, "acme.dev.c", w.rec.Generation, func(ctx context.Context, write DeleteWriteFunc) error {
		_, err := write(ctx, []string{user, earlier}, time.Unix(200, 0), func(context.Context) error { return nil })
		return err
	})
	must(t, err)
	if res.PutBack != 0 || w.cl.pushes != 1 || w.ledger.replaced != 1 {
		t.Errorf("put back %d, pushes %d, replacements %d", res.PutBack, w.cl.pushes, w.ledger.replaced)
	}
	revokes(t, w.cl.applied["s1"], map[string]int64{user: 200, earlier: 200})
}
