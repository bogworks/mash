package endpoint

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"
)

// stuckNak is a delivery whose handing back is held.
type stuckNak struct {
	jetstream.Msg
	h *heldAt
}

func (m stuckNak) Nak() error { m.h.pass(); return nil }

// stuckGet holds the first read of the lease before it is made, so that it sees what is there afterwards.
type stuckGet struct {
	jetstream.KeyValue
	h *heldAt
}

func (s stuckGet) Get(ctx context.Context, key string) (jetstream.KeyValueEntry, error) {
	s.h.pass()
	return s.KeyValue.Get(ctx, key)
}

// heldAck is a delivery whose ack is held and then not sent; handed is closed when it is handed back.
type heldAck struct {
	jetstream.Msg
	h      *heldAt
	ended  *atomic.Bool
	handed chan struct{}
}

func (m heldAck) DoubleAck(context.Context) error {
	m.h.pass()
	m.ended.Store(true)
	return errors.New("not sent")
}

func (m heldAck) Nak() error { close(m.handed); return m.Msg.Nak() }

// giveUp hands the mail back only after the Confirm under way has ended.
func TestReceiveGiveUpAwaitsConfirm(t *testing.T) {
	setVar(t, &receiveWorking, time.Hour)
	setVar(t, &receiveRetry, time.Hour)
	setVar(t, &receiveTidy, time.Hour)
	setVar(t, &LeaseWatchEvery, time.Hour)
	g := newRig(t, 0)
	p := g.hold()
	m := g.next(p, g.send("one"))
	held := newHeldAt(t)
	msg := heldAck{h: held, ended: &atomic.Bool{}, handed: make(chan struct{})}
	p.r.mu.Lock()
	msg.Msg = m.en.msg
	m.en.msg = msg
	p.r.mu.Unlock()
	ctx := ctxFor(t, 10*time.Second)
	confirmed := held.start(t, func() error { return p.r.Confirm(ctx, m) })
	gaveUp := make(chan struct{})
	go func() {
		defer close(gaveUp)
		p.r.giveUp()
	}()
	select {
	case <-msg.handed:
		t.Fatal("handed back while the Confirm was under way")
	case <-time.After(300 * time.Millisecond): // nothing to wait for: it must not happen
	}
	held.release()
	select {
	case <-msg.handed:
	case <-time.After(10 * time.Second):
		t.Fatal("not handed back")
	}
	if !msg.ended.Load() {
		t.Fatal("handed back before the try ended")
	}
	<-gaveUp
	wantLost(t, "Confirm", <-confirmed)
}

// A giveUp that runs on after DropName, also after the name was taken again, leaves what is held then alone.
func TestReceiveGiveUpAfterDropName(t *testing.T) {
	setVar(t, &receiveWorking, time.Hour)
	setVar(t, &receiveRetry, time.Hour)
	setVar(t, &LeaseWatchEvery, time.Hour)
	setVar(t, &leaseCleanupTimeout, 30*time.Second) // the held read is made after the name was taken again
	for _, at := range []string{"in giveBack", "in the drop"} {
		for _, then := range []string{"dropped", "taken again"} {
			t.Run(at+"/"+then, func(t *testing.T) {
				g := newRig(t, 0)
				p := g.hold()
				g.confirm(p, g.next(p, g.send("one"))) // the pull loop runs: nothing else reads the lease now
				held := newHeldAt(t)
				if at == "in giveBack" {
					p.r.mu.Lock()
					p.r.list[99] = &receiveEntry{msg: stuckNak{h: held}}
					p.r.mu.Unlock()
				} else {
					p.ep.setLeaseKV(stuckGet{KeyValue: p.ep.leaseKV, h: held})
				}
				old := p.r
				lost := p.ep.leaseLost // DropName sets the field to nil
				gaveUp := held.start(t, func() error { old.giveUp(); return nil })
				within(t, receiveStopWait+5*time.Second, "DropName", p.ep.DropName)
				if then == "dropped" {
					held.release()
					<-gaveUp
					if p.ep.leaseGone.Load() {
						t.Error("the name that was given back counts as lost")
					}
					select {
					case err := <-lost:
						t.Errorf("reported: %v", err)
					default:
					}
					return
				}
				p = g.take(p)
				kv := putLeaseKV(t, g.f)
				held.release()
				<-gaveUp
				if lv := readLease(t, kv, tkey("a")); lv.Instance != p.ep.instance {
					t.Errorf("the new lease is held by %q", lv.Instance)
				}
				if p.ep.leaseGone.Load() {
					t.Error("the new lease is marked lost")
				}
				select {
				case err := <-p.ep.leaseLost:
					t.Errorf("reported: %v", err)
				default:
				}
				g.confirm(p, g.next(p, g.send("two")))
			})
		}
	}
}
