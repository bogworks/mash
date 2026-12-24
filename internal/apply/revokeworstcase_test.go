package apply

import (
	"testing"
	"time"
)

// TestRevokeWorstCaseCoversEveryTerm builds the worst case of a revocation term by term from the constants the code
// waits on, so changing a window or defaultVerifyTries without the bound fails here.
func TestRevokeWorstCaseCoversEveryTerm(t *testing.T) {
	base := max(appliedWindow, lookupFullWindow) // one base lookup: its two reads run at the same time
	prove := appliedWindow + lookupFullWindow
	tries := time.Duration(defaultVerifyTries)
	sum := defaultLockWait + // the key-store lock
		pingTotal + // the server ping
		4*base + // two attempts of two base lookups
		ackWait + // the push
		tries*prove + (tries-1)*defaultVerifyWait // the read-back
	if RevokeWorstCase < sum {
		t.Fatalf("RevokeWorstCase %v is shorter than its terms %v", RevokeWorstCase, sum)
	}
}
