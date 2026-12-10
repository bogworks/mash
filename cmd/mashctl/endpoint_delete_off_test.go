package main

import (
	"strings"
	"testing"
)

// With the policy switch off (and in a release build, where it cannot be on) a delete is what it was before policy: the
// user key is revoked by revokeUsers, once, and the success line is the old one.
func TestDeleteWithSwitchOffIsUnchanged(t *testing.T) {
	h := newFleetEnv(t)
	h.seed(ad("off"))
	calls := fakeRevoke(t, nil)
	out, errb, code := h.run("endpoint", "delete", "o.g.off", "--yes")
	if code != 0 || !strings.HasPrefix(out, "Deleted endpoint o.g.off\n") || strings.Contains(out, "its credential no longer works") {
		t.Fatalf("exit %d, stdout %q, stderr %q", code, out, errb)
	}
	if len(*calls) != 1 || len((*calls)[0].users) != 1 {
		t.Fatalf("revokeUsers calls %+v, want one for the user key", *calls)
	}
	if _, ok := h.record(ad("off")); ok {
		t.Error("the directory record is still there")
	}
}
