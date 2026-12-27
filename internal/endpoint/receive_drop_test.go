package endpoint

import (
	"context"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// A copy whose drop cannot be noted is not confirmed and not handed out: it is tried again until it can be.
func TestReceiveDropNotNoted(t *testing.T) {
	for _, stuck := range []bool{false, true} {
		t.Run(map[bool]string{false: "tried again", true: "the log blocks"}[stuck], func(t *testing.T) {
			dropNotNoted(t, stuck)
		})
	}
}

func dropNotNoted(t *testing.T, stuck bool) {
	t.Helper()
	setVar(t, &unreadRetryMax, 2*time.Second)
	g := newRig(t, time.Second) // sent again soon, also while the log blocks
	cfg := g.f.cfg("a")
	cfg.URL, cfg.StateDir = g.line.url(), filepath.Join(t.TempDir(), "state")
	buf := &logBuf{}
	l := &stuckLog{free: make(chan struct{})}
	ep, err := OpenClientWith(context.Background(), cfg,
		ClientOptions{IgnoreAuthErrorAbort: true, Log: log.New(buf, "", 0)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(ep.Close)
	p := g.take(program{ep: ep, log: buf})
	release := sync.OnceFunc(func() { close(l.free) })
	t.Cleanup(release) // first of the cleanups
	dir, err := SpoolDir(cfg)
	if err != nil {
		t.Fatal(err)
	}
	// A file where the folder of the notes belongs.
	if err := os.MkdirAll(filepath.Dir(dir), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dir); err == nil {
		if err := os.Rename(dir, dir+".aside"); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(dir, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	subj := taddr("a").MailSubject()
	h, err := identity(t, g.f.creds["b"]).Sign(subj, []byte("twice"), tkey("b"), time.Now(), "")
	if err != nil {
		t.Fatal(err)
	}
	nc := g.f.e.ConnAs(t, g.f.creds["b"], tkey("b"))
	publishRaw(t, nc, subj, h.Encode(), "twice")
	publishRaw(t, nc, subj, h.Encode(), "twice")
	g.confirm(p, g.next(p, 1))
	if stuck {
		p.ep.log.SetOutput(l)
		l.blocked.Store(true)
	}
	g.nothing(p, 3*time.Second) // the copy is taken, and comes again
	if n, held := g.unconfirmed(), p.r.Held(); n != 1 || held != 0 {
		t.Fatalf("the server counts %d, the program holds %d; want the copy, not confirmed\nlog:\n%s", n, held, p.log)
	}
	if stuck {
		if l.stuck.Load() == 0 {
			t.Fatal("the line about the copy is not held")
		}
		release() // first: SetOutput waits for the write under way
		p.ep.log.SetOutput(buf)
	}
	untilWithin(t, 10*time.Second, "a second try", func() bool {
		return strings.Count(p.log.String(), "the drop could not be recorded") >= 2
	}, p.log.String)
	if n := strings.Count(p.log.String(), "dropped message 2 "); n > 8 {
		t.Fatalf("%d tries in a few seconds\nlog:\n%s", n, p.log)
	}
	// Fetch does not wait for the copy, and other mail comes through.
	seq := g.send("other")
	g.counted(seq)
	start := time.Now()
	got, err := p.r.Fetch(ctxFor(t, 30*time.Second), 10)
	if err != nil || len(got) != 1 || got[0].Mail.Seq != seq || time.Since(start) > 10*time.Second {
		t.Fatalf("Fetch: %d mails, %v after %s\nlog:\n%s", len(got), err, time.Since(start), p.log)
	}
	g.confirm(p, got[0])
	g.wantUnconfirmed(1)
	if err := os.Rename(dir, dir+".gone"); err != nil {
		t.Fatal(err)
	}
	g.wantUnconfirmed(0)
	g.nothing(p, time.Second)
	if b, err := os.ReadFile(filepath.Join(dir, droppedSeqsFile)); err != nil || !strings.Contains(string(b), "\n2\n") {
		t.Fatalf("the drop is not noted: %q, %v", b, err)
	}
	p.r.mu.Lock()
	defer p.r.mu.Unlock()
	if p.r.open != 0 || len(p.r.aside) != 0 {
		t.Fatalf("open %d, aside %v", p.r.open, p.r.aside)
	}
}
