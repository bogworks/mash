package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/bogworks/mash/internal/delivery"
	"github.com/bogworks/mash/internal/store"
)

// Through serve, MASH_SPOOL_FROM_START=1 with a file where the spool folder goes: the mail taken meanwhile is held
// unacked, and once the file is gone the background retry binds the spool, the held mail is spooled, the session is
// woken, and a hook shows it once, in order. From then on the session is as if the first bind had worked: mail the spool
// will not take goes to the channel.
func TestServeSpoolFromStartBindsWhenTheFolderWorks(t *testing.T) {
	t.Parallel()
	w := newWorld(t, "a", "b")
	w.env["a"]["MASH_SPOOL_FROM_START"] = "1"
	sp := spoolOf(w.env["a"])
	if err := os.MkdirAll(filepath.Dir(sp.Dir), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sp.Dir, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	s := startServe(t, w.env["a"])
	s.initialize(t)
	const held = "mail is held in the inbox, unacked (MASH_SPOOL_FROM_START)"
	eventually(t, testWait, "the bind fails", func() bool { return strings.Contains(s.stderr(), held) })
	for _, body := range []string{"first held", "second held"} {
		if out, code := w.cli(t, "b", "send", tTo("a"), body); code != 0 {
			t.Fatalf("send: %d %s", code, out)
		}
	}
	js, err := jetstream.New(w.e.Conn(t, w.e.AdminCreds))
	if err != nil {
		t.Fatal(err)
	}
	c, err := js.Consumer(context.Background(), tAddr("a").InboxStream(), store.Consumer)
	if err != nil {
		t.Fatal(err)
	}
	eventually(t, testWait, "both are taken and held unacked", func() bool {
		i, err := c.Info(context.Background())
		return err == nil && i.NumAckPending == 2 && i.NumPending == 0
	})
	if err := os.Rename(sp.Dir, sp.Dir+".was"); err != nil {
		t.Fatal(err)
	}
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
	// A directory where the third message's file goes: the spool will not take it, root or not.
	if err := os.MkdirAll(filepath.Join(sp.Dir, "3.json", "x"), 0o700); err != nil {
		t.Fatal(err)
	}
	if out, code := w.cli(t, "b", "send", tTo("a"), "third by channel"); code != 0 {
		t.Fatalf("send: %d %s", code, out)
	}
	s.await(t, testWait, func(m map[string]any) bool { return isChannel(m) && strings.Contains(content(m), "third by channel") })
}

// A failed retry is told once per reason, the failure at start counting as the first; a temporary file's name is not a
// new reason.
func TestSpoolRetryReportTellsEachNewReasonOnce(t *testing.T) {
	t.Parallel()
	var out strings.Builder
	failed := spoolRetryReport(&out, errors.New("open /s/.stream-11: permission denied"))
	for _, reason := range []string{
		"open /s/.stream-22: permission denied",
		"nats: timeout",
		"nats: timeout",
		"open /s/.stream-33: permission denied",
	} {
		failed(errors.New(reason))
	}
	const tail = "; the retry failed (MASH_SPOOL_FROM_START): mail is still held in the inbox, unacked\n"
	want := "mash: spool: nats: timeout" + tail + "mash: spool: open /s/.stream-33: permission denied" + tail
	if out.String() != want {
		t.Fatalf("got:\n%swant:\n%s", out.String(), want)
	}
}
