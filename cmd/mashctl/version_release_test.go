package main

import (
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/bogworks/mash/internal/release"
)

// The -X paths of the release build stamp what `mashctl version` prints. A -X that names no variable is silently
// ignored by the linker, so only a built binary shows it.
func TestReleaseBuildFlagsStampTheVersion(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "mashctl")
	args := append([]string{"build"}, release.BuildFlags("7.8.9", "abc1234")...)
	if out, err := exec.Command("go", append(args, "-o", bin, ".")...).CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	out, err := exec.Command(bin, "version").Output()
	if err != nil || string(out) != "mashctl v7.8.9 (abc1234)\n" {
		t.Fatalf("%q %v", out, err)
	}
}
