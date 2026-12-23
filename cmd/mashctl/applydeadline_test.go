package main

import (
	"testing"
	"time"

	"github.com/bogworks/mash/internal/apply"
)

// TestApplyDeadlineCoversRevokeWorstCase pins applyDeadline to at least the longest a revocation can take.
func TestApplyDeadlineCoversRevokeWorstCase(t *testing.T) {
	if applyDeadline < apply.RevokeWorstCase {
		t.Fatalf("applyDeadline %v is shorter than apply.RevokeWorstCase %v", applyDeadline, apply.RevokeWorstCase)
	}
}

// TestRevocationWithProductionWindows runs a whole reissue and a whole delete on a real server with the production read
// windows: each revocation must end inside the default deadline, with the old credential refused.
func TestRevocationWithProductionWindows(t *testing.T) {
	realWindows(t)
	w := newAgainWorld(t)
	w.do("endpoint", "create", againAlice)
	creds := w.keepCreds(againAlice)
	for _, args := range [][]string{{"endpoint", "reissue", againAlice}, {"endpoint", "delete", againAlice, "--yes"}} {
		if !w.accepts(creds) {
			t.Fatalf("%v: the credential is refused before the command", args)
		}
		start := time.Now()
		w.do(args...)
		// a revocation has at least one read of the applied records (2 s) and one of the stored ones (5 s)
		if took := time.Since(start); took < 7*time.Second {
			t.Errorf("%v took %v: not the production windows", args, took)
		}
		if w.accepts(creds) {
			t.Fatalf("%v: the old credential is still accepted", args)
		}
		if args[1] == "reissue" {
			creds = w.keepCreds(againAlice)
		}
	}
}
