package main

import (
	"path/filepath"
	"strings"
	"testing"
)

// With the policy switch off (and in a release build, where it cannot be on) a reissue is what it was before policy: the
// old user key is revoked by revokeUsers, once, and the success line is the old one.
func TestReissueWithSwitchOffIsUnchanged(t *testing.T) {
	h := newFleetEnv(t)
	calls := fakeRevoke(t, nil)
	out := t.TempDir()
	oldPub, oldFile, _ := epKey(t, out, "old")
	a := ad("off")
	if _, se, code := h.run("endpoint", "create", a.String(), "--out", filepath.Join(out, "old.join"), "--public-key", oldFile); code != 0 {
		t.Fatalf("create: %q", se)
	}
	_, newFile, _ := epKey(t, out, "new")
	so, se, code := h.run("endpoint", "reissue", a.String(), "--out", filepath.Join(out, "new.join"), "--public-key", newFile)
	if code != 0 || !strings.HasPrefix(so, "Reissued credentials for "+a.String()+"\n") || strings.Contains(so, "its old key no longer works") {
		t.Fatalf("exit %d, stdout %q, stderr %q", code, so, se)
	}
	if len(*calls) != 1 || len((*calls)[0].users) != 1 || (*calls)[0].users[0] != oldPub {
		t.Fatalf("revokeUsers calls %+v, want one for the old key", *calls)
	}
}
