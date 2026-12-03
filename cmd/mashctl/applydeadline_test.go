package main

import (
	"testing"

	"github.com/bogworks/mash/internal/apply"
)

// TestApplyDeadlineCoversRevokeWorstCase pins applyDeadline to at least the longest a revocation can take.
func TestApplyDeadlineCoversRevokeWorstCase(t *testing.T) {
	if applyDeadline < apply.RevokeWorstCase {
		t.Fatalf("applyDeadline %v is shorter than apply.RevokeWorstCase %v", applyDeadline, apply.RevokeWorstCase)
	}
}
