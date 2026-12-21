package main

import (
	"encoding/json"
	"regexp"
	"strings"
	"testing"
	"time"
)

var channelWakesRow = regexp.MustCompile(`(?m)^channel wakes sent: (none since this session started|\d+, last \d{4}-\d\d-\d\d \d\d:\d\d UTC)$`)

// shellChannel is channel_writes and last_channel_write of the session object of status --detail --json at the shell.
func shellChannel(t *testing.T, w *world) (int, string) {
	t.Helper()
	out, _ := w.cli(t, "a", "status", "--detail", "--json")
	var m struct {
		Session struct {
			Writes int    `json:"channel_writes"`
			Last   string `json:"last_channel_write"`
		} `json:"session"`
	}
	if err := json.Unmarshal([]byte(out), &m); err != nil {
		t.Fatalf("status --detail --json: %q: %v", out, err)
	}
	return m.Session.Writes, m.Session.Last
}

// Before serve writes a channel notification the tool and the shell say none; after one, both say a count with the time, and
// the usual answer does not mention it.
func TestStatusDetailChannelWritesInSessionAndAtShell(t *testing.T) {
	w, s := hooklessWorld(t, 150*time.Millisecond)
	const none = "channel wakes sent: none since this session started"
	if out := resultText(s.call(t, 40, "status", `{"detail":true}`)); !strings.Contains(out, none) {
		t.Errorf("tool at first: %s", out)
	}
	if out, _ := w.cli(t, "a", "status", "--detail"); !strings.Contains(out, none) {
		t.Errorf("shell at first: %s", out)
	}
	if n, last := shellChannel(t, w); n != 0 || last != "" {
		t.Errorf("shell json at first: %d %q", n, last)
	}
	if _, code := w.cli(t, "b", "send", tTo("a"), "wake me"); code != 0 {
		t.Fatal("send failed")
	}
	s.await(t, 15*time.Second, isChannel)
	var tool string
	id := 41
	eventually(t, 10*time.Second, "the tool counts the write", func() bool {
		id++
		tool = resultText(s.call(t, id, "status", `{"detail":true}`))
		return !strings.Contains(tool, none)
	})
	if !channelWakesRow.MatchString(tool) || strings.Contains(tool, none) {
		t.Errorf("tool: %s", tool)
	}
	var out string
	eventually(t, 10*time.Second, "the shell reads the write from the record", func() bool {
		out, _ = w.cli(t, "a", "status", "--detail")
		return !strings.Contains(out, none)
	})
	if !channelWakesRow.MatchString(out) {
		t.Errorf("shell: %s", out)
	}
	n, last := shellChannel(t, w)
	if _, err := time.Parse(time.RFC3339, last); n < 1 || err != nil || !strings.HasSuffix(last, "Z") {
		t.Errorf("shell json: %d %q (%v)", n, last, err)
	}
	if one, _ := w.cli(t, "a", "status"); strings.Contains(one, "channel") {
		t.Errorf("the usual answer shows it: %q", one)
	}
	if doc, _ := w.cli(t, "a", "doctor"); !regexp.MustCompile(`(?m)^channel +ok +wakes sent: [1-9][0-9]*, last `).MatchString(doc) {
		t.Errorf("doctor: %s", doc)
	}
}
