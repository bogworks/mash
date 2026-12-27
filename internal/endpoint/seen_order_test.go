package endpoint

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/bogworks/mash/internal/delivery"
	"github.com/bogworks/mash/internal/render"
	"github.com/bogworks/mash/internal/store"
)

// Mail does not always come in stream order: a mail that was not acknowledged is sent again after later ones.
func TestSeenSetReverseOrder(t *testing.T) {
	t0 := time.Unix(100000, 0)
	w := 2 * time.Minute
	ts := func(d time.Duration) string { return t0.Add(d).Format(time.RFC3339Nano) }
	// at is mail of one key: sequence seq, signed and stored d after t0.
	at := func(seq uint64, d time.Duration) delivery.Pending {
		return delivery.Pending{Key: "u\x00n", Ts: ts(d), Mail: render.Mail{Seq: seq, At: t0.Add(d)}}
	}
	later := at(9, 5*time.Minute)

	t.Run("beyond the window", func(t *testing.T) {
		s := newSeenSet(w)
		s.Mark(later)
		for _, d := range []time.Duration{0, 5*time.Minute - w} {
			if s.dup(at(5, d)) {
				t.Fatalf("mail stored %s before the one shown is a copy", 5*time.Minute-d)
			}
		}
	})
	t.Run("within the window", func(t *testing.T) {
		s := newSeenSet(w)
		s.Mark(later)
		if !s.dup(at(5, 5*time.Minute-w+time.Second)) {
			t.Fatal("inside the window it is a copy")
		}
	})
	t.Run("same signed timestamp", func(t *testing.T) {
		s := newSeenSet(w)
		s.Mark(later)
		p := at(5, 0)
		p.Ts = later.Ts
		if !s.dup(p) {
			t.Fatal("the same signed bytes are a copy at any distance")
		}
	})
	t.Run("near any delivery shown", func(t *testing.T) {
		s := newSeenSet(w)
		s.Mark(later)
		s.Mark(at(5, 0))
		for _, d := range []time.Duration{time.Minute, 4 * time.Minute, 6 * time.Minute} {
			if !s.dup(at(7, d)) {
				t.Fatalf("at %s: within the window of a delivery shown", d)
			}
		}
		if s.dup(at(7, 150*time.Second)) {
			t.Fatal("outside the window of both")
		}
		if en := s.m["u\x00n"]; en.ref != refOf(later.Mail) || !en.at.Equal(later.Mail.At) || len(en.tss) != 2 {
			t.Fatalf("an older mail moved the latest back: %+v", en)
		}
		if !s.shownSeq(at(5, 0)) || !s.shownSeq(later) {
			t.Fatal("both sequences are shown")
		}
	})
	for _, older := range []bool{true, false} {
		t.Run(fmt.Sprintf("forget, older %v", older), func(t *testing.T) {
			s := newSeenSet(w)
			s.Mark(later)
			s.Mark(at(5, 0))
			gone, kept := at(5, 0), later
			if !older {
				gone, kept = later, at(5, 0)
			}
			s.Forget(gone)
			if s.dup(gone) {
				t.Fatal("its redelivery is taken for a copy")
			}
			if !s.dup(kept) {
				t.Fatal("the other is forgotten too")
			}
			s.Forget(kept)
			if len(s.m) != 0 || len(s.seqs) != 0 {
				t.Fatalf("left: %v %v", s.m, s.seqs)
			}
		})
	}
	t.Run("forget leaves another's timestamp", func(t *testing.T) {
		s := newSeenSet(w)
		s.Mark(later)
		p := at(5, 0)
		p.Ts = later.Ts // a copy: never recorded
		s.Forget(p)
		if !s.dup(p) {
			t.Fatal("the timestamp of the mail shown is gone")
		}
	})
	t.Run("prune", func(t *testing.T) {
		fill := func(s *seenSet, d time.Duration) {
			for i := range 300 {
				s.Mark(delivery.Pending{Key: fmt.Sprint("k", i), Mail: render.Mail{Seq: uint64(100 + i), At: t0.Add(d)}})
			}
		}
		s := newSeenSet(w)
		s.Mark(later)
		s.Mark(at(5, -time.Hour)) // far older: prunes nothing
		if !s.dup(at(7, 5*time.Minute)) || !s.dup(at(7, -time.Hour)) {
			t.Fatal("an older mail pruned or was not recorded")
		}
		// After forget of the latest, an older mail does not take the remembered timestamps with it when pruned.
		s = newSeenSet(w)
		s.Mark(later)
		s.Mark(at(11, 7*time.Minute))
		s.Forget(at(11, 7*time.Minute))
		s.Mark(at(5, -time.Hour))
		fill(s, 6*time.Minute)
		p := at(7, 10*time.Minute)
		p.Ts = later.Ts
		if !s.dup(p) {
			t.Fatal("a copy of signed bytes shown is no longer known")
		}
		fill(s, 24*time.Hour)
		s.Mark(delivery.Pending{Key: "last", Mail: render.Mail{Seq: 1000, At: t0.Add(24 * time.Hour)}})
		if _, ok := s.m["u\x00n"]; ok {
			t.Fatal("an old entry is not pruned")
		}
	})
}

// delayed takes the oldest mail waiting on the server, as another puller, and has the server send it again after d.
func (g *rig) delayed(d time.Duration) {
	g.t.Helper()
	c, err := g.js.Consumer(context.Background(), taddr("a").InboxStream(), store.Consumer)
	if err != nil {
		g.t.Fatal(err)
	}
	m, err := c.Next()
	if err != nil {
		g.t.Fatal(err)
	}
	if err := m.NakWithDelay(d); err != nil {
		g.t.Fatal(err)
	}
}

// sendSigned publishes a mail signed by b now, under the nonce given.
func (g *rig) sendSigned(body, nonce string) {
	g.t.Helper()
	subj := taddr("a").MailSubject()
	h, err := identity(g.t, g.f.creds["b"]).Sign(subj, []byte(body), tkey("b"), time.Now(), nonce)
	if err != nil {
		g.t.Fatal(err)
	}
	publishRaw(g.t, g.f.e.ConnAs(g.t, g.f.creds["b"], tkey("b")), subj, h.Encode(), body)
}

// The later of two mails with one id is handed out first: the original, sent again by the server, is handed out too.
func TestReceiveOriginalAfterALaterResend(t *testing.T) {
	g := newRig(t, 0)
	g.sendSigned("original", "same-id")
	g.delayed(4 * time.Second)
	time.Sleep(1200 * time.Millisecond)
	g.sendSigned("re-send", "same-id")
	p := g.open(g.line.url())
	p.ep.duplicateWindow = time.Second
	p = g.take(p)
	for _, want := range []string{"re-send", "original"} {
		m, err := p.r.Next(ctxFor(t, 15*time.Second))
		if err != nil {
			t.Fatalf("waiting for the %s: %v (the server counts %d)", want, err, g.unconfirmed())
		}
		if got := string(m.Mail.Body); got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
		g.confirm(p, m)
	}
	g.wantUnconfirmed(0)
}
