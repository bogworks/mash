package endpoint

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"
	"github.com/nats-io/nats.go/micro"

	"github.com/bogworks/mash/internal/sap"
	"github.com/bogworks/mash/internal/sapsdk"
	"github.com/bogworks/mash/internal/store"
)

func wantNameFree(t *testing.T, f *fixture, name string) {
	t.Helper()
	ent, err := putLeaseKV(t, f).Get(context.Background(), tkey(name))
	if err == nil {
		t.Fatalf("the name is still held: %s", ent.Value())
	}
	if !errors.Is(err, jetstream.ErrKeyNotFound) && !errors.Is(err, jetstream.ErrKeyDeleted) {
		t.Fatal(err)
	}
}

func wantHolds(t *testing.T, f *fixture, e *Endpoint) {
	t.Helper()
	if lv := readLease(t, putLeaseKV(t, f), e.key); lv.Instance != e.instance {
		t.Fatalf("the lease names %q, not this endpoint %q", lv.Instance, e.instance)
	}
}

func TestTakeNameHoldsTheNameAndCloseGivesItBack(t *testing.T) {
	f := newFixture(t, "a")
	e, err := OpenClient(context.Background(), f.cfg("a"))
	if err != nil {
		t.Fatal(err)
	}
	wantNameFree(t, f, "a")
	if err := e.TakeName(context.Background()); err != nil {
		t.Fatal(err)
	}
	wantHolds(t, f, e)
	_, err = Open(context.Background(), f.cfg("a"))
	var held *LeaseHeldError
	if !errors.As(err, &held) {
		t.Fatalf("open of a held name: %v", err)
	}
	e.Close()
	wantNameFree(t, f, "a")
	again, err := Open(context.Background(), f.cfg("a"))
	if err != nil {
		t.Fatalf("open after close: %v", err)
	}
	again.Close()
}

func TestTakeNameRefusedWhileHeldByAnother(t *testing.T) {
	f := newFixture(t, "a", "b")
	holder, err := Open(context.Background(), f.cfg("a"))
	if err != nil {
		t.Fatal(err)
	}
	e := f.client(t, "a")
	var held *LeaseHeldError
	if err := e.TakeName(context.Background()); !errors.As(err, &held) {
		t.Fatalf("TakeName of a held name: %v", err)
	}
	if e.leaseKV != nil {
		t.Fatal("the lease bucket is kept after a refusal")
	}
	if _, err := e.Send(context.Background(), tdot("b"), "still here", 0); err != nil {
		t.Fatalf("send after a refusal: %v", err)
	}
	holder.Close()
	if err := e.TakeName(context.Background()); err != nil {
		t.Fatalf("TakeName after the holder closed: %v", err)
	}
	wantHolds(t, f, e)
}

func TestTakeNameDirectoryRecordGone(t *testing.T) {
	f := newFixture(t, "a", "b")
	e := f.client(t, "a")
	js, _ := jetstream.New(f.e.Conn(t, f.e.AdminCreds))
	dir, _ := js.KeyValue(context.Background(), store.DirectoryBucket)
	afterLeaseHook = func() { _ = dir.Purge(context.Background(), tkey("a")) }
	t.Cleanup(func() { afterLeaseHook = nil })
	if err := e.TakeName(context.Background()); !errors.Is(err, ErrDeprovisioned) {
		t.Fatalf("TakeName with the record gone: %v, want ErrDeprovisioned", err)
	}
	wantNameFree(t, f, "a")
	if !e.nc.IsConnected() || e.leaseKV != nil {
		t.Fatalf("connected %v, lease bucket %v", e.nc.IsConnected(), e.leaseKV)
	}
}

// A context cancelled before the lease is taken, after its write is stored, or before the record is read again leaves
// the name free, and a later TakeName succeeds. A loss seen during such an attempt does not count against the next.
func TestTakeNameCancelled(t *testing.T) {
	for _, when := range []string{"before", "during the write", "after the write", "after the write and a loss"} {
		t.Run(when, func(t *testing.T) {
			f := newFixture(t, "a")
			e := f.client(t, "a")
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			js := e.js
			switch when {
			case "before":
				cancel()
			case "during the write":
				e.js = cancelAfterCreateJS{e.js, cancel}
			default:
				afterLeaseHook = func() {
					if when == "after the write and a loss" {
						e.loseOwn(&LeaseLostError{Key: e.key})
					}
					cancel()
				}
				t.Cleanup(func() { afterLeaseHook = nil })
			}
			if err := e.TakeName(ctx); !errors.Is(err, context.Canceled) {
				t.Fatalf("got %v, want context.Canceled", err)
			}
			wantNameFree(t, f, "a")
			if e.leaseKV != nil || !e.nc.IsConnected() {
				t.Fatalf("connected %v, lease bucket %v", e.nc.IsConnected(), e.leaseKV)
			}
			e.js, afterLeaseHook = js, nil
			if err := e.TakeName(context.Background()); err != nil {
				t.Fatalf("a later TakeName: %v", err)
			}
			wantHolds(t, f, e)
			if e.leaseGone.Load() || e.verdict() != verdictHeld {
				t.Fatal("the name taken now counts as lost")
			}
		})
	}
}

func TestTakeNameTwiceAndAfterALoss(t *testing.T) {
	f := newFixture(t, "a")
	e := f.client(t, "a")
	if err := e.TakeName(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := e.TakeName(context.Background()); err == nil || !strings.Contains(err.Error(), "already holds its name") {
		t.Fatalf("second TakeName: %v", err)
	}
	wantHolds(t, f, e)
	if e.verdict() != verdictHeld {
		t.Fatal("the held name no longer counts as held")
	}
	putLease(t, f, tkey("a"), leaseValue{Instance: "other", Host: "h", PID: "1", Since: "x"})
	e.loseOwn(&LeaseLostError{Key: e.key})
	if err := e.TakeName(context.Background()); err == nil || !strings.Contains(err.Error(), "was lost") || !strings.Contains(err.Error(), "opened again") {
		t.Fatalf("TakeName after a loss: %v", err)
	}
	if lv := readLease(t, putLeaseKV(t, f), tkey("a")); lv.Instance != "other" {
		t.Fatalf("lease %+v", lv)
	}
}

// Sends, directory reads and status reads run while TakeName fails and then succeeds (run with -race).
func TestTakeNameWhileSending(t *testing.T) {
	f := newFixture(t, "a", "b")
	e := f.client(t, "a")
	stop, done := make(chan struct{}), make(chan struct{})
	started := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; ; i++ {
			if _, err := e.Send(context.Background(), tdot("b"), "busy", 0); err != nil {
				t.Errorf("send: %v", err)
				return
			}
			_ = e.Who()
			_, _ = e.OwnLease(context.Background())
			_ = e.heartbeat()
			_ = e.HookState()
			e.RecordHookState()
			if _, err := e.Inbox(context.Background(), 5); err != nil {
				t.Errorf("inbox: %v", err)
				return
			}
			if i == 0 {
				close(started)
			}
			select {
			case <-stop:
				return
			default:
			}
		}
	}()
	select {
	case <-started:
	case <-done:
		t.FailNow()
	}
	for i := 0; i < 5; i++ {
		ctx, cancel := context.WithCancel(context.Background())
		afterLeaseHook = cancel
		if err := e.TakeName(ctx); !errors.Is(err, context.Canceled) {
			t.Errorf("attempt %d: %v", i, err)
		}
		afterLeaseHook = nil
	}
	if err := e.TakeName(context.Background()); err != nil {
		t.Error(err)
	}
	close(stop)
	<-done
}

func TestStartServiceAsShowsAnotherAgent(t *testing.T) {
	f := newFixture(t, "a", "b")
	nc := f.e.ConnAs(t, f.creds["b"], tkey("b"))
	sub, err := nc.SubscribeSync(mustSubj(taddr("a")).HB)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	a, err := Open(ctx, f.cfg("a"))
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	agent := Agent{Name: "other-agent", Description: "Another agent: " + a.Display()}
	if err := a.StartServiceAs(ctx, agent, func(PromptEvent) {}); err != nil {
		t.Fatal(err)
	}
	info := serviceInfo(t, f)
	md := info.Metadata
	if info.Description != agent.Description {
		t.Errorf("description %q", info.Description)
	}
	if md["agent"] != agent.Name {
		t.Errorf("metadata agent %q", md["agent"])
	}
	prompt := mustSubj(taddr("a")).Prompt
	if !sapsdk.VerifyIDSig(md["user_nkey"], md["account"], agent.Name, f.e.Owner, prompt, md["id_sig"]) {
		t.Errorf("id_sig does not verify for %s", agent.Name)
	}
	m, err := sub.NextMsg(3 * time.Second)
	if err != nil {
		t.Fatal("no heartbeat:", err)
	}
	st, err := nc.Request(mustSubj(taddr("a")).Status, nil, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	for what, data := range map[string][]byte{"heartbeat": m.Data, "status": st.Data} {
		var hb hbPayload
		if err := json.Unmarshal(data, &hb); err != nil {
			t.Fatal(err)
		}
		if hb.Agent != agent.Name {
			t.Errorf("%s agent %q", what, hb.Agent)
		}
	}
	b := f.client(t, "b")
	if err := b.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	online := false
	for _, p := range b.Who() {
		online = online || p.Record.Instance == "a" && p.Online
	}
	if !online {
		t.Errorf("who does not count it as online: %+v", b.Who())
	}
}

func serviceInfo(t *testing.T, f *fixture) micro.Info {
	t.Helper()
	m, err := f.e.ConnAs(t, f.creds["b"], tkey("b")).Request("$SRV.INFO.agents", nil, 15*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	var info micro.Info
	if err := json.Unmarshal(m.Data, &info); err != nil {
		t.Fatal(err)
	}
	return info
}

// StartService shows Claude Code, and so does the heartbeat of an endpoint without a service.
func TestStartServiceShowsClaudeCode(t *testing.T) {
	f := newFixture(t, "a", "b")
	var hb hbPayload
	if err := json.Unmarshal(f.client(t, "b").heartbeat(), &hb); err != nil || hb.Agent != sap.AgentName {
		t.Fatalf("heartbeat without a service: %q %v", hb.Agent, err)
	}
	a := f.serve(t, "a", noPrompt)
	info := serviceInfo(t, f)
	if info.Description != "Claude Code (mash): "+a.Display() || info.Metadata["agent"] != "claude-code" {
		t.Fatalf("service info %+v", info)
	}
	if err := json.Unmarshal(a.heartbeat(), &hb); err != nil || hb.Agent != "claude-code" {
		t.Fatalf("heartbeat: %q %v", hb.Agent, err)
	}
}

// TakeName gives no session identity, so it never takes a live holder's name over; TakeNameAs does for the holder's own
// session only. A failed call leaves no identity behind for the next.
func TestTakeNameAsTheSameSession(t *testing.T) {
	stubHolderGone(t, func(string, string) bool { return false })
	f := newFixture(t, "a")
	id := ours(t)
	first, err := OpenSession(context.Background(), f.cfg("a"), id)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(first.Close)
	e, err := OpenClient(context.Background(), f.cfg("a"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(e.Close)
	var held *LeaseHeldError
	other := id
	other.Session = "sess-2"
	if err := e.TakeNameAs(context.Background(), other); !errors.As(err, &held) || held.SameSession {
		t.Fatalf("TakeNameAs another session: %v", err)
	}
	if e.session != (SessionIdent{}) {
		t.Fatalf("the first refused call left the identity %+v", e.session)
	}
	if err := e.TakeName(context.Background()); !errors.As(err, &held) || held.SameSession {
		t.Fatalf("TakeName of this session's name: %v", err)
	}
	if e.session != (SessionIdent{}) {
		t.Fatalf("a failed call left the identity %+v", e.session)
	}
	needMachine(t) // the same session is known only on the same machine
	if err := e.TakeNameAs(context.Background(), id); err != nil {
		t.Fatal(err)
	}
	wantHolds(t, f, e)
}

// A program that gives no identity, or that finds a holder that gave none, never takes the name over, and neither does
// one whose parent cannot be read. The identities are fixed ones: the two have the same parent, as two programs under
// one session do, except where it is unknown.
func TestTakeNameNeverTakesFromALivingHolder(t *testing.T) {
	for _, session := range []string{"sess-1", ""} {
		id := SessionIdent{PPID: "4242", PStart: "1", Session: session}
		unknown := SessionIdent{Session: session} // what ParentSession gives when the parent cannot be read
		none := SessionIdent{}
		for _, tc := range []struct {
			name          string
			first, second *SessionIdent // nil: TakeName
		}{
			{"neither gives one", nil, nil},
			{"the holder gave one", &id, nil},
			{"the second gives one", nil, &id},
			{"the holder gave an empty one", &none, &id},
			{"neither could read its parent", &unknown, &unknown},
		} {
			t.Run(tc.name+", session "+session, func(t *testing.T) {
				f := newFixture(t, "a")
				take := func(e *Endpoint, who *SessionIdent) error {
					if who == nil {
						return e.TakeName(context.Background())
					}
					return e.TakeNameAs(context.Background(), *who)
				}
				first, second := f.client(t, "a"), f.client(t, "a")
				if err := take(first, tc.first); err != nil {
					t.Fatal(err)
				}
				var held *LeaseHeldError
				if err := take(second, tc.second); !errors.As(err, &held) || held.SameSession {
					t.Fatalf("the second: %v", err)
				}
				wantHolds(t, f, first)
			})
		}
	}
}

// endingKV ends the context once the server has answered the lease write.
type endingKV struct {
	jetstream.KeyValue
	end context.CancelFunc
}

func (k endingKV) Create(ctx context.Context, key string, v []byte, o ...jetstream.KVCreateOpt) (uint64, error) {
	defer k.end()
	return k.KeyValue.Create(ctx, key, v, o...)
}

// An endpoint that adopted the holder's instance is refused the name, so it cannot delete that lease as its own.
func TestTakeNameAfterAdoptLaunchInstance(t *testing.T) {
	for _, when := range []string{"live", "ended before", "ends during the write"} {
		t.Run(when, func(t *testing.T) {
			f := newFixture(t, "a")
			cfg := f.cfg("a")
			cfg.LaunchToken = "launch-1"
			holder, err := Open(context.Background(), cfg)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(holder.Close)
			e, err := OpenClient(context.Background(), cfg)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(e.Close)
			if err := e.AdoptLaunchInstance(context.Background()); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			switch when {
			case "ended before":
				cancel()
			case "ends during the write":
				e.js = wrapKVJS{e.js, func(kv jetstream.KeyValue) jetstream.KeyValue { return endingKV{kv, cancel} }}
			}
			err = e.TakeName(ctx)
			wantHolds(t, f, holder)
			if err == nil || !strings.Contains(err.Error(), "cannot take the name") {
				t.Fatalf("TakeName: %v", err)
			}
		})
	}
}

// The lease read at open is from before the name was taken or given back, and OwnLease does not answer with it.
func TestOwnLeaseAfterTakeNameAndDropName(t *testing.T) {
	f := newFixture(t, "a")
	open := func() *Endpoint {
		e, err := OpenClientWith(context.Background(), f.cfg("a"), ClientOptions{Lease: true})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(e.Close)
		return e
	}
	e := open() // reads that nobody holds the name
	if err := e.TakeName(context.Background()); err != nil {
		t.Fatal(err)
	}
	if info, ok := e.OwnLease(context.Background()); !ok || !info.Ours {
		t.Errorf("after TakeName: %+v %v", info, ok)
	}
	e.DropName()
	holder, err := Open(context.Background(), f.cfg("a"))
	if err != nil {
		t.Fatal(err)
	}
	e = open() // reads the holder's lease
	holder.Close()
	if err := e.TakeName(context.Background()); err != nil {
		t.Fatal(err)
	}
	e.DropName()
	if info, ok := e.OwnLease(context.Background()); ok {
		t.Fatalf("after DropName: %+v", info)
	}
}
