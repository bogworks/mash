package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/bogworks/mash/internal/endpoint"
	"github.com/bogworks/mash/internal/store"
)

// Mail removed unread is in plain status until 7 days after serve saw it (ADR 0319; #3098).

var lostNumber = regexp.MustCompile(`at least (\d+) messages? (?:was|were) removed unread`)

// lostIn is the number of the lost line of status with args, 0 when it has none.
func lostIn(t *testing.T, w *world, args ...string) int {
	t.Helper()
	out, code := w.cli(t, "a", append([]string{"status"}, args...)...)
	if code != 0 {
		t.Fatalf("status %d:\n%s", code, out)
	}
	m := lostNumber.FindStringSubmatch(strings.Join(strings.Fields(out), " "))
	if m == nil {
		return 0
	}
	n, err := strconv.Atoi(m[1])
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// lostJSON is at_least of the lost note of status --json with args, 0 when there is none.
func lostJSON(t *testing.T, w *world, args ...string) int {
	t.Helper()
	out, _ := w.cli(t, "a", append([]string{"status", "--json"}, args...)...)
	var st struct {
		Notes []struct {
			Note    string `json:"note"`
			AtLeast int    `json:"at_least"`
		} `json:"notes"`
	}
	if err := json.Unmarshal([]byte(out), &st); err != nil {
		t.Fatalf("status --json: %v: %s", err, out)
	}
	for _, n := range st.Notes {
		if n.Note == "lost" {
			return n.AtLeast
		}
	}
	return 0
}

// smallInbox caps the inbox of a, so that more mail removes the oldest.
func smallInbox(t *testing.T, w *world) {
	t.Helper()
	js, err := jetstream.New(w.e.Conn(t, w.e.AdminCreds))
	if err != nil {
		t.Fatal(err)
	}
	st, err := js.Stream(t.Context(), tAddr("a").InboxStream())
	if err != nil {
		t.Fatal(err)
	}
	cfg := st.CachedInfo().Config
	cfg.MaxBytes = 8 << 10
	cfg.MaxMsgSize = 1 << 10
	if _, err := js.UpdateStream(t.Context(), cfg); err != nil {
		t.Fatal(err)
	}
}

// stopDrained ends s once the server has every acknowledgement of a's inbox consumer. A serve that stops earlier naks
// what it has not judged, and the redeliveries lower the lost number (ADR 0319).
func stopDrained(t *testing.T, w *world, s *session) {
	t.Helper()
	js, err := jetstream.New(w.e.Conn(t, w.e.AdminCreds))
	if err != nil {
		t.Fatal(err)
	}
	cons, err := js.Consumer(t.Context(), tAddr("a").InboxStream(), store.Consumer)
	if err != nil {
		t.Fatal(err)
	}
	eventually(t, testWait, "every message of a is acknowledged", func() bool {
		ci, err := cons.Info(t.Context())
		return err == nil && ci.NumPending == 0 && ci.NumAckPending == 0
	})
	stopServe(t, s)
}

// serveAt runs a serve with the clock at now until done says what it recorded is there, then stops it, drained.
func serveAt(t *testing.T, w *world, now time.Time, done func(record []string) bool) {
	t.Helper()
	old := endpoint.LostClock
	endpoint.LostClock = func() time.Time { return now }
	defer func() { endpoint.LostClock = old }()
	s := hookedServe(t, w, "a")
	p := filepath.Join(spoolOf(w.env["a"]).Dir, "lost-told")
	eventually(t, testWait, fmt.Sprintf("serve recorded the lost mail at %s", now), func() bool {
		b, err := os.ReadFile(p)
		return err == nil && done(strings.Fields(string(b)))
	})
	stopDrained(t, w, s)
}

// recorded is true once the record holds a count that is not yet told.
func recorded(f []string) bool { return len(f) == 4 && f[3] != "0" }

// expired is true once the count has been made the base.
func expired(f []string) bool { return len(f) == 4 && f[1] == f[2] && f[3] == "0" }

func TestStatusSaysLostMailFor7Days(t *testing.T) {
	w := newWorld(t, "a")
	smallInbox(t, w)
	start := time.Now()
	w.floodOrdinary(t, "a", 200) // no serve runs
	first := lostIn(t, w)
	if first == 0 {
		t.Fatal("status says nothing of mail removed while no serve ran")
	}
	p := filepath.Join(spoolOf(w.env["a"]).Dir, "lost-told")
	if _, err := os.Stat(p); !os.IsNotExist(err) {
		t.Fatalf("status wrote the record: %v", err)
	}

	serveAt(t, w, start, recorded)
	if fi, err := os.Stat(p); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("record: %v %v", fi, err)
	}
	serveAt(t, w, start.Add(time.Minute), recorded)
	serveAt(t, w, start.Add(2*time.Minute), recorded)
	// a restart keeps the date the loss was first seen, so that the 7 days end
	if b, err := os.ReadFile(p); err != nil || !strings.HasSuffix(string(b), " "+strconv.FormatInt(start.Unix(), 10)+"\n") {
		t.Fatalf("record after two restarts: %q %v, want the date of the first", b, err)
	}
	out, _ := w.cli(t, "a", "status")
	line := fmt.Sprintf("\n  lost: at least %d messages were removed unread: the inbox was full or they\n        were too old", first)
	if !strings.Contains(strings.Join(strings.Fields(out), " "), strings.Join(strings.Fields(line), " ")) || lostIn(t, w) != first {
		t.Fatalf("after two restarts, want %d lost:\n%s", first, out)
	}
	if got := lostJSON(t, w); got != first {
		t.Fatalf("--json at_least %d, want %d", got, first)
	}

	s := hookedServe(t, w, "a")
	if got := resultText(s.call(t, 3, "status", `{}`)); !strings.Contains(strings.Join(strings.Fields(got), " "), fmt.Sprintf("at least %d messages were removed unread", first)) {
		t.Fatalf("the status tool:\n%s", got)
	}
	stopDrained(t, w, s)

	serveAt(t, w, start.Add(8*24*time.Hour), expired)
	if got := lostIn(t, w); got != 0 {
		t.Fatalf("after 7 days status still says %d lost", got)
	}
	if got := lostJSON(t, w); got != 0 {
		t.Fatalf("after 7 days --json still says %d lost", got)
	}
	if got := lostIn(t, w, "--detail"); got != first {
		t.Fatalf("--detail says %d, want the lifetime %d", got, first)
	}
	if got := lostJSON(t, w, "--detail"); got != first {
		t.Fatalf("--detail --json says %d, want the lifetime %d", got, first)
	}

	w.floodOrdinary(t, "a", 200) // past what serve was delivered, so more is lost unread
	all := lostIn(t, w, "--detail")
	if got := lostIn(t, w); all <= first || got != all-first {
		t.Fatalf("after new loss status says %d, want %d (lifetime %d, told %d)", got, all-first, all, first)
	}
}

// A record that is damaged or of another inbox hides nothing, and serve makes it good.
func TestStatusLostRecordDamaged(t *testing.T) {
	w := newWorld(t, "a")
	smallInbox(t, w)
	w.floodOrdinary(t, "a", 200)
	all := lostIn(t, w)
	dir := spoolOf(w.env["a"]).Dir
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, "lost-told")
	for _, bad := range []string{"\x00garbage", "OTHER@2000-01-01T00:00:00Z 999999 999999 0\n"} {
		if err := os.WriteFile(p, []byte(bad), 0o600); err != nil {
			t.Fatal(err)
		}
		if got := lostIn(t, w); all == 0 || got != all {
			t.Fatalf("with record %q status says %d, want %d", bad, got, all)
		}
	}
	serveAt(t, w, time.Now(), func(f []string) bool { return recorded(f) && f[0] != "OTHER@2000-01-01T00:00:00Z" })
	if got := lostIn(t, w); got != all {
		t.Fatalf("after serve status says %d, want %d", got, all)
	}
}

// The number the server shows can fall, as a redelivery counts as a delivery. serve lowers the told number with it,
// so that a later loss is told.
func TestStatusLostNumberThatFell(t *testing.T) {
	w := newWorld(t, "a")
	smallInbox(t, w)
	start := time.Now()
	w.floodOrdinary(t, "a", 200)
	serveAt(t, w, start, recorded)
	p := filepath.Join(spoolOf(w.env["a"]).Dir, "lost-told")
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	// a record told when the number was higher than it is now
	higher := lostIn(t, w, "--detail") + 1000
	line := fmt.Sprintf("%s %d %d 0\n", strings.Fields(string(b))[0], higher, higher)
	if err := os.WriteFile(p, []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}

	var told int
	serveAt(t, w, start, func(f []string) bool {
		if !expired(f) {
			return false
		}
		told, err = strconv.Atoi(f[1])
		return err == nil && told < higher
	})
	w.floodOrdinary(t, "a", 200)
	all := lostIn(t, w, "--detail")
	if got := lostIn(t, w); all <= told || got != all-told {
		t.Fatalf("after new loss status says %d, want %d (lifetime %d, told %d)", got, all-told, all, told)
	}
}

// The number can fall to above what was told. A later rise below the earlier peak is still a rise: the loss is dated
// anew, not told with the old one.
func TestStatusLostNumberThatFellAboveTheTold(t *testing.T) {
	w := newWorld(t, "a")
	smallInbox(t, w)
	start := time.Now()
	w.floodOrdinary(t, "a", 200)
	serveAt(t, w, start, recorded)
	p := filepath.Join(spoolOf(w.env["a"]).Dir, "lost-told")
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	// nothing told, and a number seen six days ago that was higher than it is now
	n := lostIn(t, w)
	old := start.Add(-6 * 24 * time.Hour).Unix()
	line := fmt.Sprintf("%s 0 %d %d\n", strings.Fields(string(b))[0], n+1000, old)
	if err := os.WriteFile(p, []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}
	serveAt(t, w, start, func(f []string) bool {
		return len(f) == 4 && f[2] == strconv.Itoa(n) && f[3] == strconv.FormatInt(old, 10)
	})
	w.floodOrdinary(t, "a", 200) // past what serve was delivered
	more := lostIn(t, w)
	if more <= n || more >= n+1000 {
		t.Fatalf("after new loss status says %d, want above %d", more, n)
	}
	serveAt(t, w, start, func(f []string) bool {
		return len(f) == 4 && f[2] == strconv.Itoa(more) && f[3] == strconv.FormatInt(start.Unix(), 10)
	})
}
