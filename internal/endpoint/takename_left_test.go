package endpoint

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/bogworks/mash/internal/admin"
	"github.com/bogworks/mash/internal/store"
)

// lostReplyKV stores the first Create and loses its reply, as a write that times out under a live context does.
type lostReplyKV struct {
	jetstream.KeyValue
	lost *bool
}

func (k lostReplyKV) Create(ctx context.Context, key string, val []byte, o ...jetstream.KVCreateOpt) (uint64, error) {
	rev, err := k.KeyValue.Create(ctx, key, val, o...)
	if err == nil && !*k.lost {
		*k.lost = true
		return 0, context.DeadlineExceeded
	}
	return rev, err
}

type countedKV struct {
	jetstream.KeyValue
	gets *int
}

func (k countedKV) Get(ctx context.Context, key string) (jetstream.KeyValueEntry, error) {
	*k.gets++
	return k.KeyValue.Get(ctx, key)
}

type wrapKVJS struct {
	jetstream.JetStream
	wrap func(jetstream.KeyValue) jetstream.KeyValue
}

func (j wrapKVJS) KeyValue(ctx context.Context, bucket string) (jetstream.KeyValue, error) {
	kv, err := j.JetStream.KeyValue(ctx, bucket)
	if err != nil {
		return nil, err
	}
	return j.wrap(kv), nil
}

func TestTakeNameAfterALostWriteReply(t *testing.T) {
	f := newFixture(t, "a")
	e := f.client(t, "a")
	lost := false
	e.js = wrapKVJS{e.js, func(kv jetstream.KeyValue) jetstream.KeyValue { return lostReplyKV{kv, &lost} }}
	if err := e.TakeName(context.Background()); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("got %v, want the lost reply", err)
	}
	wantNameFree(t, f, "a")
	if err := e.TakeName(context.Background()); err != nil {
		t.Fatalf("a later TakeName: %v", err)
	}
	wantHolds(t, f, e)
}

// A write the server does not permit was not stored: the lease is not read to look for it.
func TestTakeNameNotPermittedReadsNoLease(t *testing.T) {
	f := newFixture(t)
	p := admin.Permissions(taddr("a"))
	p.Pub.Deny = append(p.Pub.Deny, "$KV."+store.LeaseBucket+".>")
	c, u := f.e.MintRaw(t, "a", *p)
	if _, err := f.adm.Provision(context.Background(), taddr("a"), u, f.e.Account, "", admin.Meta{}); err != nil {
		t.Fatal(err)
	}
	f.creds["a"], f.users["a"] = c, u
	e := f.client(t, "a")
	gets := 0
	e.js = wrapKVJS{e.js, func(kv jetstream.KeyValue) jetstream.KeyValue { return countedKV{kv, &gets} }}
	if err := e.TakeName(context.Background()); err == nil {
		t.Fatal("TakeName without the permission to write the lease")
	}
	if gets != 0 {
		t.Fatalf("the lease was read %d times", gets)
	}
}

// hole is a proxy that, while dark, passes nothing either way and keeps the connections up, so that nothing waits in the
// client to be sent later. restore ends those connections: the client then connects anew.
type hole struct {
	url   string
	mu    sync.Mutex
	dark  bool
	conns []net.Conn
}

func newHole(t *testing.T, url string) *hole {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	h := &hole{url: "nats://" + ln.Addr().String()}
	t.Cleanup(func() { _ = ln.Close(); h.restore() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			s, err := net.Dial("tcp", strings.TrimPrefix(url, "nats://"))
			if err != nil {
				_ = c.Close()
				continue
			}
			h.mu.Lock()
			h.conns = append(h.conns, c, s)
			h.mu.Unlock()
			pipe := func(dst, src net.Conn) {
				buf := make([]byte, 64<<10)
				for {
					n, err := src.Read(buf)
					h.mu.Lock()
					dark := h.dark
					h.mu.Unlock()
					if !dark {
						if _, werr := dst.Write(buf[:n]); werr != nil {
							break
						}
					}
					if err != nil {
						break
					}
				}
				_, _ = dst.Close(), src.Close()
			}
			go pipe(s, c)
			go pipe(c, s)
		}
	}()
	return h
}

func (h *hole) cut() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.dark = true
}

func (h *hole) restore() {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, c := range h.conns {
		_ = c.Close()
	}
	h.conns, h.dark = nil, false
}

// The connection is cut after the lease is taken: the directory cannot be read and the release fails too. Once it is
// back the endpoint takes its own lease at once, and only its own.
func TestTakeNameAfterAReleaseThatFailed(t *testing.T) {
	old := releaseTimeout
	releaseTimeout = 300 * time.Millisecond
	t.Cleanup(func() { releaseTimeout = old })
	for _, meanwhile := range []string{"nothing", "another holds it", "deprovisioned"} {
		t.Run(meanwhile, func(t *testing.T) {
			f := newFixture(t, "a")
			h := newHole(t, f.e.URL)
			cfg := f.cfg("a")
			cfg.URL = h.url
			e, err := OpenClient(context.Background(), cfg)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(e.Close)
			var said bytes.Buffer
			e.log = log.New(io.Writer(&said), "", 0)
			afterLeaseHook = h.cut
			t.Cleanup(func() { afterLeaseHook = nil })
			if err := e.TakeName(context.Background()); err == nil {
				t.Fatal("TakeName over a cut connection")
			}
			afterLeaseHook = nil
			wantHolds(t, f, e) // the release did not reach the server
			other := leaseValue{Instance: "other", Host: "h", PID: "1", Since: "x", Deprovisioned: meanwhile == "deprovisioned"}
			if meanwhile != "nothing" {
				putLease(t, f, tkey("a"), other)
			}
			was := e.nc.Stats().Reconnects
			h.restore()
			for end := time.Now().Add(30 * time.Second); e.nc.Status() != nats.CONNECTED || e.nc.Stats().Reconnects == was; time.Sleep(20 * time.Millisecond) {
				if time.Now().After(end) {
					t.Fatal("no reconnect")
				}
			}
			said.Reset()
			err = e.TakeName(context.Background())
			var held *LeaseHeldError
			switch meanwhile {
			case "nothing":
				if err != nil {
					t.Fatalf("TakeName once the connection is back: %v", err)
				}
				wantHolds(t, f, e)
				if e.TakeoverPending() || strings.Contains(said.String(), "took ") {
					t.Fatalf("its own lease counted as a takeover: grace %v, log %q", e.TakeoverPending(), said.String())
				}
				return
			case "another holds it":
				if !errors.As(err, &held) {
					t.Fatalf("TakeName of a name another holds: %v", err)
				}
			default:
				if !errors.Is(err, ErrDeprovisioned) {
					t.Fatalf("TakeName of a fenced name: %v", err)
				}
			}
			if lv := readLease(t, putLeaseKV(t, f), tkey("a")); lv != other {
				t.Fatalf("lease %+v", lv)
			}
		})
	}
}

// stuckRefreshKV holds the first refresh up in a log line and then answers that the revision is stale, so that the
// refresh goes on to read the lease.
type stuckRefreshKV struct {
	jetstream.KeyValue
	log   *log.Logger
	stuck *bool // only the refresh goroutine uses it
}

func (k stuckRefreshKV) Update(ctx context.Context, key string, val []byte, rev uint64) (uint64, error) {
	if *k.stuck {
		return k.KeyValue.Update(ctx, key, val, rev)
	}
	*k.stuck = true
	k.log.Print("refreshing")
	return 0, &jetstream.APIError{ErrorCode: jetstream.JSErrCodeStreamWrongLastSequence}
}

// A refresh that outlives DropName keeps the bucket its lease was taken with.
func TestDropNameWithTheRefreshStuckInALogLine(t *testing.T) {
	old := LeaseRefresh
	LeaseRefresh = 50 * time.Millisecond
	t.Cleanup(func() { LeaseRefresh = old })
	f := newFixture(t, "a")
	e := f.client(t, "a")
	w := &stuckWriter{wrote: make(chan struct{}), letGo: make(chan struct{})}
	e.log = log.New(w, "", 0)
	js, stuck := e.js, false
	e.js = wrapKVJS{js, func(kv jetstream.KeyValue) jetstream.KeyValue { return stuckRefreshKV{kv, e.log, &stuck} }}
	if err := e.TakeName(context.Background()); err != nil {
		t.Fatal(err)
	}
	done := e.leaseDone
	select {
	case <-w.wrote:
	case <-time.After(30 * time.Second):
		close(w.letGo)
		t.Fatal("no refresh")
	}
	e.DropName()
	close(w.letGo)
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("the lease's goroutines did not end")
	}
	wantNameFree(t, f, "a")
	e.js, LeaseRefresh = js, old
	if err := e.TakeName(context.Background()); err != nil {
		t.Fatalf("the next TakeName: %v", err)
	}
	wantHolds(t, f, e)
}

// The endpoint's own leftover lease has its launch token: taking it back says nothing of a shared token.
func TestTakeNameOfItsOwnLeaseWarnsOfNoSharedToken(t *testing.T) {
	f := newFixture(t, "a")
	cfg := f.cfg("a")
	cfg.LaunchToken = "tok-1"
	e, err := OpenClient(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(e.Close)
	var said bytes.Buffer
	e.log = log.New(&said, "", 0)
	e.plainLog = e.log
	own := leaseValue{Instance: e.instance, Host: "h", PID: "1", Since: "x", LaunchToken: cfg.LaunchToken}
	putLease(t, f, tkey("a"), own)
	e.leaseMayBeStored = true // as a release that failed leaves it
	if err := e.TakeName(context.Background()); err != nil {
		t.Fatal(err)
	}
	if said.Len() != 0 {
		t.Errorf("taking back its own lease said %q", said.String())
	}
	e.DropName()
	said.Reset()
	other := own
	other.Instance = "other"
	putLease(t, f, tkey("a"), other)
	var held *LeaseHeldError
	if err := e.TakeName(context.Background()); !errors.As(err, &held) {
		t.Fatalf("TakeName of a name another holds: %v", err)
	}
	if !strings.Contains(said.String(), "MASH_LAUNCH_TOKEN is shared") {
		t.Errorf("a shared token was not warned of: %q", said.String())
	}
}
