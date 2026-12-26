package main

import (
	"os/exec"
	"slices"
	"strings"
	"testing"
)

// mashctl administers a fleet and is not an endpoint: it links nothing of internal/endpoint, not even indirectly.
func TestImportBoundary(t *testing.T) {
	out, err := exec.Command("go", "list", "-deps", ".").Output()
	if err != nil {
		t.Fatal(err)
	}
	deps := strings.Fields(string(out))
	if !slices.Contains(deps, "github.com/bogworks/mash/internal/version") {
		t.Fatalf("go list -deps lacks internal/version: %q", out)
	}
	if slices.Contains(deps, "github.com/bogworks/mash/internal/endpoint") {
		t.Error("mashctl depends on internal/endpoint")
	}
}
