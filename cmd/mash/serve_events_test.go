package main

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/bogworks/mash/internal/endpoint"
)

// These tests hold the events source mash serve gives its MCP server (the `events` feature): it reads the session's
// own inbox, and it ends when the session no longer holds the endpoint.

func isMethod(method string) func(map[string]any) bool {
	return func(m map[string]any) bool { return m["method"] == method }
}

// events/poll through serve reads this endpoint's inbox: the position it stands at, then the mail that arrived after,
// under the inbox stream's name.
func TestServeEventsPollReadsTheInbox(t *testing.T) {
	w := newWorld(t, "alice", "bob")
	send := func(text string) {
		t.Helper()
		if out, code := w.cli(t, "bob", "send", tTo("alice"), text); code != 0 {
			t.Fatalf("send: %d %s", code, out)
		}
	}
	send("before the cursor")
	s := startServeArgs(t, w.env["alice"], "serve", "--feature", "events")
	s.initialize(t)
	s.tools(t)
	poll := func(id int, cursor string) map[string]any {
		t.Helper()
		s.send(t, fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"events/poll","params":{"name":"mail.received","cursor":%s}}`, id, cursor))
		m := s.await(t, testWait, idIs(float64(id)))
		r, ok := m["result"].(map[string]any)
		if !ok {
			t.Fatalf("events/poll: %v", m)
		}
		return r
	}
	start, _ := poll(3, "null")["cursor"].(string)
	parts := strings.Split(start, ":")
	if len(parts) != 3 || parts[0] != "s1" || parts[1] == "0" || parts[2] != "1" {
		t.Fatalf("the cursor %q, want s1:<the inbox's creation time>:1", start)
	}
	send("after the cursor")
	r := poll(4, `"`+start+`"`)
	evs, _ := r["events"].([]any)
	if len(evs) != 1 || r["truncated"] != false || r["cursor"] != "s1:"+parts[1]+":2" {
		t.Fatalf("events/poll from %q: %v", start, r)
	}
	e := evs[0].(map[string]any)
	d := e["data"].(map[string]any)
	if want := "inbox-" + tAddr("alice").Flat() + ":" + parts[1] + ":2"; e["eventId"] != want {
		t.Fatalf("eventId %q, want %q", e["eventId"], want)
	}
	if d["number"] != float64(2) || d["from"] != "o.dev.bob" || d["body_quoted"] != "> after the cursor" {
		t.Fatalf("event data: %v", d)
	}
}

// An open events/stream ends, saying the mail is no longer available, when a newer serve of the same session takes the
// endpoint over: it does not go on reading for a session that no longer holds it.
func TestServeEventsStreamEndsWhenSuperseded(t *testing.T) {
	setTiming(t, time.Hour, 20*time.Second)
	old := endpoint.LeaseRefresh
	endpoint.LeaseRefresh = 100 * time.Millisecond
	t.Cleanup(func() { endpoint.LeaseRefresh = old })
	asSession(t)
	w := newWorld(t, "alice")
	first := startServeArgs(t, w.env["alice"], "serve", "--feature", "events")
	first.initialize(t)
	first.tools(t)
	first.send(t, `{"jsonrpc":"2.0","id":3,"method":"events/stream","params":{"name":"mail.received","cursor":null}}`)
	first.await(t, testWait, isMethod("notifications/events/active"))

	second := startServe(t, w.env["alice"])
	second.initialize(t)
	m := first.await(t, testWait, idIs(3))
	e, _ := m["error"].(map[string]any)
	if msg, _ := e["message"].(string); !strings.Contains(msg, "mail is no longer available to this session") {
		t.Fatalf("the stream's end: %v", m)
	}
}
