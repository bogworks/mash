package main

import (
	"path/filepath"
	"strings"
	"testing"
)

// A supplied key that the run which held the lock cancelled is not signed by the run that waited for it.
func TestEndpointReissueReadsRevocationAgainUnderTheLock(t *testing.T) {
	h := newFleetEnv(t)
	calls := fakeRevoke(t, nil)
	revoked := false
	a := ad("late-revoke")
	h.seed(a)
	pub, file, _ := epKey(t, t.TempDir(), "given")
	fakeKeyRevoked(t, func(p string) (bool, error) { return revoked && p == pub, nil })
	epBeforeReissueLock = func() { revoked = true }
	t.Cleanup(func() { epBeforeReissueLock = nil })
	out := filepath.Join(t.TempDir(), "r.join")
	before := userOf(t, h, a)
	so, se, code := h.run("endpoint", "reissue", a.String(), "--out", out, "--public-key", file)
	if code != 1 || so != "" || !strings.Contains(flat(se), "was revoked") {
		t.Fatalf("%d %q %q", code, so, se)
	}
	if !gone(t, out) || !gone(t, out+".pending") || userOf(t, h, a) != before || len(*calls) != 0 {
		t.Error("the refused run changed something")
	}
}
