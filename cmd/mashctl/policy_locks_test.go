//go:build policy

package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/bogworks/mash/internal/config"
	"github.com/bogworks/mash/internal/ctlkeys"
	"github.com/bogworks/mash/internal/policyapply"
	"github.com/bogworks/mash/internal/sap"
	"github.com/bogworks/mash/internal/store"
)

// lockingRevoke is revokeUsers as far as the key directory lock goes: the real one takes it before it reads anything.
func lockingRevoke(t *testing.T, h *fleetEnv) {
	t.Helper()
	old := revokeUsers
	t.Cleanup(func() { revokeUsers = old })
	revokeUsers = func(context.Context, config.Config, func(string) string, int, []string, io.Writer, func() time.Time) (int, error) {
		unlock, err := h.keys().Lock(100 * time.Millisecond)
		if err != nil {
			return 0, err
		}
		unlock()
		return fakeAcked, nil
	}
}

// refusedForApply checks the answer of a command refused because a policy apply holds the key directory lock, and that
// the endpoint and its files are as they were.
// refusedForApply checks the refusal of a reissue for a running apply; staged says that the run had staged its key, which
// is then kept.
func refusedForApply(t *testing.T, h *fleetEnv, user string, creds []byte, so, se string, code int, staged bool) {
	t.Helper()
	if code != 1 {
		t.Errorf("exit %d, stdout %q, stderr %q", code, so, se)
	}
	flat := strings.Join(strings.Fields(se), " ")
	for _, want := range []string{"a policy apply is running", "nothing was changed", "hint: mashctl endpoint"} {
		if !strings.Contains(flat, want) {
			t.Errorf("stderr %q lacks %q", se, want)
		}
	}
	for _, l := range strings.Split(se, "\n") {
		if utf8.RuneCountInString(l) >= 80 && !strings.Contains(l, h.creds(ad("a"))) {
			t.Errorf("line of %d columns: %q", utf8.RuneCountInString(l), l)
		}
	}
	if rec, ok := h.record(ad("a")); !ok || rec.User != user {
		t.Errorf("record: found %v, user changed %v", ok, rec.User != user)
	}
	if now, err := os.ReadFile(h.creds(ad("a"))); err != nil || string(now) != string(creds) {
		t.Errorf("the creds file changed: %v", err)
	}
	if _, err := os.Lstat(h.creds(ad("a")) + ".pending"); (err == nil) != staged {
		t.Errorf("staged key present = %v, want %v", err == nil, staged)
	}
}

func seededWithCreds(t *testing.T) (h *fleetEnv, user string, creds []byte) {
	t.Helper()
	h = newFleetEnv(t)
	h.seed(ad("a"))
	h.writeConfig(`{"system_creds":"/x/sys.creds"}`)
	rec, ok := h.record(ad("a"))
	creds, err := os.ReadFile(h.creds(ad("a")))
	if !ok || err != nil {
		t.Fatalf("seed: found %v, %v", ok, err)
	}
	return h, rec.User, creds
}

func TestDeleteWhileAPolicyApplyRuns(t *testing.T) {
	h, user, creds := seededWithCreds(t)
	lockingRevoke(t, h)
	unlock, err := h.keys().LockApply(time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	so, se, code := h.run("endpoint", "delete", "o.g.a", "--yes")
	refusedForApply(t, h, user, creds, so, se, code, false)
}

// An apply that already holds the lock stops a reissue before anything is written, the issue record included.
func TestReissueWhileAPolicyApplyRuns(t *testing.T) {
	h, user, creds := seededWithCreds(t)
	lockingRevoke(t, h)
	issued := len(h.issued())
	unlock, err := h.keys().LockApply(time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	so, se, code := h.run("endpoint", "reissue", "o.g.a")
	refusedForApply(t, h, user, creds, so, se, code, false)
	if n := len(h.issued()); n != issued {
		t.Errorf("%d issue records, was %d", n, issued)
	}
}

// An apply that takes the lock after the reissue has started still leaves no staged key and the old key in place.
func TestReissueWhenAPolicyApplyStartsMidway(t *testing.T) {
	h, user, creds := seededWithCreds(t)
	lockingRevoke(t, h)
	var unlock func()
	epBeforeRevokeCheck = func() {
		var err error
		if unlock, err = h.keys().LockApply(time.Second); err != nil {
			t.Error(err)
		}
	}
	t.Cleanup(func() {
		epBeforeRevokeCheck = nil
		if unlock != nil {
			unlock()
		}
	})
	so, se, code := h.run("endpoint", "reissue", "o.g.a")
	refusedForApply(t, h, user, creds, so, se, code, true)
}

// A create that read "no policy" does not issue a credential once the first apply is in force or pending (#2530).
func TestCreateWhenTheFirstApplyCommitsMidway(t *testing.T) {
	for name, c := range map[string]struct {
		inForce, pending uint64
		state            policyapply.State
	}{"in force": {1, 0, policyapply.StateApplied}, "pending": {0, 1, policyapply.StatePartial}} {
		for _, address := range []string{"o.g.new", longAddress} {
			t.Run(name+" "+address, func(t *testing.T) {
				s := newShowEnv(t, true)
				epAfterStage = func() { s.state(c.inForce, c.pending, c.state) }
				t.Cleanup(func() { epAfterStage = nil })
				out := filepath.Join(t.TempDir(), "new.join")
				so, se, code := s.run("endpoint", "create", address, "--out", out)
				flat := strings.Join(strings.Fields(se), " ")
				if code != 1 || !strings.Contains(flat, "nothing was changed") || !strings.Contains(flat, "policy") {
					t.Errorf("exit %d, stdout %q, stderr %q", code, so, se)
				}
				for _, l := range strings.Split(se, "\n") {
					if utf8.RuneCountInString(l) >= 80 && !strings.Contains(l, out) {
						t.Errorf("line of %d columns: %q", utf8.RuneCountInString(l), l)
					}
				}
				a, err := sap.ParseAddress(address)
				if err != nil {
					t.Fatal(err)
				}
				if _, ok := s.record(a); ok {
					t.Error("the endpoint was recorded")
				}
				if _, err := os.Lstat(out); err == nil {
					t.Errorf("%s was left behind", out)
				}
				if _, err := os.Lstat(out + ".pending"); err != nil {
					t.Errorf("the staged key was not kept: %v", err)
				}
			})
		}
	}
}

const longAddress = "o.research-and-development.nightly-build-agent-number-one"

// A reissue that read "no policy" does not sign a credential once the first apply is in force or pending (#2530).
func TestReissueWhenTheFirstApplyCommitsMidway(t *testing.T) {
	for name, c := range map[string]struct {
		inForce, pending uint64
		state            policyapply.State
	}{"in force": {1, 0, policyapply.StateApplied}, "pending": {0, 1, policyapply.StatePartial}} {
		t.Run(name, func(t *testing.T) {
			s := newShowEnv(t, true)
			s.seed(ad("a"))
			s.writeConfig(`{"system_creds":"/x/sys.creds"}`)
			lockingRevoke(t, s.fleetEnv)
			rec, ok := s.record(ad("a"))
			creds, err := os.ReadFile(s.creds(ad("a")))
			if !ok || err != nil {
				t.Fatalf("seed: found %v, %v", ok, err)
			}
			issued := len(s.issued())
			epAfterStage = func() { s.state(c.inForce, c.pending, c.state) }
			t.Cleanup(func() { epAfterStage = nil })
			so, se, code := s.run("endpoint", "reissue", "o.g.a")
			flat := strings.Join(strings.Fields(se), " ")
			if code != 1 || !strings.Contains(flat, "nothing was changed") || !strings.Contains(flat, "policy") ||
				!strings.Contains(flat, "hint: mashctl ") {
				t.Errorf("exit %d, stdout %q, stderr %q", code, so, se)
			}
			for _, l := range strings.Split(se, "\n") {
				if utf8.RuneCountInString(l) >= 80 && !strings.Contains(l, s.creds(ad("a"))) {
					t.Errorf("line of %d columns: %q", utf8.RuneCountInString(l), l)
				}
			}
			if now, ok := s.record(ad("a")); !ok || now.User != rec.User {
				t.Errorf("record: found %v, user changed %v", ok, now.User != rec.User)
			}
			if now, err := os.ReadFile(s.creds(ad("a"))); err != nil || string(now) != string(creds) {
				t.Errorf("the creds file changed: %v", err)
			}
			if _, err := os.Lstat(s.creds(ad("a")) + ".pending"); err != nil {
				t.Errorf("the staged key was not kept: %v", err)
			}
			if n := len(s.issued()); n != issued {
				t.Errorf("%d issue records, was %d", n, issued)
			}
		})
	}
}

// A delete that read "no policy" does not revoke and remove once the first apply is in force or pending: the plain
// revoke would leave the endpoint's key in the policy (#2530). The apply lands while delete asks for the address,
// after the read and before the hold.
func TestDeleteWhenTheFirstApplyCommitsMidway(t *testing.T) {
	for name, c := range map[string]struct {
		inForce, pending uint64
		state            policyapply.State
		want, hint       string
	}{
		"in force": {1, 0, policyapply.StateApplied, "a policy was applied meanwhile", "hint: mashctl endpoint delete "},
		"pending":  {0, 1, policyapply.StatePartial, "generation 1 is pending", "hint: mashctl policy apply --finish"},
	} {
		for _, address := range []string{"o.g.a", longAddress} {
			t.Run(name+" "+address, func(t *testing.T) {
				s := newShowEnv(t, true)
				a, err := sap.ParseAddress(address)
				if err != nil {
					t.Fatal(err)
				}
				s.seed(a)
				s.writeConfig(`{"system_creds":"/x/sys.creds"}`)
				fake, calls := fakeDelete(t, s, true)
				rec, ok := s.record(a)
				creds, err := os.ReadFile(s.creds(a))
				if !ok || err != nil {
					t.Fatalf("seed: found %v, %v", ok, err)
				}
				applied := false
				oldTerm, oldStdin := stdinIsTerminal, confirmStdin
				t.Cleanup(func() { stdinIsTerminal, confirmStdin = oldTerm, oldStdin })
				stdinIsTerminal = func() bool { return true }
				confirmStdin = func() io.Reader {
					applied = true
					s.state(c.inForce, c.pending, c.state)
					return strings.NewReader(address + "\n")
				}
				so, se, code := s.run("endpoint", "delete", address)
				flat := strings.Join(strings.Fields(se), " ")
				if code != 1 || !applied || !strings.Contains(flat, c.want) || !strings.Contains(flat, "nothing was changed") ||
					!strings.Contains(flat, c.hint) {
					t.Errorf("exit %d, applied %v, stdout %q, stderr %q", code, applied, so, se)
				}
				for _, l := range strings.Split(se, "\n") {
					if utf8.RuneCountInString(l) >= 80 && !strings.HasPrefix(l, "hint: ") {
						t.Errorf("line of %d columns: %q", utf8.RuneCountInString(l), l)
					}
				}
				if len(*calls) != 0 || len(fake.calls) != 0 {
					t.Errorf("something was written: revoke %v, engine %v", *calls, fake.calls)
				}
				if now, ok := s.record(a); !ok || now.User != rec.User {
					t.Errorf("record: found %v, user changed %v", ok, now.User != rec.User)
				}
				if now, err := os.ReadFile(s.creds(a)); err != nil || string(now) != string(creds) {
					t.Errorf("the creds file changed: %v", err)
				}
			})
		}
	}
}

// A delete that finishes a killed one has no record and so read no policy: a policy in force does not refuse it.
func TestDeleteCleanupUnderAPolicyIsNotRefused(t *testing.T) {
	s := newShowEnv(t, true)
	s.state(1, 0, policyapply.StateApplied)
	s.seed(ad("a"))
	s.writeConfig(`{"system_creds":"/x/sys.creds"}`)
	fakeDelete(t, s, true)
	s.killedDelete(ad("a"), store.RetiredPending)
	so, se, code := s.run("endpoint", "delete", "o.g.a", "--yes")
	if code != 0 {
		t.Fatalf("exit %d, stdout %q, stderr %q", code, so, se)
	}
	s.assertCleaned(ad("a"))
}

// With no policy in force a reissue signs and records under the policy lock, so no first apply pushes in between.
func TestReissueWithNoPolicyHoldsThePolicyLock(t *testing.T) {
	s := newShowEnv(t, true)
	s.seed(ad("a"))
	s.writeConfig(`{"system_creds":"/x/sys.creds"}`)
	lockingRevoke(t, s.fleetEnv)
	ran, free := false, false
	epBeforeRevokeCheck = func() {
		ran = true
		ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
		defer cancel()
		if unlock, err := s.ledger.Lock(ctx); err == nil {
			free = true
			unlock()
		}
	}
	t.Cleanup(func() { epBeforeRevokeCheck = nil })
	so, se, code := s.run("endpoint", "reissue", "o.g.a")
	if code != 0 || !ran {
		t.Fatalf("exit %d, ran %v, stdout %q, stderr %q", code, ran, so, se)
	}
	if free {
		t.Error("the policy lock was free while the credential was issued")
	}
}

// With no policy in force a create signs and records under the policy lock, so no first apply pushes in between.
func TestCreateWithNoPolicyHoldsThePolicyLock(t *testing.T) {
	s := newShowEnv(t, true)
	free := false
	epAfterEnroll = func() {
		ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
		defer cancel()
		if unlock, err := s.ledger.Lock(ctx); err == nil {
			free = true
			unlock()
		}
	}
	t.Cleanup(func() { epAfterEnroll = nil })
	so, se, code := s.run("endpoint", "create", "o.g.new", "--out", filepath.Join(t.TempDir(), "new.join"))
	if code != 0 {
		t.Fatalf("exit %d, stdout %q, stderr %q", code, so, se)
	}
	if free {
		t.Error("the policy lock was free while the credential was issued")
	}
}

// deletedWithALostKey is a deleted endpoint o.g.a whose key a server accepts again.
func deletedWithALostKey(t *testing.T) *showEnv {
	t.Helper()
	s := newShowEnv(t, true)
	s.seed(ad("a"))
	s.writeConfig(`{"system_creds":"/x/sys.creds"}`)
	lockingRevoke(t, s.fleetEnv)
	if so, se, code := s.run("endpoint", "delete", "o.g.a", "--yes"); code != 0 {
		t.Fatalf("exit %d, stdout %q, stderr %q", code, so, se)
	}
	fakeRevocations(t, onOneServerOnly)
	return s
}

// A delete run again cancels a lost key under the policy lock.
func TestEndpointDeleteAgainHoldsThePolicyLock(t *testing.T) {
	s := deletedWithALostKey(t)
	revoke := revokeUsers // lockingRevoke's cleanup restores the original
	ran, free := false, false
	revokeUsers = func(ctx context.Context, cfg config.Config, env func(string) string, n int, users []string, w io.Writer, at func() time.Time) (int, error) {
		ran = true
		lctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
		defer cancel()
		if unlock, err := s.ledger.Lock(lctx); err == nil {
			free = true
			unlock()
		}
		return revoke(ctx, cfg, env, n, users, w, at)
	}
	so, se, code := s.run("endpoint", "delete", "o.g.a")
	if code != 0 || !ran || !strings.HasPrefix(so, "Cancelled the key of o.g.a again") {
		t.Fatalf("exit %d, ran %v, stdout %q, stderr %q", code, ran, so, se)
	}
	if free {
		t.Error("the policy lock was free while the key was cancelled")
	}
}

// A delete run again that cannot take the policy lock does not say the endpoint was not deleted.
func TestEndpointDeleteAgainWithNoPolicyLock(t *testing.T) {
	s := deletedWithALostKey(t)
	s.state(1, 0, policyapply.StateApplied)
	fake, _ := fakeDelete(t, s, true)
	fake.lockErr = errors.New("no answer")
	fakeRevocations(t, onOneServerOnly)
	ran := false
	revokeUsers = func(context.Context, config.Config, func(string) string, int, []string, io.Writer, func() time.Time) (int, error) {
		ran = true
		return fakeAcked, nil
	}
	so, se, code := s.run("endpoint", "delete", "o.g.a")
	flat := strings.Join(strings.Fields(se), " ")
	if code != 1 || ran || !strings.Contains(flat, "nothing was changed for o.g.a: ") || strings.Contains(flat, "not deleted") ||
		!strings.Contains(flat, "hint: mashctl endpoint delete o.g.a") {
		t.Fatalf("exit %d, ran %v, stdout %q, stderr %q", code, ran, so, se)
	}
}

// An apply that cannot take the key directory lock says that nothing was changed and how to run it again.
func TestApplyWhileTheKeyLockIsHeld(t *testing.T) {
	p := applyFixture(t)
	useEngine(t, &fakeEngine{err: fmt.Errorf("%w (/a/long/key/directory/apply.lock): wait for it to finish", ctlkeys.ErrLocked)})
	_, se, code := p.run("policy", "apply", "policy.json")
	want := "not applied: another command is writing the account; nothing was changed\n" +
		"hint: mashctl policy apply policy.json\n"
	if code != 1 || !strings.HasSuffix(se, want) {
		t.Errorf("exit %d, stderr %q", code, se)
	}
}

// An apply that starts after a delete revoked the key, and before the directory record is gone, waits for the delete:
// it cannot list the deleted endpoint and restore it. With a policy in force the engine that writes the account holds
// the lock, and it is taken once.
func TestApplyStartedDuringADeleteDoesNotListTheEndpoint(t *testing.T) {
	for name, inForce := range map[string]uint64{"none": 0, "in force": 1} {
		t.Run(name, func(t *testing.T) {
			s := newShowEnv(t, true)
			s.seed(ad("a"))
			s.writeConfig(`{"system_creds":"/x/sys.creds"}`)
			if inForce > 0 {
				s.state(inForce, 0, policyapply.StateApplied)
			}
			listed := make(chan bool, 1)
			started := false
			apply := func() {
				started = true
				done := make(chan struct{})
				go func() { // what an apply does: the policy lock, then the directory
					defer close(done)
					lctx, cancel := context.WithTimeout(context.Background(), time.Minute)
					defer cancel()
					unlock, lerr := s.ledger.Lock(lctx)
					if lerr != nil {
						t.Error(lerr)
						listed <- true
						return
					}
					defer unlock()
					_, ok := s.record(ad("a"))
					listed <- ok
				}()
				select { // an unlocked delete lets the apply list before the record goes
				case <-done:
				case <-time.After(time.Second):
				}
			}
			var fake *fakeDeleteEngine
			if inForce > 0 {
				fake, _ = fakeDelete(t, s, true)
				fake.lock, fake.onWrite = s.ledger.Lock, apply
			} else {
				lockingRevoke(t, s.fleetEnv)
				revoke := revokeUsers // lockingRevoke's cleanup restores the original
				revokeUsers = func(ctx context.Context, cfg config.Config, env func(string) string, n int, users []string, w io.Writer, at func() time.Time) (int, error) {
					acked, err := revoke(ctx, cfg, env, n, users, w, at)
					apply()
					return acked, err
				}
			}
			so, se, code := s.run("endpoint", "delete", "o.g.a", "--yes")
			if code != 0 || !started {
				t.Fatalf("exit %d, revoked %v, stdout %q, stderr %q", code, started, so, se)
			}
			if <-listed {
				t.Error("an apply started after the revocation listed the deleted endpoint")
			}
			if fake != nil && fake.holds != 1 {
				t.Errorf("the engine's policy lock was taken %d times", fake.holds)
			}
		})
	}
}

// A delete under a policy whose lock is not free, or whose write finds an apply holding the key directory lock, says
// what a delete without one says, and removes nothing.
func TestDeleteUnderPolicyRefusedByALock(t *testing.T) {
	for name, c := range map[string]struct {
		lockErr, writeErr error
		want              string
	}{
		"policy lock": {lockErr: context.DeadlineExceeded, want: "o.g.a was not deleted: the policy lock was not free in time; nothing was changed"},
		"apply":       {writeErr: ctlkeys.ErrApplyRunning, want: "o.g.a was not deleted: a policy apply is running; nothing was changed"},
	} {
		t.Run(name, func(t *testing.T) {
			s := newShowEnv(t, true)
			s.state(3, 0, policyapply.StateApplied)
			s.seed(ad("a"))
			fake, _ := fakeDelete(t, s, true)
			fake.lockErr, fake.writeErr = c.lockErr, c.writeErr
			so, se, code := s.run("endpoint", "delete", "o.g.a", "--yes")
			flat := strings.Join(strings.Fields(se), " ")
			if code != 1 || so != "" || !strings.Contains(flat, c.want) || !strings.Contains(flat, "hint: mashctl endpoint delete o.g.a") {
				t.Errorf("exit %d, stdout %q, stderr %q", code, so, se)
			}
			if _, ok := s.record(ad("a")); !ok {
				t.Error("the record was removed")
			}
			if fake.closed != 1 {
				t.Errorf("the engine was closed %d times", fake.closed)
			}
		})
	}
}

// An apply that took the key directory lock before the reissue took the policy lock refuses the reissue before the
// issue record is written.
func TestReissueWhenAPolicyApplyTakesTheKeyLockBeforeTheIssue(t *testing.T) {
	h, user, creds := seededWithCreds(t)
	lockingRevoke(t, h)
	issued := len(h.issued())
	var unlock func()
	epAfterStage = func() {
		var err error
		if unlock, err = h.keys().LockApply(time.Second); err != nil {
			t.Error(err)
		}
	}
	t.Cleanup(func() {
		epAfterStage = nil
		if unlock != nil {
			unlock()
		}
	})
	so, se, code := h.run("endpoint", "reissue", "o.g.a")
	if unlock == nil {
		t.Fatal("the apply never started")
	}
	refusedForApply(t, h, user, creds, so, se, code, true)
	if n := len(h.issued()); n != issued {
		t.Errorf("%d issue records, was %d", n, issued)
	}
}
