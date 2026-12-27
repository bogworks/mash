package admin_test

import (
	"context"
	"errors"
	"fmt"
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
	t.Cleanup(admin.SetLockSafety(expiryTTL / 2))
	var start time.Time
	seam(t, admin.SetAfterLockAcquired, func() { start = time.Now() })
	var cause error
	var ran time.Duration
	err := remove(func(ctx context.Context, _ admin.NameLock, _ string) error {
		err := step(ctx, 2*longStep)
		cause, ran = context.Cause(ctx), time.Since(start)
		return err
	})
	if err == nil || !strings.Contains(err.Error(), "ran past the lock of o_dev_alpha") || !errors.Is(cause, admin.ErrLockExpiring) {
		t.Fatalf("got %v, cause %v", err, cause)
	}
	if ran > expiryTTL-100*time.Millisecond {
		t.Errorf("the revocation was stopped after %s, with a lock of %s", ran, expiryTTL)
	}
	intact(t, a, js, "alpha")
}

// The refresh that finds the lock lost ends a revocation that is running. One that does not end finishes, and the removal
// stops after it.
func TestARemovalThatLosesItsLockDuringTheRevocationStops(t *testing.T) {
	for _, hangs := range []bool{false, true} {
		t.Run(fmt.Sprint("hangs=", hangs), func(t *testing.T) {
			a, js, remove := removable(t, "alpha", expiryTTL/8)
			var taken uint64
			var cause error
			err := remove(func(ctx context.Context, _ admin.NameLock, _ string) error {
				taken = putLock(t, js, ep(t, "alpha").Flat(), time.Now().Add(time.Minute))
				err := step(ctx, longStep)
				cause = context.Cause(ctx)
				if hangs {
					return nil
				}
				return err
			})
			if !errors.Is(cause, admin.ErrLockLost) {
				t.Errorf("the revocation ended with cause %v, want that the lock was lost", cause)
			}
			if !errors.Is(err, admin.ErrLockLost) || admin.IsPartial(err) != hangs {
				t.Fatalf("got %v (partial %v), want a lost lock", err, admin.IsPartial(err))
			}
			if !hangs && !strings.Contains(err.Error(), "it may already be in force on some servers; nothing was removed") {
				t.Errorf("got %v", err)
			}
			intact(t, a, js, "alpha")
			lease, _ := js.KeyValue(context.Background(), store.LeaseBucket)
			if e, err := lease.Get(context.Background(), admin.LockKey(ep(t, "alpha").Flat())); err != nil || e.Revision() != taken {
				t.Errorf("the other admin's lock was changed: %v", err)
			}
		})
	}
}

// A step that goes on after the operation's time has ended does not keep the lock from others.
func TestAStepThatHangsDoesNotKeepTheLock(t *testing.T) {
	a, _, _ := removable(t, "alpha", expiryTTL/8)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	err := a.WithNameLock(ctx, ep(t, "alpha"), func(ctx context.Context, l admin.NameLock) error {
		cancel()
		var err error
		for end := time.Now().Add(5 * expiryTTL); time.Now().Before(end); {
			var free func()
			if free, err = a.AcquireLock(context.Background(), ep(t, "alpha").Flat()); err == nil {
				defer free()
				if err := l.Check(context.Background()); !errors.Is(err, admin.ErrLockLost) {
					t.Errorf("the first one's check: %v, want that the lock was lost", err)
				}
				return nil
			}
		}
		return err
	})
	if err != nil {
		t.Fatalf("nobody else could take the lock: %v", err)
	}
}

// Two administrators: the second takes the lock while the first revokes (its clock says that it expired). The first may
// change nothing from then on and is ended, and the second keeps the lock to its end.
func TestTheLockIsNeverHeldByTwo(t *testing.T) {
	e, a, js := setup(t)
	addr := ep(t, "alpha")
	_, user := e.Mint(t, addr)
	ctx := context.Background()
	if _, err := a.Provision(ctx, addr, user, e.Account, "", admin.Meta{}); err != nil {
		t.Fatal(err)
	}
	b := secondAdmin(t, e, store.DefaultLimits())
	b.UseClock(func() time.Time { return time.Now().Add(time.Hour) })
	t.Cleanup(admin.SetLockTiming(ttl30, longWait, fastPoll))
	t.Cleanup(admin.SetLockRefresh(300 * time.Millisecond))
	second := make(chan error, 1)
	var cause error
	err := a.WithRevoker(func(actx context.Context, first admin.NameLock, _ string) error {
		if err := first.Check(actx); err != nil {
			t.Errorf("the first one's check while it is alone: %v", err)
		}
		ended := make(chan struct{})
		go func() {
			second <- b.WithNameLock(ctx, addr, func(bctx context.Context, l admin.NameLock) error {
				if err := first.Check(ctx); !errors.Is(err, admin.ErrLockLost) {
					t.Errorf("both hold the lock: the first one's check says %v", err)
				}
				<-ended
				if err := step(bctx, time.Second); err != nil { // some refreshes of its own
					return err
				}
				return l.Check(bctx)
			})
		}()
		err := step(actx, ttl30-10*time.Second)
		cause = context.Cause(actx)
		close(ended)
		return err
	}).DeprovisionIfUser(ctx, addr, user)
	if !errors.Is(err, admin.ErrLockLost) || !errors.Is(cause, admin.ErrLockLost) {
		t.Errorf("the first one: %v, cause %v, want a lost lock", err, cause)
	}
	if err := <-second; err != nil {
		t.Errorf("the second one: %v", err)
	}
	intact(t, a, js, "alpha")
}

// An extension that was stored although its answer did not come leaves an entry of this lock that is newer than the one it
// knows of. Only such an entry is still this lock.
func TestAnExtensionWithoutAnAnswer(t *testing.T) {
	for _, c := range []struct {
		name  string
		owner string // "" for the lock's own
		setup func(*admin.LockHandle)
		held  bool
	}{
		{name: "its own, newer", held: true},
		{name: "another's", owner: "someone"},
		{name: "its own, not newer", setup: (*admin.LockHandle).SkipRev},
		{name: "the read fails", setup: (*admin.LockHandle).FailReads},
	} {
		for _, by := range []string{"refresh", "check"} {
			t.Run(c.name+"/"+by, func(t *testing.T) {
				t.Cleanup(admin.SetLockTiming(expiryTTL, longWait, fastPoll))
				t.Cleanup(admin.SetLockSafety(expirySafety))
				t.Cleanup(admin.SetLockRefresh(time.Hour)) // only when the test says so
				_, a, js := setup(t)
				name := ep(t, "alpha").Flat()
				l, err := admin.AcquireRefreshedHandle(context.Background(), a, name)
				if err != nil {
					t.Fatal(err)
				}
				ctx, end := l.Bound(context.Background())
				defer end()
				owner := c.owner
				if owner == "" {
					owner = l.Owner()
				}
				rev := putLockOf(t, js, name, owner, time.Now().Add(ttl30))
				if c.setup != nil {
					c.setup(l)
				}
				if by == "refresh" {
					l.Refresh()
					if cause := context.Cause(ctx); c.held && cause != nil || !c.held && !errors.Is(cause, admin.ErrLockLost) {
						t.Errorf("the operation's context: %v", cause)
					}
				}
				if err := l.Check(context.Background()); c.held && err != nil || !c.held && !errors.Is(err, admin.ErrLockLost) {
					t.Errorf("check: %v", err)
				}
				if c.held { // the entry's own time counts from now on, which is later than the first deadline
					if err := step(ctx, expiryTTL); err != nil {
						t.Errorf("the operation past the first deadline: %v, %v", err, context.Cause(ctx))
					}
					if err := l.Check(ctx); err != nil {
						t.Errorf("check past the first deadline: %v", err)
					}
					l.Refresh()
					if err := l.Check(ctx); err != nil {
						t.Errorf("check after the next refresh: %v", err)
					}
				}
				l.Release()
				lease, _ := js.KeyValue(context.Background(), store.LeaseBucket)
				e, err := lease.Get(context.Background(), admin.LockKey(name))
				if c.held && !errors.Is(err, jetstream.ErrKeyNotFound) || !c.held && (err != nil || e.Revision() != rev) {
					t.Errorf("the entry after the release: %v, %v", e, err)
				}
			})
		}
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
