//go:build policy

package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bogworks/mash/internal/policy/engine"
	"github.com/bogworks/mash/internal/policyapply"
)

// With the first apply pending no generation is in force, and create and reissue must still write nothing.
func TestCreateAndReissueRefusedWhileFirstApplyIsPending(t *testing.T) {
	s := newShowEnv(t, true)
	fake := useFakeCreate(t, s)
	calls := fakeRevoke(t, nil)
	out := t.TempDir()
	_, oldFile, _ := epKey(t, out, "old")
	old := ad("first")
	if _, se, code := s.run("endpoint", "create", old.String(), "--out", filepath.Join(out, "old.join"), "--public-key", oldFile); code != 0 {
		t.Fatalf("create: %q", se)
	}
	s.state(0, 1, policyapply.StatePartial)

	join := filepath.Join(out, "k.join")
	_, se, code := s.run("endpoint", "create", testenvOwnerAddr("dev", "pend"), "--out", join)
	flat := strings.Join(strings.Fields(se), " ")
	if code != 1 || !strings.Contains(flat, "generation 1 is pending, not on every server; nothing was changed") || !strings.Contains(flat, "mashctl policy apply --finish") {
		t.Errorf("create: exit %d, stderr %q", code, se)
	}
	newPub, newFile, _ := epKey(t, out, "new")
	newJoin := filepath.Join(out, "new.join")
	_, se, code = s.run("endpoint", "reissue", old.String(), "--out", newJoin, "--public-key", newFile)
	if code != 1 || !strings.Contains(strings.Join(strings.Fields(se), " "), "generation 1 is pending") {
		t.Errorf("reissue: exit %d, stderr %q", code, se)
	}
	for _, f := range []string{join, join + ".pending", newJoin, newJoin + ".pending"} {
		if _, err := os.Lstat(f); err == nil {
			t.Errorf("%s was written", f)
		}
	}
	if len(fake.calls) != 0 || len(*calls) != 0 {
		t.Errorf("engine %v, revocations %v", fake.calls, *calls)
	}
	if _, found, _ := s.adminOf().IssuedByKey(context.Background(), newPub); found {
		t.Error("an issue record of the new key")
	}
}

func TestCreateUnderPolicyKeepsStagedKeyWhenTheWriteMayHaveReachedAServer(t *testing.T) {
	s := newShowEnv(t, true)
	s.state(3, 0, policyapply.StateApplied)
	fake := useFakeCreate(t, s)
	fake.err = &engine.CreateMayBeWrittenError{Err: errors.New("push: timed out")}
	join := filepath.Join(t.TempDir(), "k.join")
	if _, se, code := s.run("endpoint", "create", testenvOwnerAddr("dev", "maybe"), "--out", join); code != 1 || !strings.Contains(se, "push: timed out") {
		t.Fatalf("exit %d, stderr %q", code, se)
	}
	if _, err := os.Lstat(join + ".pending"); err != nil {
		t.Errorf("the staged key was removed: %v", err)
	}
}
