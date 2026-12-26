package mash

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/bogworks/mash/internal/testenv"
)

type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// swapStderr puts a file in the place of standard error until the test ends, and returns what was written to it. A
// test that calls it must not be parallel.
func swapStderr(t *testing.T) func() string {
	t.Helper()
	f, err := os.Create(filepath.Join(t.TempDir(), "stderr"))
	if err != nil {
		t.Fatal(err)
	}
	was := os.Stderr
	os.Stderr = f
	t.Cleanup(func() {
		os.Stderr = was
		_ = f.Close()
	})
	return func() string {
		raw, err := os.ReadFile(f.Name())
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
}

// reports opens alice with log and makes it report twice: a send that the server's permissions refuse, which the NATS
// error handler reports, and a forwarded mail, which the core reports. Both are written before the Send returns.
func reports(t *testing.T, log *slog.Logger) {
	t.Helper()
	d := start(t, testenv.Options{})
	a, _ := d.add(t, alice)
	p, _ := d.add(t, peer)
	d.add(t, bob) // another owner's: alice may not mail it
	a.Log = log
	e := openOK(t, a)
	sendFails(t, e, bob, "x", SendOptions{}, ErrNotAllowed)
	n := sendOK(t, openOK(t, p), alice, "to forward", SendOptions{})
	sendOK(t, e, peer, "forwarded", SendOptions{Forwards: n})
}

func TestLog(t *testing.T) {
	stderr := swapStderr(t)
	var out lockedBuffer
	reports(t, slog.New(slog.NewJSONHandler(&out, nil)))

	want := []string{"nats: ", "trace relay: sent to "}
	for line := range strings.Lines(out.String()) {
		var r struct{ Level, Msg, Endpoint string }
		if err := json.Unmarshal([]byte(line), &r); err != nil {
			t.Fatalf("%v: %q", err, line)
		}
		if r.Level != "WARN" || r.Endpoint != alice || strings.HasSuffix(r.Msg, "\n") {
			t.Errorf("record %q", line)
		}
		for i, w := range want {
			if strings.HasPrefix(r.Msg, w) {
				want[i] = "\x00" // seen
			}
		}
	}
	for _, w := range want {
		if w != "\x00" {
			t.Errorf("no record begins with %q in %q", w, out.String())
		}
	}
	if s := stderr(); s != "" {
		t.Errorf("standard error: %q", s)
	}
}

func TestNoLog(t *testing.T) {
	stderr := swapStderr(t)
	reports(t, nil)
	if s := stderr(); s != "" {
		t.Errorf("standard error: %q", s)
	}
}
