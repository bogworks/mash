package storedmsg

import (
	"regexp"
	"testing"

	"github.com/nats-io/nats.go"
)

func TestPrivateInboxes(t *testing.T) {
	seen := map[string]bool{}
	for range 2 {
		var o nats.Options
		if err := PrivateInboxes("_INBOX")(&o); err != nil {
			t.Fatal(err)
		}
		if !regexp.MustCompile(`^_INBOX\.[0-9a-f]{32}$`).MatchString(o.InboxPrefix) || seen[o.InboxPrefix] {
			t.Errorf("the prefix %q is not _INBOX and 16 random bytes of its own", o.InboxPrefix)
		}
		seen[o.InboxPrefix] = true
	}
}
