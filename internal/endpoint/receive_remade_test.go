package endpoint

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/bogworks/mash/internal/delivery"
	"github.com/bogworks/mash/internal/msgref"
	"github.com/bogworks/mash/internal/render"
)

// The stream and its consumer are deleted and made anew: the sequences start again, and the new mail with the number of
// a confirmed one is not acknowledged.
func TestReceiveStreamMadeAnew(t *testing.T) {
	setVar(t, &receiveWorking, time.Hour)
	setVar(t, &receiveRetry, 100*time.Millisecond)
	g := newRig(t, 0)
	p := g.hold()
	g.confirm(p, g.next(p, g.send("one")))
	ctx := context.Background()
	stream := taddr("a").InboxStream()
	st, err := g.js.Stream(ctx, stream)
	if err != nil {
		t.Fatal(err)
	}
	scfg, ccfg := st.CachedInfo().Config, g.info().Config
	var acks atomic.Int32
	tap := g.f.e.Conn(t, g.f.e.AdminCreds)
	if _, err := tap.Subscribe("$JS.ACK.>", func(m *nats.Msg) {
		if s := string(m.Data); s == "" || s == "+ACK" {
			acks.Add(1)
		}
	}); err != nil {
		t.Fatal(err)
	}
	if err := tap.Flush(); err != nil {
		t.Fatal(err)
	}
	if err := g.js.DeleteStream(ctx, stream); err != nil {
		t.Fatal(err)
	}
	if _, err := g.js.CreateStream(ctx, scfg); err != nil {
		t.Fatal(err)
	}
	g.createConsumer(ccfg)
	if seq := g.send("two"); seq != 1 {
		t.Fatalf("the new mail is #%d, want #1", seq)
	}
	m, err := p.r.Next(ctxFor(t, 10*time.Second))
	if m != nil {
		t.Fatalf("Next gave #%d", m.Mail.Seq)
	}
	if n := acks.Load(); n != 0 {
		t.Errorf("%d acknowledgements, want none", n)
	}
	wantLost(t, "Next", err)
	untilWithin(t, 10*time.Second, "the name lost", func() bool { return p.ep.leaseGone.Load() }, nil)
	g.wantNameFree()
	g.wantUnconfirmed(1)
	if err := tap.Flush(); err != nil {
		t.Fatal(err)
	}
	if n := acks.Load(); n != 0 {
		t.Errorf("%d acknowledgements, want none", n)
	}
}

// wantNameFree fails unless the server holds no entry for the name: given back, and not only marked as lost here.
func (g *rig) wantNameFree() {
	g.t.Helper()
	kv := putLeaseKV(g.t, g.f)
	untilWithin(g.t, 3*time.Second, "the name free on the server", func() bool { // much less than the entry lives
		_, err := kv.Get(context.Background(), tkey("a"))
		return errors.Is(err, jetstream.ErrKeyNotFound)
	}, nil)
}

// remadeMsg is a delivery of sequence seq stored at at.
type remadeMsg struct {
	jetstream.Msg
	seq        uint64
	at         time.Time
	acks, naks atomic.Int32
}

func (m *remadeMsg) Metadata() (*jetstream.MsgMetadata, error) {
	return &jetstream.MsgMetadata{Sequence: jetstream.SequencePair{Consumer: 1, Stream: m.seq}, Timestamp: m.at}, nil
}
func (m *remadeMsg) Ack() error { m.acks.Add(1); return nil }
func (m *remadeMsg) Nak() error { m.naks.Add(1); return nil }

// The pull loop saw nothing of the deletion: a delivery of a confirmed sequence with another store time ends it.
func TestReceiveOtherStoreTime(t *testing.T) {
	setVar(t, &receiveWorking, time.Hour)
	setVar(t, &receiveRetry, time.Hour)
	g := newRig(t, 0)
	p := g.hold()
	first := g.next(p, g.send("one"))
	g.confirm(p, first)
	m := &remadeMsg{seq: first.Mail.Seq, at: first.Mail.At.Add(time.Second)}
	if p.r.arrive(m) {
		t.Error("the delivery counts as open")
	}
	if a, n := m.acks.Load(), m.naks.Load(); a != 0 || n != 1 {
		t.Errorf("%d acks and %d naks, want 0 and 1", a, n)
	}
	_, err := p.r.Next(ctxFor(t, 10*time.Second))
	wantLost(t, "Next", err)
	untilWithin(t, 10*time.Second, "the name lost", func() bool { return p.ep.leaseGone.Load() }, nil)
	g.wantNameFree()
}

// The same reference stored at another time is another message.
func TestSeenSetOtherStoreTime(t *testing.T) {
	s := newSeenSet(time.Minute)
	at := time.Now()
	mail := func(key string, at time.Time) delivery.Pending {
		return delivery.Pending{Mail: render.Mail{Seq: 1, At: at}, Key: key, Ts: key}
	}
	s.Mark(mail("u\x00one", at))
	if other := mail("u\x00two", at.Add(time.Second)); s.dup(other) || s.shownSeq(other) {
		t.Error("another store time and nonce is taken for the mail shown")
	}
	if same := mail("u\x00one", at); !s.dup(same) || !s.shownSeq(same) {
		t.Error("the delivery shown is not known")
	}
	s.Forget(mail("u\x00one", at.Add(time.Hour))) // not the one shown: it stays
	ref := msgref.Ref{Seq: 1}
	if _, ok := s.seqs[ref]; !ok || s.m["u\x00one"].ref != ref || len(s.m["u\x00one"].tss) != 1 {
		t.Error("forget took a delivery that was not shown")
	}
}
