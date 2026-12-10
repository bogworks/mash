//go:build policy

package main

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/bogworks/mash/internal/policyapply"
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
	if c, r := createThenReissue(t, s, "gen"); c != 3 || r != 3 {
		t.Errorf("generation on the create and reissue records = %d, %d; want 3, 3", c, r)
	}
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
	t.Run("bucket setting unset", func(t *testing.T) {
		s := newShowEnv(t, true)
		delete(s.env, policyapply.PolicyBucketEnv)
		if c, r := createThenReissue(t, s, "noenv"); c != 0 || r != 0 {
			t.Errorf("generation = %d, %d; want 0, 0", c, r)
		}
	})
}
