package engine

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/nats-io/nkeys"

	"github.com/bogworks/mash/internal/admin"
	"github.com/bogworks/mash/internal/apply"
	"github.com/bogworks/mash/internal/store"
)

type fakeEndpoints struct {
	recs    []store.Record
	bad     []admin.BadRecord
	issued  []store.Issued
	revs    map[string]int64
	err     error
	revErr  error
	lists   int
	reads   int
	revokes int
}

func (f *fakeEndpoints) List(context.Context) ([]store.Record, []admin.BadRecord, error) {
	f.lists++
	return f.recs, f.bad, f.err
}

func (f *fakeEndpoints) Issued(context.Context) ([]store.Issued, bool, error) {
	f.reads++
	return f.issued, true, nil
}

func (f *fakeEndpoints) Revocations(context.Context) (map[string]int64, error) {
	f.revokes++
	return f.revs, f.revErr
}

func ep(owner, name, user string) store.Record {
	return store.Record{Owner: owner, Group: "g", Instance: name, User: user}
}

const issuedAt = "2026-02-01T00:00:00Z"

var issuedUnix = time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC).Unix()

func TestUnbound(t *testing.T) {
	f := &fakeEndpoints{
		recs: []store.Record{
			ep("o", "zed", "Uz"),       // legacy: no issue record at all
			ep("o", "migrated", "Um"),  // tagged, old key revoked before the new credential: finished
			ep("o", "midway", "Ud"),    // tagged at step 2, old key not revoked yet
			ep("o", "policy", "Up"),    // created under generation 3
			ep("o", "alpha", "Ua"),     // legacy: generation 0, no tag
			ep("o", "revoked", "Ur"),   // legacy record, key revoked after it was issued: dead
			ep("o", "exact", "Ue"),     // key revoked at the issue time: dead
			ep("o", "killed", "Uk"),    // policy endpoint killed by a delete: dead
			ep("o", "marked", "Uq"),    // record marked revoked
			ep("o", "legacyrev", "Ul"), // legacy, revoked before it was issued: still legacy
			ep("x", "other", "Uo"),     // another owner
		},
		issued: []store.Issued{
			{PublicKey: "Um", IssuedAt: issuedAt, Tags: []string{store.IssuedTagResigned}},
			{PublicKey: "Ud", IssuedAt: issuedAt, Tags: []string{store.IssuedTagResigned}},
			{PublicKey: "Up", IssuedAt: issuedAt, Generation: 3},
			{PublicKey: "Ua", IssuedAt: issuedAt, Tags: []string{"other"}},
			{PublicKey: "Ur", IssuedAt: issuedAt},
			{PublicKey: "Ue", IssuedAt: issuedAt},
			{PublicKey: "Uk", IssuedAt: issuedAt, Generation: 3},
			{PublicKey: "Uq", IssuedAt: issuedAt, RevokedAt: "2026-03-01T00:00:00Z"},
			{PublicKey: "Ul", IssuedAt: issuedAt},
			{PublicKey: "Uo"},
		},
		revs: map[string]int64{
			"Um": issuedUnix - 1,
			"Ur": issuedUnix + 100,
			"Ue": issuedUnix,
			"Uk": issuedUnix + 5,
			"Ul": issuedUnix - 50,
		},
	}
	got, _, err := Unbound(context.Background(), f, "o")
	if err != nil {
		t.Fatal(err)
	}
	// legacyrev: a revocation before the issue time does not kill the record, and a legacy one stays named.
	want := []string{"o.g.alpha", "o.g.legacyrev", "o.g.midway", "o.g.zed"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("unbound = %v, want %v", got, want)
	}
	if f.lists != 1 || f.reads != 1 || f.revokes != 1 {
		t.Fatalf("reads: list %d issued %d revocations %d, want one each", f.lists, f.reads, f.revokes)
	}
}

func TestUnboundTaggedNotYetRevokedIsNamed(t *testing.T) {
	f := &fakeEndpoints{recs: []store.Record{ep("o", "a", "Ua")},
		issued: []store.Issued{{PublicKey: "Ua", IssuedAt: issuedAt, Tags: []string{store.IssuedTagResigned}}}}
	got, _, err := Unbound(context.Background(), f, "o")
	if err != nil || !reflect.DeepEqual(got, []string{"o.g.a"}) {
		t.Fatalf("got %v, %v; want o.g.a", got, err)
	}
}

func TestUnboundTaggedAfterStep4IsBound(t *testing.T) {
	f := &fakeEndpoints{recs: []store.Record{ep("o", "a", "Ua")},
		issued: []store.Issued{{PublicKey: "Ua", IssuedAt: issuedAt, Tags: []string{store.IssuedTagResigned}}},
		revs:   map[string]int64{"Ua": issuedUnix - 1}}
	got, _, err := Unbound(context.Background(), f, "o")
	if err != nil || len(got) != 0 {
		t.Fatalf("got %v, %v; want none", got, err)
	}
}

func TestUnboundRevocationError(t *testing.T) {
	f := &fakeEndpoints{revErr: errors.New("no account record")}
	if _, _, err := Unbound(context.Background(), f, "o"); err == nil {
		t.Fatal("want the revocations error")
	}
}

func TestUnboundNoneWhenAllBound(t *testing.T) {
	f := &fakeEndpoints{
		recs:   []store.Record{ep("o", "a", "Ua"), ep("o", "b", "Ub")},
		issued: []store.Issued{{PublicKey: "Ua", Generation: 1}, {PublicKey: "Ub", IssuedAt: issuedAt, Tags: []string{store.IssuedTagResigned}}},
		revs:   map[string]int64{"Ub": issuedUnix - 1},
	}
	got, _, err := Unbound(context.Background(), f, "o")
	if err != nil || len(got) != 0 {
		t.Fatalf("got %v, %v; want none", got, err)
	}
}

func TestUnboundListError(t *testing.T) {
	f := &fakeEndpoints{err: errors.New("down")}
	if _, _, err := Unbound(context.Background(), f, "o"); err == nil {
		t.Fatal("want the list error")
	}
}

// A migration is finished only by a revocation that reaches the issue time minus one second: an older one is from an
// earlier reissue of the key.
func TestUnboundOlderRevocationDoesNotFinishMigration(t *testing.T) {
	for _, c := range []struct {
		name, at string
		rev      int64
		want     []string
	}{
		{"two seconds before", issuedAt, issuedUnix - 2, []string{"o.g.a"}},
		{"long before", issuedAt, issuedUnix - 3600, []string{"o.g.a"}},
		{"no issue time", "", issuedUnix, []string{"o.g.a"}},
		{"one second before", issuedAt, issuedUnix - 1, nil},
	} {
		f := &fakeEndpoints{recs: []store.Record{ep("o", "a", "Ua")},
			issued: []store.Issued{{PublicKey: "Ua", IssuedAt: c.at, Tags: []string{store.IssuedTagResigned}}},
			revs:   map[string]int64{"Ua": c.rev}}
		got, _, err := Unbound(context.Background(), f, "o")
		if err != nil || !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: got %v, %v; want %v", c.name, got, err, c.want)
		}
	}
}

func TestUnboundReturnsUnreadableRecords(t *testing.T) {
	bad := []admin.BadRecord{{Key: "o.g.broken", Error: "not JSON"}}
	for _, revErr := range []error{nil, errors.New("no account record")} {
		f := &fakeEndpoints{bad: bad, revErr: revErr}
		_, got, err := Unbound(context.Background(), f, "o")
		if !errors.Is(err, revErr) || !reflect.DeepEqual(got, bad) {
			t.Errorf("got %v, %v; want %v, %v", got, err, bad, revErr)
		}
	}
}

// The account's revocations name a post-quantum key by its ID: one that is revoked is dead, not unbound.
func TestUnboundFindsAPostQuantumKeysRevocation(t *testing.T) {
	kp, err := nkeys.CreatePairWithAlg(nkeys.PrefixByteUser, nkeys.AlgMLDSA44)
	must(t, err)
	pub, err := kp.PublicKey()
	must(t, err)
	f := &fakeEndpoints{recs: []store.Record{ep("o", "a", pub)}, issued: []store.Issued{{PublicKey: pub, IssuedAt: issuedAt}},
		revs: map[string]int64{apply.RevocationKey(pub): issuedUnix}}
	if got, _, err := Unbound(context.Background(), f, "o"); err != nil || len(got) != 0 {
		t.Fatalf("%v, %v", got, err)
	}
}
