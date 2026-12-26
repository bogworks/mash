package admin_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/bogworks/mash/internal/admin"
	"github.com/bogworks/mash/internal/store"
)

// longStep is longer than the shortened lock of these tests, and more than one refresh of it.
var longStep = expiryTTL + time.Second

// removable provisions name and then shortens the lock to expiryTTL, refreshed every refresh. The returned remove is
// DeprovisionIfUser with revoke as its revocation.
func removable(t *testing.T, name string, refresh time.Duration) (a *admin.Admin, js jetstream.JetStream, remove func(admin.RevokeHook) error) {
	t.Helper()
	e, a, js := setup(t)
	addr := ep(t, name)
	_, user := e.Mint(t, addr)
	if _, err := a.Provision(context.Background(), addr, user, e.Account, "", admin.Meta{}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(admin.SetLockTiming(expiryTTL, 300*time.Millisecond, fastPoll))
	t.Cleanup(admin.SetLockSafety(expirySafety))
	t.Cleanup(admin.SetLockRefresh(refresh))
	return a, js, func(h admin.RevokeHook) error {
		return a.WithRevoker(h).DeprovisionIfUser(context.Background(), addr, user)
	}
}

// step waits as a revocation does: until it is done or its context ends.
func step(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}

func TestARemovalMayTakeLongerThanItsLock(t *testing.T) {
	a, js, remove := removable(t, "alpha", expiryTTL/8)
	var other error
	err := remove(func(ctx context.Context, _ admin.NameLock, _ string) error {
		if err := step(ctx, longStep); err != nil {
			return err
		}
		_, other = a.AcquireLock(context.Background(), ep(t, "alpha").Flat())
		return nil
	})
	if err != nil {
		t.Fatalf("a slow removal: %v", err)
	}
	if other == nil || !strings.Contains(other.Error(), "lock held until") {
		t.Errorf("another admin's try for the lock meanwhile: %v, want that it is held", other)
	}
	if _, err := js.Stream(context.Background(), ep(t, "alpha").InboxStream()); !errors.Is(err, jetstream.ErrStreamNotFound) {
		t.Errorf("the inbox: %v", err)
	}
	lease, _ := js.KeyValue(context.Background(), store.LeaseBucket)
	if _, err := lease.Get(context.Background(), admin.LockKey(ep(t, "alpha").Flat())); !errors.Is(err, jetstream.ErrKeyNotFound) {
		t.Errorf("lock left behind: %v", err)
	}
}

func TestARemovalWhoseLockIsNotExtendedStops(t *testing.T) {
	a, js, remove := removable(t, "alpha", time.Hour)
	start := time.Now()
	var cause error
	err := remove(func(ctx context.Context, _ admin.NameLock, _ string) error {
		err := step(ctx, 2*longStep)
		cause = context.Cause(ctx)
		return err
	})
	if err == nil || !strings.Contains(err.Error(), "ran past the lock of o_dev_alpha") || !errors.Is(cause, admin.ErrLockExpiring) {
		t.Fatalf("got %v, cause %v", err, cause)
	}
	if d := time.Since(start); d > expiryTTL+time.Second {
		t.Errorf("stopped after %s", d)
	}
	intact(t, a, js, "alpha")
}

func TestARemovalThatLosesItsLockDuringTheRevocationStops(t *testing.T) {
	a, js, remove := removable(t, "alpha", expiryTTL/8)
	var taken uint64
	err := remove(func(ctx context.Context, _ admin.NameLock, _ string) error {
		taken = putLock(t, js, ep(t, "alpha").Flat(), time.Now().Add(time.Minute))
		return step(ctx, expiryTTL/2) // some refreshes, inside the first deadline
	})
	if !errors.Is(err, admin.ErrLockLost) || !admin.IsPartial(err) {
		t.Fatalf("got %v, want a partial removal whose lock was lost", err)
	}
	intact(t, a, js, "alpha")
	lease, _ := js.KeyValue(context.Background(), store.LeaseBucket)
	if e, err := lease.Get(context.Background(), admin.LockKey(ep(t, "alpha").Flat())); err != nil || e.Revision() != taken {
		t.Errorf("the other admin's lock was changed: %v", err)
	}
}

func TestWithNameLockMayTakeLongerThanTheLock(t *testing.T) {
	a, _, _ := removable(t, "alpha", expiryTTL/8)
	err := a.WithNameLock(context.Background(), ep(t, "alpha"), func(ctx context.Context, l admin.NameLock) error {
		if err := step(ctx, longStep); err != nil {
			return err
		}
		return l.Check(ctx)
	})
	if err != nil {
		t.Fatal(err)
	}
}

// The caller's own time still ends an operation whose lock is extended.
func TestTheCallersTimeEndsAnOperationWithARefreshedLock(t *testing.T) {
	a, _, _ := removable(t, "alpha", expiryTTL/8)
	ctx, cancel := context.WithTimeout(context.Background(), longStep)
	defer cancel()
	err := a.WithNameLock(ctx, ep(t, "alpha"), func(ctx context.Context, _ admin.NameLock) error {
		return step(ctx, 4*longStep)
	})
	if !errors.Is(err, context.DeadlineExceeded) || strings.Contains(err.Error(), "ran past the lock") {
		t.Fatalf("got %v", err)
	}
}
