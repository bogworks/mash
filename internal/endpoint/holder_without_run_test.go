package endpoint

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/bogworks/mash/internal/store"
)

func TestDropNameThenTakeName(t *testing.T) {
	f := newFixture(t, "a", "b")
	e := f.client(t, "a")
	ctx := context.Background()
	for range 2 {
		if err := e.TakeName(ctx); err != nil {
			t.Fatal(err)
		}
		wantHolds(t, f, e)
		if err := e.StartServiceAs(ctx, Agent{Name: "other-agent", Description: "d"}, nil); err != nil {
			t.Fatal(err)
		}
		serviceInfo(t, f)
		e.DropName()
		wantNameFree(t, f, "a")
		if !e.nc.IsConnected() || e.leaseKV != nil {
			t.Fatalf("connected %v, lease bucket %v", e.nc.IsConnected(), e.leaseKV)
		}
		if _, err := f.e.ConnAs(t, f.creds["b"], tkey("b")).Request("$SRV.INFO.agents", nil, time.Second); err == nil {
			t.Fatal("the service still answers")
		}
	}
}

func TestPromptRefusedWithoutAHandler(t *testing.T) {
	f := newFixture(t, "a", "b")
	a := f.client(t, "a")
	ctx := context.Background()
	if err := a.TakeName(ctx); err != nil {
		t.Fatal(err)
	}
	if err := a.LoadDirectory(ctx); err != nil {
		t.Fatal(err)
	}
	if err := a.StartServiceAs(ctx, Agent{Name: "other-agent", Description: "d"}, nil); err != nil {
		t.Fatal(err)
	}
	b := f.client(t, "b")
	inbox := secretInbox(b.nc)
	sub, err := b.nc.SubscribeSync(inbox)
	if err != nil {
		t.Fatal(err)
	}
	m, err := promptMsg(b.sid, b.key, mustSubj(taddr("a")).Prompt, inbox, "hello")
	if err != nil {
		t.Fatal(err)
	}
	if err := b.nc.PublishMsg(m); err != nil {
		t.Fatal(err)
	}
	// The first reply is the refusal: no ack comes before it.
	r, err := sub.NextMsg(10 * time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if code, desc := r.Header.Get("Nats-Service-Error-Code"), r.Header.Get("Nats-Service-Error"); code != "503" ||
		desc != "this program takes no prompts" || len(r.Data) != 0 {
		t.Fatalf("first reply %q %q %q", code, desc, r.Data)
	}
	if r, err = sub.NextMsg(10 * time.Second); err != nil || len(r.Data) != 0 || len(r.Header) != 0 {
		t.Fatalf("terminator: %v %v", r, err)
	}
}

func TestKeepNameEnds(t *testing.T) {
	f := newFixture(t, "a")
	e := f.client(t, "a")
	keep := func(ctx context.Context) <-chan error {
		if err := e.TakeName(context.Background()); err != nil {
			t.Fatal(err)
		}
		out := make(chan error, 1)
		go func() { out <- e.KeepName(ctx) }()
		return out
	}
	ended := func(out <-chan error) error {
		select {
		case err := <-out:
			return err
		case <-time.After(10 * time.Second):
			t.Fatal("KeepName did not end")
			return nil
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	out := keep(ctx)
	cancel()
	if err := ended(out); err != nil {
		t.Fatalf("with ctx: %v", err)
	}
	e.DropName()

	out = keep(context.Background())
	e.loseOwn(&LeaseLostError{Key: e.key})
	var lost *LeaseLostError
	if err := ended(out); !errors.As(err, &lost) {
		t.Fatalf("with a loss: %v", err)
	}
}

// heldLease holds the first read of the lease that shows another holder: the read is made, and its answer is kept back
// until release is closed.
type heldLease struct {
	jetstream.KeyValue
	held         atomic.Bool
	hit, release chan struct{}
}

func (h *heldLease) Get(ctx context.Context, key string) (jetstream.KeyValueEntry, error) {
	cur, err := h.KeyValue.Get(ctx, key)
	var lv leaseValue
	if err == nil && json.Unmarshal(cur.Value(), &lv) == nil && lv.Instance == "other" &&
		h.held.CompareAndSwap(false, true) {
		close(h.hit)
		<-h.release
	}
	return cur, err
}

// A goroutine of a lease that was given up, which read another holder before that, does not lose the next lease.
func TestLateLossAfterDropName(t *testing.T) {
	old := LeaseWatchEvery
	LeaseWatchEvery = 50 * time.Millisecond
	t.Cleanup(func() { LeaseWatchEvery = old }) // after Close: registered before the endpoint
	f := newFixture(t, "a")
	e := f.client(t, "a")
	ctx := context.Background()
	bucket, err := e.js.KeyValue(ctx, store.LeaseBucket)
	if err != nil {
		t.Fatal(err)
	}
	read := &heldLease{KeyValue: bucket, hit: make(chan struct{}), release: make(chan struct{})}
	var once sync.Once
	release := func() { once.Do(func() { close(read.release) }) }
	t.Cleanup(release)
	e.hold = holdProbe{kv: read} // the bucket the first lease's goroutines read
	if err := e.TakeName(ctx); err != nil {
		t.Fatal(err)
	}
	first := e.leaseDone
	kv := putLease(t, f, tkey("a"), leaseValue{Instance: "other", Host: "h", PID: "1", Since: "x"})
	select {
	case <-read.hit:
	case <-time.After(10 * time.Second):
		t.Fatal("the other holder was not seen")
	}
	e.DropName()
	if err := kv.Delete(ctx, tkey("a")); err != nil {
		t.Fatal(err)
	}
	if err := e.TakeName(ctx); err != nil {
		t.Fatal(err)
	}
	keeping, stop := context.WithCancel(ctx)
	defer stop()
	kept := make(chan error, 1)
	go func() { kept <- e.KeepName(keeping) }()

	release()
	select {
	case <-first: // the first lease's goroutines have ended, so its loss was reported
	case <-time.After(10 * time.Second):
		t.Fatal("the first lease's goroutines did not end")
	}
	select {
	case err := <-kept:
		t.Fatalf("KeepName ended: %v", err)
	case <-time.After(200 * time.Millisecond):
	}
	if e.leaseGone.Load() {
		t.Fatal("the new lease counts as lost")
	}
	wantHolds(t, f, e)
	stop()
	if err := <-kept; err != nil {
		t.Fatal(err)
	}
}

// A lease goroutine that outlives DropName may still read the session identity, while DropName and TakeNameAs write it
// (run with -race). The reader here is bare: a real one mostly gets ordered after the writes by what the NATS client
// and encoding/json share, and then the race detector sees nothing.
func TestIdentityReadBesideDropNameAndTakeName(t *testing.T) {
	needMachine(t) // another machine's holder is not looked at for the identity
	f := newFixture(t, "a")
	e := f.client(t, "a")
	ctx := context.Background()
	if err := e.TakeName(ctx); err != nil {
		t.Fatal(err)
	}
	var stop atomic.Bool
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		lv := leaseValue{Instance: "other", Machine: ourMachine()}
		for !stop.Load() {
			e.sameSession(lv)
			time.Sleep(time.Millisecond)
		}
	}()
	defer func() { stop.Store(true); <-ended }()
	e.DropName()
	if err := e.TakeNameAs(ctx, SessionIdent{PPID: "4242", PStart: "1", Session: "next"}); err != nil {
		t.Fatal(err)
	}
}
