//go:build policy

package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/bogworks/mash/internal/apply"
	"github.com/bogworks/mash/internal/policyapply"
	"github.com/bogworks/mash/internal/sap"
	"github.com/bogworks/mash/internal/store"
)

// takeName returns a function that lets another admin take the name of a, once.
func takeName(t *testing.T, s *showEnv, a sap.Address) func() {
	t.Helper()
	js, err := jetstream.New(s.e.Conn(t, s.e.AdminCreds))
	if err != nil {
		t.Fatal(err)
	}
	kv, err := js.KeyValue(context.Background(), store.LeaseBucket)
	if err != nil {
		t.Fatal(err)
	}
	taken := false
	return func() {
		if taken {
			return
		}
		taken = true
		if _, err := kv.Put(context.Background(), "limits-lock."+a.Flat(), []byte(`{"owner":"other","until":"2000-01-01T00:00:00Z"}`)); err != nil {
			t.Error(err)
		}
	}
}

// lostRun runs args, which must stop on the lost lock with exit 1 and want in its text.
func lostRun(t *testing.T, s *showEnv, args []string, want ...string) {
	t.Helper()
	out, se, code := s.run(args...)
	t.Logf("stderr:\n%s", se)
	flat := strings.Join(strings.Fields(se), " ")
	if code != 1 || out != "" {
		t.Fatalf("exit %d, stdout %q, stderr %q", code, out, se)
	}
	for _, w := range want {
		if !strings.Contains(flat, w) {
			t.Errorf("stderr %q lacks %q", se, w)
		}
	}
}

func again(t *testing.T, s *showEnv, args []string) {
	t.Helper()
	if out, se, code := s.run(args...); code != 0 {
		t.Fatalf("run again: exit %d, stdout %q, stderr %q", code, out, se)
	}
}

const lostText = "the lock was lost or is about to expire (nothing was pushed)"

func TestDeleteUnderPolicyLockLostBeforeThePush(t *testing.T) {
	s := newShowEnv(t, true)
	s.state(3, 0, policyapply.StateApplied)
	createUnderPolicy(t, s, "gone")
	fake, _ := fakeDelete(t, s, true)
	a := ad("gone")
	fake.reading = takeName(t, s, a)
	args := []string{"endpoint", "delete", a.String(), "--yes"}
	lostRun(t, s, args, lostText+"; this run did not cancel the current key", "hint: mashctl endpoint delete "+a.String())
	if _, ok := s.record(a); !ok || len(fake.writes) != 0 {
		t.Errorf("record kept %v, writes %v", ok, fake.writes)
	}
	again(t, s, args)
	if _, ok := s.record(a); ok || len(fake.writes) != 1 {
		t.Errorf("after the rerun: record %v, writes %v", ok, fake.writes)
	}
}

func TestDeleteAgainUnderPolicyLockLostBeforeThePush(t *testing.T) {
	s := deletedWithALostKey(t)
	s.state(1, 0, policyapply.StateApplied)
	fake, _ := fakeDelete(t, s, true)
	fakeRevocations(t, onOneServerOnly)
	fake.reading = takeName(t, s, ad("a"))
	args := []string{"endpoint", "delete", "o.g.a"}
	lostRun(t, s, args, lostText+"; nothing was revoked", "hint: mashctl endpoint delete o.g.a")
	if len(fake.cancels) != 0 {
		t.Errorf("cancels %v", fake.cancels)
	}
	again(t, s, args)
	if len(fake.cancels) != 1 {
		t.Errorf("after the rerun: cancels %v", fake.cancels)
	}
}

// The second case loses the lock after the issue record of the new key is written.
func TestReissueUnderPolicyLockLostBeforeThePush(t *testing.T) {
	for _, when := range []string{"before the record", "after the record"} {
		t.Run(when, func(t *testing.T) {
			s := newShowEnv(t, true)
			s.state(3, 0, policyapply.StateApplied)
			dir, oldPub := createUnderPolicy(t, s, "rl")
			fake, _ := fakeReissue(t, s, true)
			a := ad("rl")
			newPub, newFile, _ := epKey(t, dir, "new")
			join := filepath.Join(dir, "new.join")
			if when == "before the record" {
				fake.reading = takeName(t, s, a)
			} else {
				epAfterRecord = takeName(t, s, a)
				t.Cleanup(func() { epAfterRecord = nil })
			}
			args := []string{"endpoint", "reissue", a.String(), "--out", join, "--public-key", newFile}
			lostRun(t, s, args, "enroll: this run did not cancel the old key", lostText, "the endpoint may be partly reissued")
			if rec, _ := s.record(a); rec.User != oldPub {
				t.Errorf("the directory moved to %s", rec.User)
			}
			_, found, err := s.adminOf().IssuedByKey(context.Background(), newPub)
			if err != nil || found != (when == "after the record") {
				t.Errorf("record of the new key: found %v, %v", found, err)
			}
			if _, err := os.Lstat(join + ".pending"); err != nil {
				t.Errorf("the marker is gone: %v", err)
			}
			again(t, s, args)
			if rec, _ := s.record(a); rec.User != newPub {
				t.Errorf("the directory has %s, not %s", rec.User, newPub)
			}
		})
	}
}

func TestReissueUnderPolicyLockLostBeforeTheEarlierKeysPush(t *testing.T) {
	s := newShowEnv(t, true)
	s.state(3, 0, policyapply.StateApplied)
	dir, firstPub := createUnderPolicy(t, s, "lost")
	fake, _ := fakeReissue(t, s, true)
	a := ad("lost")
	secondPub, secondFile, _ := epKey(t, dir, "second")
	join := filepath.Join(dir, "second.join")
	args := []string{"endpoint", "reissue", a.String(), "--out", join, "--public-key", secondFile}
	again(t, s, args)
	// The run was stopped after the directory moved to the new key and before the join file was written.
	if err := os.Rename(join, join+".done"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(join+".pending", epMarker(secondPub, a, false), 0o600); err != nil {
		t.Fatal(err)
	}
	fake.writes = nil
	lost := lostOnly(firstPub)
	fakeRevocations(t, func(p string) (apply.KeyRevocationTimes, error) {
		if p == secondPub {
			return apply.KeyRevocationTimes{}, nil
		}
		return lost(p)
	})
	fake.reading = takeName(t, s, a)
	lostRun(t, s, args, "an earlier key of "+a.String()+" may not be cancelled: ", lostText)
	if _, err := os.Lstat(join + ".pending"); err != nil {
		t.Errorf("the marker is gone: %v", err)
	}
	fake.writes = nil
	again(t, s, args)
	if len(fake.writes) != 1 {
		t.Errorf("after the rerun: writes %v", fake.writes)
	}
}
