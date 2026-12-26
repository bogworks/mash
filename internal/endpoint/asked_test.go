package endpoint

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/bogworks/mash/internal/kind"
	"github.com/bogworks/mash/internal/render"
	"github.com/bogworks/mash/internal/sap"
	"github.com/bogworks/mash/internal/spool"
	"github.com/bogworks/mash/internal/store"
	"github.com/bogworks/mash/internal/testenv"
)

// askFixture is a hooked, idle session "a", a one-shot client of "a" sharing its state folder (as `mash send` does),
// and the endpoints "b" and "c".
func askFixture(t *testing.T) (f *fixture, serve *Endpoint, ev *events, sp spool.Spool, asker, b, c *Endpoint) {
	t.Helper()
	f = newFixture(t, "a", "b", "c")
	f.idle, f.state = 300*time.Millisecond, t.TempDir()
	serve, ev, sp = f.runSpooledHooked(t, "a")
	return f, serve, ev, sp, f.client(t, "a"), f.client(t, "b"), f.client(t, "c")
}

func sendKind(t *testing.T, from *Endpoint, to string, k kind.Kind, replyTo uint64) uint64 {
	t.Helper()
	seq, err := from.SendWith(context.Background(), tdot(to), "body", SendOptions{Kind: k, InReplyTo: replyTo})
	if err != nil {
		t.Fatal(err)
	}
	return seq
}

func quiet(t *testing.T, f *fixture, ev *events, why string) {
	t.Helper()
	time.Sleep(6 * f.idle) // past the idle wake and the first re-wake
	if got := ev.all(); len(got) != 0 {
		t.Fatalf("%s woke the session: %q", why, got)
	}
}

// A result wakes an idle session only when it answers a blocker, question or task the session's endpoint sent.
func TestAResultWakesTheOneWhoAsked(t *testing.T) {
	for _, asked := range kind.All {
		t.Run(string(asked), func(t *testing.T) {
			f, serve, ev, sp, asker, b, _ := askFixture(t)
			n := sendKind(t, asker, "b", asked, 0)
			sendKind(t, b, "a", kind.Result, n)
			until(t, "spooled", func() bool { return len(waiting(t, sp)) == 1 })
			if !asked.Wakes() {
				quiet(t, f, ev, "a result to a "+string(asked))
				return
			}
			ev.waitFor(t, 1, 5*time.Second)
			if n, _ := serve.waking.snapshot(); n != 1 {
				t.Fatalf("waking count %d, want 1", n)
			}
		})
	}
}

// The reply link is the sender's claim: a result wakes nobody on it alone, and an fyi never does.
func TestAnAnswerNobodyAskedForDoesNotWake(t *testing.T) {
	f, _, ev, sp, asker, b, c := askFixture(t)
	n := sendKind(t, asker, "b", kind.Task, 0)
	sendKind(t, b, "a", kind.FYI, n)      // the answer, but as fyi
	sendKind(t, b, "a", kind.Result, 0)   // no reply link
	sendKind(t, b, "a", kind.Result, n+1) // a number never asked
	sendKind(t, c, "a", kind.Result, n)   // the right number, from an endpoint that was not asked
	until(t, "spooled", func() bool { return len(waiting(t, sp)) == 4 })
	quiet(t, f, ev, "mail that answers nothing")
}

// The answer can arrive before the asker has written its note: the wake is decided after the idle wait, not on arrival.
func TestAnAnswerThatOvertakesTheNoteWakes(t *testing.T) {
	f, serve, ev, sp, asker, b, _ := askFixture(t)
	n := sendKind(t, asker, "b", kind.Task, 0)
	name, _ := askedName(tkey("b"), n)
	note := filepath.Join(serve.askedFolder(), name)
	if err := os.Remove(note); err != nil {
		t.Fatal(err)
	}
	sendKind(t, b, "a", kind.Result, n)
	until(t, "spooled", func() bool { return len(waiting(t, sp)) == 1 })
	quiet(t, f, ev, "a result with no note")
	if n, _ := serve.waking.snapshot(); n != 0 {
		t.Fatalf("waking count %d before the note, want 0", n)
	}
	asker.noteAsked(tkey("b"), n, kind.Task)
	ev.waitFor(t, 1, 5*time.Second)
	if n, _ := serve.waking.snapshot(); n != 1 {
		t.Fatalf("waking count %d after the note, want 1", n)
	}
}

// A held answer keeps waking when its note is cleaned away meanwhile, as the lease keeps counting it.
func TestAHeldAnswerWakesAgainWithoutItsNote(t *testing.T) {
	_, serve, ev, _, asker, b, _ := askFixture(t)
	n := sendKind(t, asker, "b", kind.Task, 0)
	sendKind(t, b, "a", kind.Result, n)
	ev.waitFor(t, 1, 5*time.Second)
	name, _ := askedName(tkey("b"), n)
	if err := os.Remove(filepath.Join(serve.askedFolder(), name)); err != nil {
		t.Fatal(err)
	}
	ev.waitFor(t, 2, 5*time.Second) // the re-wake: no hook has shown the mail
	if n, _ := serve.waking.snapshot(); n != 1 {
		t.Fatalf("waking count %d, want 1", n)
	}
}

// A slow disk holds up neither the lease refresh nor a second cleaning, which does not start.
func TestCleaningNotesDoesNotHoldUpTheLease(t *testing.T) {
	f := newFixture(t, "a")
	f.state = t.TempDir()
	e := f.client(t, "a")
	runs, release, was := make(chan struct{}, 2), make(chan struct{}), askedReadDir
	askedReadDir = func(string) ([]os.DirEntry, error) { runs <- struct{}{}; <-release; return nil, os.ErrNotExist }
	idle := func() bool { return !e.askedPruning.Load() }
	t.Cleanup(func() { until(t, "the cleaning to end", idle); askedReadDir = was })
	returned := make(chan struct{})
	go func() {
		defer close(returned)
		e.startPruneAsked(time.Now())
		e.startPruneAsked(time.Now().Add(2 * askedPruneEvery)) // due again, while the first still runs
	}()
	select {
	case <-returned:
	case <-time.After(5 * time.Second):
		t.Error("the caller waits for the cleaning")
	}
	<-runs
	select {
	case <-runs:
		t.Error("two cleanings ran at once")
	case <-time.After(200 * time.Millisecond):
	}
	close(release)
}

// What was asked is known after a restart: the session that asked is gone, the next one is woken.
func TestAnAnswerAfterARestartWakes(t *testing.T) {
	f := newFixture(t, "a", "b")
	f.idle, f.state = 300*time.Millisecond, t.TempDir()
	first := f.client(t, "a")
	n := sendKind(t, first, "b", kind.Question, 0)
	first.Close()
	_, ev, _ := f.runSpooledHooked(t, "a")
	sendKind(t, f.client(t, "b"), "a", kind.Result, n)
	ev.waitFor(t, 1, 5*time.Second)
}

// Without a state folder, and when the note cannot be written, the send still succeeds.
func TestASendWithoutANoteStillSends(t *testing.T) {
	f := newFixture(t, "a", "b")
	sendKind(t, f.client(t, "a"), "b", kind.Task, 0)
	f.state = filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(f.state, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	sendKind(t, f.client(t, "a"), "b", kind.Task, 0)
}

func TestAskedNotesArePrivateAndCleanedByAge(t *testing.T) {
	f, serve, _, _, asker, _, _ := askFixture(t)
	old, fresh := sendKind(t, asker, "b", kind.Task, 0), sendKind(t, asker, "b", kind.Task, 0)
	dir := serve.askedFolder()
	path := func(seq uint64) string { n, _ := askedName(tkey("b"), seq); return filepath.Join(dir, n) }
	for p, want := range map[string]os.FileMode{dir: 0o700, path(old): 0o600} {
		if fi, err := os.Stat(p); err != nil || fi.Mode().Perm() != want {
			t.Fatalf("%s: %v %v, want mode %o", p, fi, err, want)
		}
	}
	others := []string{"notes.txt", tkey("b") + "@07", tkey("b") + "@0", "b@7", tkey("b") + "@x"}
	long := time.Now().Add(-store.InboxMaxAge - time.Hour)
	for _, n := range others {
		if err := os.WriteFile(filepath.Join(dir, n), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, p := range append([]string{path(old)}, func() (ps []string) {
		for _, n := range others {
			ps = append(ps, filepath.Join(dir, n))
		}
		return ps
	}()...) {
		if err := os.Chtimes(p, long, long); err != nil {
			t.Fatal(err)
		}
	}
	e := &Endpoint{cfg: f.cfg("a")}
	e.pruneAsked(time.Now())
	if _, err := os.Stat(path(old)); !os.IsNotExist(err) {
		t.Fatalf("the old note is still there: %v", err)
	}
	for _, p := range append([]string{path(fresh)}, others...) {
		if !filepath.IsAbs(p) {
			p = filepath.Join(dir, p)
		}
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("removed: %v", err)
		}
	}
}

// A recipient made again numbers its mail from 1, so a new ask can meet an old note: the note is then as old as the ask.
func TestAskingAgainRenewsTheNote(t *testing.T) {
	f := &fixture{e: &testenv.Env{Owner: taddr("a").Owner}, state: t.TempDir()}
	e := &Endpoint{cfg: f.cfg("a")}
	e.noteAsked(tkey("b"), 7, kind.Task)
	name, _ := askedName(tkey("b"), 7)
	note := filepath.Join(e.askedFolder(), name)
	long := time.Now().Add(-store.InboxMaxAge - time.Hour)
	if err := os.Chtimes(note, long, long); err != nil {
		t.Fatal(err)
	}
	e.noteAsked(tkey("b"), 7, kind.Task)
	e.pruneAsked(time.Now())
	if _, err := os.Stat(note); err != nil {
		t.Fatalf("the renewed note was cleaned away: %v", err)
	}
}

// Only a verified sender's answer counts: a replayed or unproven one names the note as well.
func TestOnlyAVerifiedResultAnswers(t *testing.T) {
	f := &fixture{e: &testenv.Env{Owner: taddr("a").Owner}, state: t.TempDir()}
	e := &Endpoint{cfg: f.cfg("a")}
	e.noteAsked(tkey("b"), 7, kind.Task)
	for trust, want := range map[sap.Trust]bool{sap.TrustVerified: true, sap.TrustStale: false, sap.TrustUnknownSigner: false, sap.TrustAbsent: false} {
		if got := e.answersAsk(render.Mail{From: tkey("b"), Trust: trust, Kind: kind.Result, ReplyTo: 7}); got != want {
			t.Errorf("%s: answers %v, want %v", trust, got, want)
		}
	}
}

func TestAskedNameIsBuiltFromAnAddressOnly(t *testing.T) {
	for _, key := range []string{"", "b", "../../x", "a_b", "a_b_c/d", "a_b_c@1"} {
		if n, ok := askedName(key, 1); ok {
			t.Errorf("askedName(%q) = %q", key, n)
		}
	}
	if _, ok := askedName(sap.KeyOf("acme.demo.bob"), 0); ok {
		t.Error("a note for message 0")
	}
}
