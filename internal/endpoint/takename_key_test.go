package endpoint

import (
	"context"
	"errors"
	"testing"

	"github.com/bogworks/mash/internal/natsauth"
)

// The record gets another key between the lease and the second read of the directory: the name is not held.
func TestTakeNameAfterAChangeOfKey(t *testing.T) {
	f := newFixture(t, "a")
	e := f.client(t, "a")
	creds, user := f.e.Mint(t, taddr("a"))
	afterLeaseHook = func() {
		if _, err := f.adm.SetUser(context.Background(), taddr("a"), f.e.Account, f.users["a"], user); err != nil {
			t.Error(err)
		}
	}
	t.Cleanup(func() { afterLeaseHook = nil })
	err := e.TakeName(context.Background())
	afterLeaseHook = nil
	if !errors.Is(err, ErrCredsMismatch) || !errors.Is(err, natsauth.ErrOtherUser) {
		t.Fatalf("TakeName with another key in the record: %v, want ErrCredsMismatch and ErrOtherUser", err)
	}
	wantNameFree(t, f, "a")
	if !e.nc.IsConnected() || e.leaseKV != nil {
		t.Fatalf("connected %v, lease bucket %v", e.nc.IsConnected(), e.leaseKV)
	}
	f.creds["a"], f.users["a"] = creds, user
	next := f.client(t, "a")
	if err := next.TakeName(context.Background()); err != nil {
		t.Fatalf("TakeName with the new key: %v", err)
	}
	wantHolds(t, f, next)
}
