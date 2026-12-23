//go:build !e2e

package policye2e

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The 450-endpoint run takes longer than the usual go test timeout, on both ways run.sh starts the tests.
func TestRunShGivesThe450RunLonger(t *testing.T) {
	for _, built := range []bool{true, false} {
		for _, big := range []string{"", "1"} {
			dir := t.TempDir()
			bin, path := filepath.Join(dir, "bin"), filepath.Join(dir, "path")
			for _, d := range []string{bin, path} {
				if err := os.MkdirAll(d, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			write := func(file, script string) {
				if err := os.WriteFile(file, []byte(script), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			// run.sh digests every file the run executes, so each must be there
			for _, n := range []string{"mash", "mashctl", "mashctl-policy", "nats-server", "nats", "policymigrate"} {
				write(filepath.Join(bin, n), "#!/bin/sh\n")
			}
			const testBin = "#!/bin/sh\necho \"ARGS $*\"\n"
			if built {
				write(filepath.Join(bin, "policye2e.test"), testBin)
			} else {
				// go test -c -o PATH: the stub writes the test binary to PATH
				write(filepath.Join(path, "go"), `#!/bin/sh
[ "$1 $2" = "test -c" ] || exit 1
while [ $# -gt 0 ] && [ "$1" != -o ]; do shift; done
[ -n "$2" ] || exit 1
cat >"$2" <<'EOF'
`+testBin+`EOF
chmod 700 "$2"
`)
			}
			cmd := exec.Command("bash", "run.sh", "run")
			cmd.Env = []string{"PATH=" + path + ":" + os.Getenv("PATH"), "HOME=" + dir, "E2E_WORK=" + filepath.Join(dir, "work"),
				"E2E_BIN=" + bin, "E2E_COMMIT=x", "E2E_CREATE_450=" + big}
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("run.sh: %v\n%s", err, out)
			}
			want := "timeout 40m"
			if big == "1" {
				want = "timeout 4h"
			}
			if !strings.Contains(string(out), want) {
				t.Errorf("built %v, E2E_CREATE_450=%q: want %q in\n%s", built, big, want, out)
			}
		}
	}
}
