package endpoint

import (
	"os"
	"testing"
	"time"

	"github.com/bogworks/mash/internal/delivery"
)

// Open gives no session identity, so the endpoints a test opens in one process never take the lease from one another as
// one session; a test that wants that passes an identity to OpenSession (ADR 0092).
func TestMain(m *testing.M) {
	delivery.WakeReadTimeout = 2 * time.Minute // the wake read must not hit its 5 s bound on a loaded runner
	os.Exit(m.Run())
}
