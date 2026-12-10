package engine

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/bogworks/mash/internal/admin"
	"github.com/bogworks/mash/internal/store"
)

type fakeEndpoints struct {
	recs   []store.Record
	issued []store.Issued
	err    error
	lists  int
	reads  int
}

func (f *fakeEndpoints) List(context.Context) ([]store.Record, []admin.BadRecord, error) {
	f.lists++
	return f.recs, nil, f.err
}

func (f *fakeEndpoints) Issued(context.Context) ([]store.Issued, bool, error) {
	f.reads++
	return f.issued, true, nil
}

func ep(owner, name, user string) store.Record {
	return store.Record{Owner: owner, Group: "g", Instance: name, User: user}
}

func TestUnbound(t *testing.T) {
	f := &fakeEndpoints{
		recs: []store.Record{
			ep("o", "zed", "Uz"),      // legacy: no issue record at all
			ep("o", "migrated", "Um"), // generation 0 with the tag
			ep("o", "policy", "Up"),   // created under generation 3
			ep("o", "alpha", "Ua"),    // legacy: generation 0, no tag
			ep("o", "revoked", "Ur"),  // its only record is revoked
			ep("x", "other", "Uo"),    // another owner
		},
		issued: []store.Issued{
			{PublicKey: "Um", Tags: []string{store.TagResigned}},
			{PublicKey: "Up", Generation: 3},
			{PublicKey: "Ua", Tags: []string{"other"}},
			{PublicKey: "Ur", Generation: 3, RevokedAt: "2026-01-01T00:00:00Z"},
			{PublicKey: "Uo"},
		},
	}
	got, err := Unbound(context.Background(), f, "o")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"o.g.alpha", "o.g.revoked", "o.g.zed"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("unbound = %v, want %v", got, want)
	}
	if f.lists != 1 || f.reads != 1 {
		t.Fatalf("reads: list %d issued %d, want one each", f.lists, f.reads)
	}
}

func TestUnboundNoneWhenAllBound(t *testing.T) {
	f := &fakeEndpoints{
		recs:   []store.Record{ep("o", "a", "Ua"), ep("o", "b", "Ub")},
		issued: []store.Issued{{PublicKey: "Ua", Generation: 1}, {PublicKey: "Ub", Tags: []string{store.TagResigned}}},
	}
	got, err := Unbound(context.Background(), f, "o")
	if err != nil || len(got) != 0 {
		t.Fatalf("got %v, %v; want none", got, err)
	}
}

func TestUnboundListError(t *testing.T) {
	f := &fakeEndpoints{err: errors.New("down")}
	if _, err := Unbound(context.Background(), f, "o"); err == nil {
		t.Fatal("want the list error")
	}
}
