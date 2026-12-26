package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// An endpoint opened without commandOptions would not verify discovery, and would report nothing.
func TestEveryOpenHasTheCommandsOptions(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	opens := 0
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		lines := strings.Split(string(src), "\n")
		for i, l := range lines {
			if !strings.Contains(l, "endpoint.Open") {
				continue
			}
			opens++
			// serve builds its options on the line above the open.
			if !strings.Contains(l, "commandOptions(") && (i == 0 || !strings.Contains(lines[i-1], "commandOptions(")) {
				t.Errorf("%s:%d opens an endpoint without commandOptions: %s", f, i+1, strings.TrimSpace(l))
			}
		}
	}
	if opens == 0 {
		t.Fatal("found no open of an endpoint: this test no longer looks at anything")
	}
}
