//go:build policy

package main

import (
	"context"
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
)

// lockingRevoke is revokeUsers as far as the key directory lock goes: the real one takes it before it reads anything.
func lockingRevoke(t *testing.T, h *fleetEnv) {
	t.Helper()
	old := revokeUsers
	t.Cleanup(func() { revokeUsers = old })
	revokeUsers = func(context.Context, config.Config, func(string) string, int, []string, io.Writer, func() time.Time, func(context.Context) error) (int, error) {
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
func refusedForApply(t *testing.T, h *fleetEnv, user string, creds []byte, so, se string, code int) {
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
		if utf8.RuneCountInString(l) >= 80 {
			t.Errorf("line of %d columns: %q", utf8.RuneCountInString(l), l)
		}
	}
	if rec, ok := h.record(ad("a")); !ok || rec.User != user {
		t.Errorf("record: found %v, user changed %v", ok, rec.User != user)
	}
	if now, err := os.ReadFile(h.creds(ad("a"))); err != nil || string(now) != string(creds) {
		t.Errorf("the creds file changed: %v", err)
	}
	if left, _ := filepath.Glob(h.creds(ad("a")) + ".pending"); len(left) != 0 {
		t.Errorf("left behind: %v", left)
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
	refusedForApply(t, h, user, creds, so, se, code)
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
	refusedForApply(t, h, user, creds, so, se, code)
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
	refusedForApply(t, h, user, creds, so, se, code)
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
				for _, f := range []string{out, out + ".pending"} {
					if _, err := os.Lstat(f); err == nil {
						t.Errorf("%s was left behind", f)
					}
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
			if _, err := os.Lstat(s.creds(ad("a")) + ".pending"); err == nil {
				t.Error("the staged key was left behind")
			}
			if n := len(s.issued()); n != issued {
				t.Errorf("%d issue records, was %d", n, issued)
			}
		})
	}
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
	revokeUsers = func(ctx context.Context, cfg config.Config, env func(string) string, n int, users []string, w io.Writer, at func() time.Time, check func(context.Context) error) (int, error) {
		ran = true
		lctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
		defer cancel()
		if unlock, err := s.ledger.Lock(lctx); err == nil {
			free = true
			unlock()
		}
		return revoke(ctx, cfg, env, n, users, w, at, check)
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
	s.env[policyapply.PolicyBucketEnv] = "" // the lock cannot be taken, and fails at once
	ran := false
	revokeUsers = func(context.Context, config.Config, func(string) string, int, []string, io.Writer, func() time.Time, func(context.Context) error) (int, error) {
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
// it cannot list the deleted endpoint and restore it.
func TestApplyStartedDuringADeleteDoesNotListTheEndpoint(t *testing.T) {
	for name, c := range map[string]struct {
		inForce, pending uint64
		state            policyapply.State
	}{"none": {}, "in force": {1, 0, policyapply.StateApplied}, "pending": {1, 2, policyapply.StatePartial}} {
		t.Run(name, func(t *testing.T) {
			s := newShowEnv(t, true)
			s.seed(ad("a"))
			s.writeConfig(`{"system_creds":"/x/sys.creds"}`)
			if c.state != "" {
				s.state(c.inForce, c.pending, c.state)
			}
			lockingRevoke(t, s.fleetEnv)
			revoke := revokeUsers // lockingRevoke's cleanup restores the original
			listed := make(chan bool, 1)
			started := false
			revokeUsers = func(ctx context.Context, cfg config.Config, env func(string) string, n int, users []string, w io.Writer, at func() time.Time, check func(context.Context) error) (int, error) {
				acked, err := revoke(ctx, cfg, env, n, users, w, at, check)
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
				return acked, err
			}
			so, se, code := s.run("endpoint", "delete", "o.g.a", "--yes")
			if code != 0 || !started {
				t.Fatalf("exit %d, revoked %v, stdout %q, stderr %q", code, started, so, se)
			}
			if <-listed {
				t.Error("an apply started after the revocation listed the deleted endpoint")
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
	refusedForApply(t, h, user, creds, so, se, code)
	if n := len(h.issued()); n != issued {
		t.Errorf("%d issue records, was %d", n, issued)
	}
}
