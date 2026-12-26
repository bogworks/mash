package endpoint

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// With no ClientOptions.Log the endpoint reports on standard error, as the commands do.
func TestClientWithoutLogReportsOnStandardError(t *testing.T) {
	f := newFixture(t, "a")
	file, err := os.Create(filepath.Join(t.TempDir(), "stderr"))
	if err != nil {
		t.Fatal(err)
	}
	was := os.Stderr
	os.Stderr = file
	t.Cleanup(func() {
		os.Stderr = was
		_ = file.Close()
	})
	ep := f.leanClient(t, "a", ClientOptions{})
	if ep.log.Writer() != file || ep.log.Prefix() != "mash["+ep.cfg.DisplayName()+"]: " {
		t.Errorf("the endpoint's logger has prefix %q", ep.log.Prefix())
	}
	// Refused by the permissions, which only the connection's error handler hears of.
	if err := ep.nc.Publish("agents.mail.another.x.y", nil); err != nil {
		t.Fatal(err)
	}
	for end := time.Now().Add(10 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		raw, err := os.ReadFile(file.Name())
		if err != nil {
			t.Fatal(err)
		}
		if strings.HasPrefix(string(raw), "mash: nats: ") && strings.HasSuffix(string(raw), "\n") {
			return
		}
		if time.Now().After(end) {
			t.Fatalf("standard error: %q", raw)
		}
	}
}
