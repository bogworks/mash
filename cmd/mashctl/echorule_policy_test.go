//go:build policy

package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestMashctlPolicyNeverPrintsASecret(t *testing.T) {
	on := map[string]string{"MASH_FEATURES": "policy"}
	for _, w := range fakeWords {
		wantHidden(t, on, "policy", w)
		wantHidden(t, on, "policy", "apply", "x.json", "--expect-generation", w)
		wantHidden(t, on, "policy", "explain", "alice.dev.design", "bob.dev.design", "--verb", w)
		for _, c := range []string{"check", "plan", "apply", "show", "explain"} {
			wantHidden(t, on, "policy", c, "--"+w)
		}
	}
	for _, w := range []string{"eyJFAKEnotarealtoken", "SUAFAKESEEDAAAAAAAAAAAAAAAAAAAAAA"} {
		for _, c := range []string{"check", "plan", "apply"} {
			wantHidden(t, on, "policy", c, w)
		}
		wantHidden(t, on, "policy", "explain", "alice.dev.design", "bob.dev.design", "--file", w)
		// A file that is there under such a name is read, and still not named.
		there := filepath.Join(t.TempDir(), w)
		if err := os.WriteFile(there, []byte("not a policy"), 0o600); err != nil {
			t.Fatal(err)
		}
		for _, c := range []string{"check", "plan"} {
			wantHidden(t, on, "policy", c, there)
			wantHidden(t, on, "policy", c, there, "--json")
		}
	}
}
