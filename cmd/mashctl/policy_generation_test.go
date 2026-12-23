//go:build policy

package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/bogworks/mash/internal/policyapply"
	"github.com/bogworks/mash/internal/testenv"
)

// issuedGen is the generation on the issue record of pub.
func issuedGen(t *testing.T, s *showEnv, pub string) int {
	t.Helper()
	rec, found, err := s.adminOf().IssuedByKey(context.Background(), pub)
	if err != nil || !found {
		t.Fatalf("issue record of %.8s: found %v, err %v", pub, found, err)
	}
	return rec.Generation
}

// createThenReissue makes endpoint name and reissues it, and returns the generation on each issue record.
func createThenReissue(t *testing.T, s *showEnv, name string) (created, reissued int) {
	t.Helper()
	fakeRevoke(t, nil)
	setFakeAcked(t, 3)
	out := t.TempDir()
	oldPub, oldFile, _ := epKey(t, out, "old")
	a := ad(name)
	if _, se, code := s.run("endpoint", "create", a.String(), "--out", filepath.Join(out, "old.join"), "--public-key", oldFile); code != 0 {
		t.Fatalf("create: %q", se)
	}
	newPub, newFile, _ := epKey(t, out, "new")
	if _, se, code := s.run("endpoint", "reissue", a.String(), "--out", filepath.Join(out, "new.join"), "--public-key", newFile); code != 0 {
		t.Fatalf("reissue: %q", se)
	}
	return issuedGen(t, s, oldPub), issuedGen(t, s, newPub)
}

func TestIssueRecordCarriesGenerationInForce(t *testing.T) {
	s := newShowEnv(t, true)
	s.state(3, 0, policyapply.StateApplied)
	useFakeCreate(t, s)
	c, se := createThenRefusedReissue(t, s, "gen")
	if c != 3 {
		t.Errorf("generation on the create record = %d; want 3 (signed with the scoped key)", c)
	}
	if se != "error: reissue under a policy is not built yet\n" {
		t.Errorf("reissue stderr %q", se)
	}
}

// createThenRefusedReissue creates name under a policy (the account write is a fake), tries to reissue it, which is
// refused, and returns the generation on the create record and the stderr of the reissue.
func createThenRefusedReissue(t *testing.T, s *showEnv, name string) (created int, reissueStderr string) {
	t.Helper()
	fakeRevoke(t, nil)
	setFakeAcked(t, 3)
	out := t.TempDir()
	oldPub, oldFile, _ := epKey(t, out, "old")
	a := ad(name)
	if _, se, code := s.run("endpoint", "create", a.String(), "--out", filepath.Join(out, "old.join"), "--public-key", oldFile); code != 0 {
		t.Fatalf("create: %q", se)
	}
	_, newFile, _ := epKey(t, out, "new")
	_, se, code := s.run("endpoint", "reissue", a.String(), "--out", filepath.Join(out, "new.join"), "--public-key", newFile)
	if code != 1 {
		t.Fatalf("reissue exit %d, stderr %q", code, se)
	}
	return issuedGen(t, s, oldPub), se
}

func TestIssueRecordGenerationZeroWithoutPolicy(t *testing.T) {
	t.Run("bucket exists, nothing committed", func(t *testing.T) {
		s := newShowEnv(t, true)
		if c, r := createThenReissue(t, s, "none"); c != 0 || r != 0 {
			t.Errorf("generation = %d, %d; want 0, 0", c, r)
		}
	})
	t.Run("no bucket", func(t *testing.T) {
		s := newShowEnv(t, false)
		if c, r := createThenReissue(t, s, "nobucket"); c != 0 || r != 0 {
			t.Errorf("generation = %d, %d; want 0, 0", c, r)
		}
	})
	// With the switch on and the bucket setting unset, an issue is refused (TestCreateWithPolicySwitchOnAndBucketUnsetIsRefused).
}

func TestIssueRecordCarriesCommittedNotPendingGeneration(t *testing.T) {
	s := newShowEnv(t, true)
	s.state(3, 4, policyapply.StatePartial)
	fake := useFakeCreate(t, s)
	if c, _ := createThenRefusedReissue(t, s, "pend"); c != 3 {
		t.Errorf("generation = %d; want 3 (the pending 4 is not in force)", c)
	}
	if len(fake.gens) != 1 || fake.gens[0] != 3 {
		t.Errorf("the engine was asked under %v", fake.gens)
	}
}

func TestIssueRecordGenerationZeroWithSwitchOff(t *testing.T) {
	s := newShowEnv(t, true)
	s.state(3, 0, policyapply.StateApplied)
	delete(s.env, "MASH_FEATURES")
	if c, r := createThenReissue(t, s, "off"); c != 0 || r != 0 {
		t.Errorf("generation = %d, %d; want 0, 0 with the switch off", c, r)
	}
}

// corruptLedger makes the status value of the account unreadable, so the ledger read fails.
func corruptLedger(t *testing.T, s *showEnv) {
	t.Helper()
	js, err := jetstream.New(s.e.Conn(t, s.e.AdminCreds))
	if err != nil {
		t.Fatal(err)
	}
	name, err := policyapply.PolicyBucket(showBucketPattern, testenv.Owner)
	if err != nil {
		t.Fatal(err)
	}
	kv, err := js.KeyValue(context.Background(), name)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := kv.Put(context.Background(), policyapply.StatusKey(s.e.Account), []byte("{not json")); err != nil {
		t.Fatal(err)
	}
}

func TestEndpointCreateRefusedWhenPolicyUnreadable(t *testing.T) {
	s := newShowEnv(t, true)
	s.state(3, 0, policyapply.StateApplied)
	corruptLedger(t, s)
	fakeRevoke(t, nil)
	setFakeAcked(t, 3)
	out := t.TempDir()
	pub, file, _ := epKey(t, out, "k")
	_, se, code := s.run("endpoint", "create", ad("unread").String(), "--out", filepath.Join(out, "k.join"), "--public-key", file)
	if code == 0 || !strings.Contains(se, "cannot read the policy in force") || !strings.Contains(se, "nothing was changed") {
		t.Fatalf("exit %d, stderr %q", code, se)
	}
	if _, found, err := s.adminOf().IssuedByKey(context.Background(), pub); err != nil || found {
		t.Errorf("issue record written: found %v, err %v", found, err)
	}
}

func TestEndpointReissueRefusedWhenPolicyUnreadable(t *testing.T) {
	s := newShowEnv(t, true)
	s.state(3, 0, policyapply.StateApplied)
	useFakeCreate(t, s)
	calls := fakeRevoke(t, nil)
	setFakeAcked(t, 3)
	out := t.TempDir()
	oldPub, oldFile, _ := epKey(t, out, "old")
	a := ad("unreadre")
	if _, se, code := s.run("endpoint", "create", a.String(), "--out", filepath.Join(out, "old.join"), "--public-key", oldFile); code != 0 {
		t.Fatalf("create: %q", se)
	}
	corruptLedger(t, s)
	newPub, newFile, _ := epKey(t, out, "new")
	newJoin := filepath.Join(out, "new.join")
	_, se, code := s.run("endpoint", "reissue", a.String(), "--out", newJoin, "--public-key", newFile)
	if code == 0 || !strings.Contains(se, "cannot read the policy in force") || !strings.Contains(se, "nothing was changed") {
		t.Fatalf("exit %d, stderr %q", code, se)
	}
	if len(*calls) != 0 {
		t.Errorf("the old key was revoked: %v", *calls)
	}
	if _, found, err := s.adminOf().IssuedByKey(context.Background(), newPub); err != nil || found {
		t.Errorf("issue record of the new key: found %v, err %v", found, err)
	}
	if rec, found, err := s.adminOf().IssuedByKey(context.Background(), oldPub); err != nil || !found || rec.Generation != 3 {
		t.Errorf("old record: found %v, err %v", found, err)
	}
	for _, f := range []string{newJoin, newJoin + ".pending"} {
		if _, err := os.Lstat(f); err == nil {
			t.Errorf("%s was left behind", f)
		}
	}
}

func TestIssueRefusedWhenBucketSettingMalformed(t *testing.T) {
	s := newShowEnv(t, true)
	s.env[policyapply.PolicyBucketEnv] = "not a bucket!"
	fakeRevoke(t, nil)
	setFakeAcked(t, 3)
	out := t.TempDir()
	pub, file, _ := epKey(t, out, "k")
	_, se, code := s.run("endpoint", "create", ad("badset").String(), "--out", filepath.Join(out, "k.join"), "--public-key", file)
	if code == 0 || !strings.Contains(se, "cannot read the policy in force") || !strings.Contains(se, "cannot read the policy state") {
		t.Fatalf("exit %d, stderr %q", code, se)
	}
	if _, found, _ := s.adminOf().IssuedByKey(context.Background(), pub); found {
		t.Error("an issue record was written")
	}
}
