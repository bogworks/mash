package main

import (
	"encoding/json"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
)

var trafficRow = regexp.MustCompile(`(?m)^traffic:        [0-9.]+[KMG]? messages?, (under 1 KB|[0-9.]+ [KMG]B) in the last (minute|[0-9]+ min|hour)$`)

// A session's status tool and mash status at its shell both show the traffic of the session's own connection, and a shell
// with no session shows none.
func TestStatusDetailShowsTheSessionsTraffic(t *testing.T) {
	t.Parallel()
	w := newWorld(t, "a", "b")
	if out, _ := w.cli(t, "a", "status", "--detail"); strings.Contains(out, "traffic") {
		t.Fatalf("shell with no session: %s", out)
	}
	w.env["a"]["MASH_SPOOL_FROM_START"] = "1"
	s := startServe(t, w.env["a"])
	s.initialize(t)
	waitStoredScan(t, w.env["a"])

	// the tool answers from the connection's counters, which the first sample already made readable
	var tool string
	eventually(t, 10*time.Second, "the tool shows traffic", func() bool {
		tool = resultText(s.call(t, 40, "status", `{"detail":true}`))
		return trafficRow.MatchString(tool)
	})

	// the shell reads what the serve recorded
	var out string
	eventually(t, 10*time.Second, "the shell shows traffic", func() bool {
		out, _ = w.cli(t, "a", "status", "--detail")
		return trafficRow.MatchString(out)
	})
	_, js := shellSession(t, w)
	var m struct {
		Session struct {
			Traffic struct {
				LastHour map[string]uint64 `json:"last_hour"`
				WindowS  *int64            `json:"window_s"`
				Content  bool              `json:"bytes_are_messages_only"`
			} `json:"traffic"`
		} `json:"session"`
	}
	if err := json.Unmarshal([]byte(js), &m); err != nil || m.Session.Traffic.WindowS == nil || !m.Session.Traffic.Content || len(m.Session.Traffic.LastHour) != 4 {
		t.Errorf("json %s: %v", js, err)
	}
	// the one line is unchanged
	if one, _ := w.cli(t, "a", "status"); strings.Contains(one, "traffic") || strings.Count(one, "\n") != 1 {
		t.Errorf("one line: %q", one)
	}
}

var trafficCells = regexp.MustCompile(`(?m)^traffic:        ([0-9]+) messages?, (?:under 1 KB|([0-9]+) KB) `)

// trafficNow is the message count and the message kilobytes (0 for "under 1 KB") of the traffic row the status tool shows,
// and whether the row has figures in that shape. The tool reads the connection's counters as they are, so a message that
// just arrived shows without waiting for the next one-minute sample; the counts are plain integers under 1000 messages.
func trafficNow(t *testing.T, s *session, id int) (msgs, kb int, ok bool) {
	t.Helper()
	return parseTrafficCells(resultText(s.call(t, id, "status", `{"detail":true}`)))
}

// parseTrafficCells reads the figures out of the traffic row of a status --detail text.
func parseTrafficCells(out string) (msgs, kb int, ok bool) {
	m := trafficCells.FindStringSubmatch(out)
	if m == nil {
		return 0, 0, false
	}
	msgs, _ = strconv.Atoi(m[1])
	kb, _ = strconv.Atoi(m[2])
	return msgs, kb, true
}

// trafficShell is the same figures from mash status --detail at the shell, which reads the snapshot the serve records
// after each sample (one a minute), so it lags the live tool by up to a sample.
func trafficShell(t *testing.T, w *world) (msgs, kb int, ok bool) {
	t.Helper()
	out, _ := w.cli(t, "a", "status", "--detail")
	return parseTrafficCells(out)
}

// A message sent to the session raises the figures it shows: at least one more message, and at least the message's size
// more bytes. Counters stuck at zero, or a row that never moves, fail this.
func TestStatusDetailTrafficRisesWithAMessage(t *testing.T) {
	t.Parallel()
	w := newWorld(t, "a", "b")
	w.env["a"]["MASH_SPOOL_FROM_START"] = "1"
	s := startServe(t, w.env["a"])
	s.initialize(t)
	waitStoredScan(t, w.env["a"])

	id := 50
	var msgs0, kb0 int
	eventually(t, 10*time.Second, "the tool shows traffic", func() bool {
		id++
		var ok bool
		msgs0, kb0, ok = trafficNow(t, s, id)
		return ok
	})

	var shellMsgs0, shellKB0 int
	eventually(t, 10*time.Second, "the shell shows traffic", func() bool {
		var ok bool
		shellMsgs0, shellKB0, ok = trafficShell(t, w)
		return ok
	})

	// a body of 30000 bytes: the row counts in whole KB, so at least 29 KB more must show
	const size = 30000
	if out, code := w.cli(t, "b", "send", tTo("a"), strings.Repeat("x", size)); code != 0 {
		t.Fatalf("send: %d %s", code, out)
	}
	var msgs1, kb1 int
	eventually(t, 10*time.Second, "the traffic row counts the message", func() bool {
		id++
		var ok bool
		msgs1, kb1, ok = trafficNow(t, s, id)
		return ok && msgs1 >= msgs0+1 && kb1 >= kb0+size/1000-1
	})

	// the shell shows the serve's recorded snapshot, which is taken once a minute: allow for one sample (and a little more)
	var shellMsgs1, shellKB1 int
	eventually(t, 90*time.Second, "the shell's traffic row counts the message", func() bool {
		var ok bool
		shellMsgs1, shellKB1, ok = trafficShell(t, w)
		if ok && shellMsgs1 >= shellMsgs0+1 && shellKB1 >= shellKB0+size/1000-1 {
			return true
		}
		time.Sleep(2 * time.Second)
		return false
	})
	t.Logf("shell traffic: %d messages, %d KB before; %d messages, %d KB after", shellMsgs0, shellKB0, shellMsgs1, shellKB1)
	t.Logf("traffic: %d messages, %d KB before; %d messages, %d KB after a %d-byte message", msgs0, kb0, msgs1, kb1, size)
}
