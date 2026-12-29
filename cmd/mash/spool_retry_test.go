package main

import (
	"strings"
	"testing"
	"time"

	"github.com/bogworks/mash/internal/delivery"
)

// Through serve, MASH_SPOOL_FROM_START=1 with the server away while the spool is bound: the mail taken meanwhile is held
// unacked, and once the server is back the background retry binds the spool, the held mail is spooled, the session is
// woken, and a hook shows it once, in order.
func TestServeSpoolFromStartBindsWhenTheServerComesBack(t *testing.T) {
	t.Parallel()
	w := newWorld(t, "a", "b")
	w.env["a"]["MASH_SPOOL_FROM_START"] = "1"
	s := startServe(t, w.env["a"])
	// The endpoint is open once initialize is answered; the spool is bound only after notifications/initialized.
	s.send(t, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}`)
	s.await(t, testWait, idIs(1))
	w.e.Shutdown()
	s.send(t, `{"jsonrpc":"2.0","method":"notifications/initialized"}`)
	const held = "mail is held in the inbox, unacked (MASH_SPOOL_FROM_START)"
	eventually(t, testWait, "the bind fails", func() bool { return strings.Contains(s.stderr(), held) })
	w.e.Restart(t)
	for _, body := range []string{"first held", "second held"} {
		if out, code := w.cli(t, "b", "send", tTo("a"), body); code != 0 {
			t.Fatalf("send: %d %s", code, out)
		}
	}
	sp := spoolOf(w.env["a"])
	// Held mail was nak'd with SpoolFullDelay, so it can take that long to come again after the bind.
	eventually(t, delivery.SpoolFullDelay+testWait, "the held mail is spooled", func() bool { e, _ := sp.Waiting(); return len(e) == 2 })
	if n := unreadOf(t, w, "a"); n != 2 {
		t.Fatalf("unread %d, want 2: spooled, not yet shown", n)
	}
	s.await(t, testWait, func(m map[string]any) bool { return isChannel(m) && strings.Contains(content(m), "from o.dev.b") })
	if status := resultText(s.call(t, 3, "status", `{}`)); !strings.Contains(status, "ready") || strings.Contains(status, "not ready") {
		t.Fatalf("status %q, want ready", status)
	}
	got := runHook(t, w.env["a"], "UserPromptSubmit")
	first, second := strings.Index(got, "> first held"), strings.Index(got, "> second held")
	if first < 0 || second < first || strings.Count(got, "> first held") != 1 || strings.Count(got, "> second held") != 1 {
		t.Fatalf("hook context, want each held message once, in order:\n%s", got)
	}
	eventually(t, shownAckBound, "serve acks what the hook showed", func() bool { return unreadOf(t, w, "a") == 0 })
	time.Sleep(time.Second)
	if again := runHook(t, w.env["a"], "UserPromptSubmit"); strings.Contains(again, "held") {
		t.Fatalf("shown again:\n%s", again)
	}
}
