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
	"time"

	"github.com/nats-io/nats.go"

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
		level := "WARN"
		if strings.HasPrefix(r.Msg, "trace relay: ") {
			level = "INFO"
		}
		if r.Level != level || r.Endpoint != alice || strings.HasSuffix(r.Msg, "\n") {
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

// A forwarded mail that a program receives is a routine report, a refused one is not.
func TestLogLevels(t *testing.T) {
	d := start(t, testenv.Options{})
	a, _ := d.add(t, alice)
	b, _ := d.add(t, peer)
	var out lockedBuffer
	a.Log = slog.New(slog.NewJSONHandler(&out, nil))
	e, other := openOK(t, a), openOK(t, b)
	holdOK(t, e)

	raw := nats.NewMsg(address(t, alice).MailSubject())
	raw.Data = []byte("unsigned")
	if _, err := d.env.ConnAs(t, b.Credentials, address(t, peer).Flat()).RequestMsg(raw, 10*time.Second); err != nil {
		t.Fatal(err)
	}
	n := sendOK(t, e, peer, "to forward", SendOptions{})
	sendOK(t, other, alice, "forwarded", SendOptions{Forwards: n})
	confirmOK(t, e, receiveOK(t, e))

	want := map[string]string{"refused message ": "WARN", "trace relay: mail ": "INFO"}
	got := map[string]int{}
	for line := range strings.Lines(out.String()) {
		var r struct{ Level, Msg, Endpoint string }
		if err := json.Unmarshal([]byte(line), &r); err != nil {
			t.Fatalf("%v: %q", err, line)
		}
		for begins, level := range want {
			if !strings.HasPrefix(r.Msg, begins) {
				continue
			}
			got[begins]++
			if r.Level != level || r.Endpoint != alice {
				t.Errorf("record %q, want level %s", line, level)
			}
		}
	}
	for begins := range want {
		if got[begins] != 1 {
			t.Errorf("%d records begin with %q in %q", got[begins], begins, out.String())
		}
	}
}

func TestNoLog(t *testing.T) {
	stderr := swapStderr(t)
	reports(t, nil)
	if s := stderr(); s != "" {
		t.Errorf("standard error: %q", s)
	}
}
