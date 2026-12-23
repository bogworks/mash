package release

import (
	"go/version"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

var (
	goImageRef = regexp.MustCompile(`\bgolang(?::[\w.-]+(?:@sha256:[0-9a-f]+)?|@sha256:[0-9a-f]+)`)
	// The tag is the image's Go version, written next to the digest so this test needs no docker and no network.
	goImagePin = regexp.MustCompile(`^golang:(\d+\.\d+\.\d+)@sha256:[0-9a-f]{64}$`)
	goModGo    = regexp.MustCompile(`(?m)^go (\S+)$`)
)

// TestGoImagePins: every golang image named by scripts/ and .github/ (comment lines aside) is the same
// golang:X.Y.Z@sha256 pin, and its Go is not older than go.mod needs. The official images set GOTOOLCHAIN=local, so an
// older one cannot build the module (#2613). When go.mod is raised, set each pin to the new version and its digest
// (docker buildx imagetools inspect golang:X.Y.Z).
func TestGoImagePins(t *testing.T) {
	root := repoRoot(t)
	mod, err := os.ReadFile(filepath.Join(root, "go.mod"))
	if err != nil {
		t.Fatal(err)
	}
	m := goModGo.FindSubmatch(mod)
	if m == nil {
		t.Fatal("go.mod has no go line")
	}
	need := string(m[1])
	out, err := exec.Command("git", "-C", root, "ls-files", "-z", "--", "scripts", ".github").Output()
	if err != nil {
		t.Fatalf("git ls-files: %v", err)
	}
	first, firstAt := "", ""
	for _, rel := range strings.Split(strings.TrimSuffix(string(out), "\x00"), "\x00") {
		b, err := os.ReadFile(filepath.Join(root, rel))
		if err != nil {
			t.Fatal(err)
		}
		for i, line := range strings.Split(string(b), "\n") {
			if s := strings.TrimSpace(line); strings.HasPrefix(s, "#") || strings.HasPrefix(s, "//") {
				continue
			}
			for _, ref := range goImageRef.FindAllString(line, -1) {
				pin := goImagePin.FindStringSubmatch(ref)
				if pin == nil {
					t.Errorf("%s:%d: %s is not pinned as golang:X.Y.Z@sha256:<digest>", rel, i+1, ref)
					continue
				}
				if version.Compare("go"+pin[1], "go"+need) < 0 {
					t.Errorf("%s:%d: go.mod needs go %s, the pinned image has go %s", rel, i+1, need, pin[1])
				}
				if first == "" {
					first, firstAt = ref, rel
				} else if ref != first {
					t.Errorf("%s:%d: pin %s differs from %s in %s", rel, i+1, ref, first, firstAt)
				}
			}
		}
	}
	if first == "" {
		t.Error("no pinned golang image found under scripts/ or .github/")
	}
}
