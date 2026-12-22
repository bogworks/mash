//go:build !policy

package main

import (
	"bytes"
	"path/filepath"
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

// Built without the policy tag, endpoint create and delete take no policy path even with the switch on: no bucket is
// asked for and no refusal of a create under a policy can be reached.
func TestCreateAndDeleteIgnorePolicyWithoutBuildTag(t *testing.T) {
	h := newFleetEnv(t)
	h.env["MASH_FEATURES"] = "policy"
	stubRevoke(t)
	noTerminal(t)
	if so, se, code := h.run("endpoint", "create", "o.g.new", "--out", filepath.Join(t.TempDir(), "new.join")); code != 0 {
		t.Fatalf("create: exit %d, stdout %q, stderr %q", code, so, se)
	}
	if so, se, code := h.run("endpoint", "delete", "o.g.new", "--yes"); code != 0 {
		t.Fatalf("delete: exit %d, stdout %q, stderr %q", code, so, se)
	}
}
