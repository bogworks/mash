package main

import (
	"os/exec"
	"slices"
	"strings"
	"testing"
)

// mashctl administers a fleet and is not an endpoint: it links nothing of internal/endpoint, not even indirectly.
func TestImportBoundary(t *testing.T) {
	for _, tags := range []string{"", "policy"} {
		out, err := exec.Command("go", "list", "-tags", tags, "-deps", ".").Output()
		if err != nil {
			t.Fatal(err)
		}
		deps := strings.Fields(string(out))
		if !slices.Contains(deps, "github.com/bogworks/mash/internal/version") {
			t.Fatalf("tags %q: go list -deps lacks internal/version: %q", tags, out)
		}
		if slices.Contains(deps, "github.com/bogworks/mash/internal/endpoint") {
			t.Errorf("tags %q: mashctl depends on internal/endpoint", tags)
		}
	}
}
