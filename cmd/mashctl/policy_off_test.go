//go:build !policy

package main

import (
	"bytes"
	"strings"
	"testing"
)

// Built without the policy tag (every release), `policy` is an unknown command even with the switch on: the command
// and the engine are not in the binary.
func TestPolicyAbsentWithoutBuildTag(t *testing.T) {
	var o, e bytes.Buffer
	env := map[string]string{"HOME": t.TempDir(), "MASH_FEATURES": "policy"}
	code := runEnv([]string{"policy", "check", "p.json"}, func(k string) string { return env[k] }, &o, &e)
	if code == 0 || !strings.Contains(e.String(), "policy") {
		t.Errorf("exit %d: %q %q", code, o.String(), e.String())
	}
}
