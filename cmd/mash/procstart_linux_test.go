package main

import (
	"fmt"
	"os"
	"strings"
	"testing"
)

// startOf is pid's start time, read from the OS, in the form the lease holds it.
func startOf(t *testing.T, pid int) (string, bool) {
	t.Helper()
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		t.Fatal(err)
	}
	// comm, field 2, may hold spaces and ')': count from the last ')'. The start time is field 22.
	f := strings.Fields(string(b)[strings.LastIndexByte(string(b), ')')+1:])
	if len(f) < 20 {
		t.Fatalf("malformed stat of pid %d: %q", pid, b)
	}
	return f[19], true
}
