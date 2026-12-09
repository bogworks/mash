package policyapply

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/nats-io/nkeys"

	"github.com/bogworks/mash/internal/admin"
	"github.com/bogworks/mash/internal/apply"
	"github.com/bogworks/mash/internal/listset"
	"github.com/bogworks/mash/internal/store"
)

// startJetStream runs an in-process JetStream server on a port it picks and returns its URL.
func startJetStream(t *testing.T) string {
	t.Helper()
	s, err := server.NewServer(&server.Options{Host: "127.0.0.1", Port: -1, JetStream: true, StoreDir: t.TempDir(), NoLog: true, NoSigs: true})
	if err != nil {
		t.Fatal(err)
	}
	go s.Start()
	if !s.ReadyForConnections(10 * time.Second) {
		t.Fatal("the JetStream server did not start")
	}
	t.Cleanup(func() { s.Shutdown(); s.WaitForShutdown() })
	return s.ClientURL()
}

func connectJS(t *testing.T, url string) *nats.Conn {
	t.Helper()
	nc, err := nats.Connect(url, nats.Timeout(15*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(nc.Close)
	return nc
}

// newJetStreamConn is a connection to a JetStream server of its own.
func newJetStreamConn(t *testing.T) *nats.Conn { return connectJS(t, startJetStream(t)) }

const kvOwner = "r1"

// kvBucket is the test bucket name, as an operator's pattern would give it.
var kvBucket = func() string {
	b, err := PolicyBucket("test_{owner}_policy", kvOwner)
	if err != nil {
		panic(err)
	}
	return b
}()

var kvAccount = func() string {
	kp, _ := nkeys.CreateAccount()
	pub, _ := kp.PublicKey()
	return pub
}()

// kvEnv is a server with the policy bucket made, as operations makes it.
type kvEnv struct {
	t   *testing.T
	url string
	kv  jetstream.KeyValue
}

func newKVEnv(t *testing.T) *kvEnv {
	t.Helper()
	url := startJetStream(t)
	js, err := jetstream.New(connectJS(t, url))
	if err != nil {
		t.Fatal(err)
	}
	kv, err := js.CreateKeyValue(context.Background(), jetstream.KeyValueConfig{Bucket: kvBucket, History: 8})
	if err != nil {
		t.Fatal(err)
	}
	return &kvEnv{t: t, url: url, kv: kv}
}

// ledger is a KVLedger on a connection of its own.
func (e *kvEnv) ledger(opts KVLedgerOptions) *KVLedger {
	e.t.Helper()
	js, err := jetstream.New(connectJS(e.t, e.url))
	if err != nil {
		e.t.Fatal(err)
	}
	opts.Bucket = kvBucket
	l, err := NewKVLedger(context.Background(), js, kvAccount, opts)
	if err != nil {
		e.t.Fatal(err)
	}
	return l
}

func testRecord(gen uint64) listset.Record {
	return listset.Record{Generation: gen, Received: listset.Digest{1}, Content: listset.Digest{2}, Signed: listset.Digest{3}}
}

func TestKVLedgerMissingBucket(t *testing.T) {
	js, err := jetstream.New(newJetStreamConn(t))
	if err != nil {
		t.Fatal(err)
	}
	_, err = NewKVLedger(context.Background(), js, kvAccount, KVLedgerOptions{Bucket: "nope"})
	if !errors.Is(err, ErrNoPolicyBucket) {
		t.Fatalf("err = %v", err)
	}
	if _, err := js.KeyValue(context.Background(), "nope"); err == nil {
		t.Error("the ledger created the bucket")
	}
}

func TestKVLedgerRecords(t *testing.T) {
	e := newKVEnv(t)
	l := e.ledger(KVLedgerOptions{})
	if rec, err := l.InForce(); err != nil || rec != (listset.Record{}) {
		t.Fatalf("empty: %+v %v", rec, err)
	}
	if err := l.CompareAndCommit(0, testRecord(1)); err != nil {
		t.Fatal(err)
	}
	if rec, err := l.InForce(); err != nil || rec != testRecord(1) {
		t.Fatalf("in force: %+v %v", rec, err)
	}
	if err := l.CompareAndCommit(0, testRecord(2)); !errors.Is(err, listset.ErrStaleBase) {
		t.Fatalf("stale commit: %v", err)
	}
	if err := l.SetPending(testRecord(2)); err != nil {
		t.Fatal(err)
	}
	if rec, ok, err := l.Pending(); err != nil || !ok || rec != testRecord(2) {
		t.Fatalf("pending: %+v %v %v", rec, ok, err)
	}
	if rec, _ := e.ledger(KVLedgerOptions{}).InForce(); rec != testRecord(1) {
		t.Errorf("another ledger reads %+v", rec)
	}
	if err := l.ClearPending(); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := l.Pending(); ok {
		t.Error("pending after clear")
	}
	if rec, _ := l.InForce(); rec != testRecord(1) {
		t.Errorf("clearing pending changed the record in force: %+v", rec)
	}
}

func TestKVLedgerUnknownSchemaRefused(t *testing.T) {
	e := newKVEnv(t)
	l := e.ledger(KVLedgerOptions{})
	if _, err := e.kv.Put(context.Background(), StatusKey(kvAccount), []byte(`{"schema":"mash.policy.status/9"}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := l.InForce(); !errors.Is(err, ErrUnknownSchema) {
		t.Errorf("InForce: %v", err)
	}
	if err := l.CompareAndCommit(0, testRecord(1)); !errors.Is(err, ErrUnknownSchema) {
		t.Errorf("commit: %v", err)
	}
	unlock, err := l.Lock(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	if err := l.WriteStatus(context.Background(), Status{}); !errors.Is(err, ErrUnknownSchema) {
		t.Errorf("status: %v", err)
	}
	if err := l.SetPending(testRecord(1)); !errors.Is(err, ErrUnknownSchema) {
		t.Errorf("pending: %v", err)
	}
}

func TestKVLedgerLeaseTakeoverAndWait(t *testing.T) {
	e := newKVEnv(t)
	ctx := context.Background()
	// An expired lease of a crashed holder is taken over.
	old, _ := json.Marshal(leaseValue{Holder: "crashed", ExpiresAt: time.Now().Add(-time.Hour).UTC().Format(time.RFC3339Nano)})
	if _, err := e.kv.Create(ctx, LeaseKey(kvAccount), old); err != nil {
		t.Fatal(err)
	}
	a, b := e.ledger(KVLedgerOptions{Holder: "a"}), e.ledger(KVLedgerOptions{Holder: "b", Poll: 20 * time.Millisecond})
	unlockA, err := a.Lock(ctx)
	if err != nil {
		t.Fatal(err)
	}
	entry, err := e.kv.Get(ctx, LeaseKey(kvAccount))
	if err != nil {
		t.Fatal(err)
	}
	var lv leaseValue
	if err := json.Unmarshal(entry.Value(), &lv); err != nil || lv.Holder != "a" {
		t.Fatalf("lease %s %v", entry.Value(), err)
	}
	// A live lease is waited for until ctx is done, and then is free again after the holder unlocks.
	short, cancel := context.WithTimeout(ctx, 150*time.Millisecond)
	defer cancel()
	if _, err := b.Lock(short); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Lock while held: %v", err)
	}
	got := make(chan error, 1)
	go func() {
		unlock, err := b.Lock(ctx)
		if err == nil {
			unlock()
		}
		got <- err
	}()
	time.Sleep(100 * time.Millisecond)
	unlockA()
	select {
	case err := <-got:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("b never got the lease after a unlocked")
	}
}

func TestKVLedgerLeaseRenewedAndLost(t *testing.T) {
	e := newKVEnv(t)
	ctx := context.Background()
	a := e.ledger(KVLedgerOptions{Holder: "a", LeaseTTL: 300 * time.Millisecond})
	b := e.ledger(KVLedgerOptions{Holder: "b", Poll: 20 * time.Millisecond})
	unlock, err := a.Lock(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	// Held for several TTLs: renewal keeps it, so b cannot take it and a can still commit.
	time.Sleep(1 * time.Second)
	short, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	if _, err := b.Lock(short); err == nil {
		t.Fatal("b took a lease that a renews")
	}
	// Another writer changes the lease: the next renewal loses the compare-and-set, and a commit is refused.
	entry, err := e.kv.Get(ctx, LeaseKey(kvAccount))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.kv.Update(ctx, LeaseKey(kvAccount), entry.Value(), entry.Revision()); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		a.mu.Lock()
		lost := a.lost
		a.mu.Unlock()
		if lost {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("renewal never noticed the lost lease")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err := a.CompareAndCommit(0, testRecord(1)); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("commit after loss: %v", err)
	}
	if rec, _ := a.InForce(); rec.Generation != 0 {
		t.Errorf("committed after the lease was lost: %+v", rec)
	}
}

// A commit is refused at once when the lease changed, without waiting for a renewal to notice.
func TestKVLedgerCommitChecksLease(t *testing.T) {
	e := newKVEnv(t)
	ctx := context.Background()
	a := e.ledger(KVLedgerOptions{Holder: "a"})
	unlock, err := a.Lock(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	if err := a.CompareAndCommit(0, testRecord(1)); err != nil {
		t.Fatalf("commit under the lease: %v", err)
	}
	entry, _ := e.kv.Get(ctx, LeaseKey(kvAccount))
	if _, err := e.kv.Update(ctx, LeaseKey(kvAccount), entry.Value(), entry.Revision()); err != nil {
		t.Fatal(err)
	}
	if err := a.CompareAndCommit(1, testRecord(2)); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("commit after the lease changed: %v", err)
	}
}

// pushWatch counts the pushes of a cluster and the most that ran at once.
type pushWatch struct {
	Cluster
	active, max, total atomic.Int32
}

func (p *pushWatch) Push(ctx context.Context, jwt string, expect []string) ([]apply.ServerAck, error) {
	n := p.active.Add(1)
	defer p.active.Add(-1)
	p.total.Add(1)
	for {
		m := p.max.Load()
		if n <= m || p.max.CompareAndSwap(m, n) {
			break
		}
	}
	time.Sleep(50 * time.Millisecond)
	return p.Cluster.Push(ctx, jwt, expect)
}

func TestKVLedgerConcurrentRunsSingleWinner(t *testing.T) {
	e := newKVEnv(t)
	w := newWorld(t)
	watch := &pushWatch{Cluster: w.cluster}
	ledgers := []*KVLedger{e.ledger(KVLedgerOptions{Poll: 10 * time.Millisecond}), e.ledger(KVLedgerOptions{Poll: 10 * time.Millisecond})}
	if err := ledgers[0].CompareAndCommitDetail(0, w.rec1(), InForceDetail{JWT: w.j1}); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i := range errs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			in := w.run(ledgers[i], set2(), "bytes-"+string(rune('a'+i)))
			in.Cluster = watch
			_, errs[i] = Run(context.Background(), in)
		}()
	}
	wg.Wait()
	var ok, stale int
	for _, err := range errs {
		switch {
		case err == nil:
			ok++
		case errors.Is(err, listset.ErrStaleBase), errors.Is(err, ErrPendingGeneration), errors.Is(err, ErrPreviousMismatch): // the loser saw the winner's generation in force
			stale++
		default:
			t.Errorf("unexpected error %v", err)
		}
	}
	if ok != 1 || stale != 1 {
		t.Fatalf("ok=%d stale=%d (%v)", ok, stale, errs)
	}
	if watch.max.Load() > 1 {
		t.Errorf("%d pushes ran at once", watch.max.Load())
	}
	if rec, _ := ledgers[1].InForce(); rec.Generation != 2 {
		t.Errorf("in force %d", rec.Generation)
	}
}

// statusOf reads the status value with a plain KV Get.
func (e *kvEnv) statusOf() map[string]any {
	e.t.Helper()
	entry, err := e.kv.Get(context.Background(), StatusKey(kvAccount))
	if err != nil {
		e.t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(entry.Value(), &m); err != nil {
		e.t.Fatal(err)
	}
	return m
}

func TestKVLedgerStatusWritten(t *testing.T) {
	e := newKVEnv(t)
	w := newWorld(t)
	l := e.ledger(KVLedgerOptions{})
	if err := l.CompareAndCommitDetail(0, w.rec1(), InForceDetail{JWT: w.j1}); err != nil {
		t.Fatal(err)
	}
	st, err := Run(context.Background(), w.run(l, set2(), "bytes-2"))
	if err != nil || st.State != StateApplied {
		t.Fatalf("%+v %v", st, err)
	}
	m := e.statusOf()
	s, _ := m["status"].(map[string]any)
	if m["schema"] != StatusSchema || s["state"] != "applied" || s["in_force"] != true || s["generation"] != float64(2) ||
		s["content"] != st.Content || s["signed"] != st.Signed || s["updated_at"] == "" {
		t.Fatalf("applied value = %v", m)
	}
	for _, k := range []string{"refusals", "servers", "failing"} {
		if _, ok := s[k].([]any); !ok {
			t.Errorf("status.%s = %v, want a list", k, s[k])
		}
	}
	if f, _ := m["in_force"].(map[string]any); f["generation"] != float64(2) {
		t.Errorf("record in force = %v", m["in_force"])
	}
	if _, has := m["pending"]; has {
		t.Errorf("pending left after an applied run: %v", m["pending"])
	}

	// A partial run: a check fails, nothing is committed, the status says partial and the record in force stays.
	w2 := newWorld(t)
	w2.prober.allow["s1"] = true
	l2 := e.ledger(KVLedgerOptions{})
	if err := l2.CompareAndCommitDetail(2, w2.rec1(), InForceDetail{JWT: w2.j1}); err != nil {
		t.Fatal(err)
	}
	st, err = Run(context.Background(), w2.run(l2, set2(), "bytes-2"))
	if err != nil || st.State != StatePartial {
		t.Fatalf("%+v %v", st, err)
	}
	m = e.statusOf()
	s, _ = m["status"].(map[string]any)
	if s["state"] != "partial" || s["in_force"] != false {
		t.Fatalf("partial value = %v", m)
	}
	if f, _ := m["in_force"].(map[string]any); f["generation"] != float64(1) {
		t.Errorf("record in force = %v", m["in_force"])
	}
	if p, _ := m["pending"].(map[string]any); p["generation"] != float64(2) {
		t.Errorf("pending = %v", m["pending"])
	}
	if failing, _ := s["failing"].([]any); len(failing) == 0 {
		t.Errorf("no failures in %v", s)
	}
}

func TestKVLedgerStatusRefusedWritten(t *testing.T) {
	e := newKVEnv(t)
	w := newWorld(t)
	l := e.ledger(KVLedgerOptions{})
	if err := l.CompareAndCommitDetail(0, w.rec1(), InForceDetail{JWT: w.j1}); err != nil {
		t.Fatal(err)
	}
	ls := set2()
	ls.Senders = append(ls.Senders, listset.SenderLists{Sender: "bar.c.x"}) // refused: a sender outside the owner
	st, err := Run(context.Background(), w.run(l, ls, "bytes-bad"))
	if err != nil || st.State != StateRefused {
		t.Fatalf("%+v %v", st, err)
	}
	if s, _ := e.statusOf()["status"].(map[string]any); s["state"] != "refused" {
		t.Fatalf("status = %v", s)
	}
}

func statusGen(g uint64, updated time.Time) Status {
	return Status{State: StatePartial, Generation: g, UpdatedAt: updated.UTC().Format(time.RFC3339)}
}

func (e *kvEnv) storedGeneration() float64 {
	e.t.Helper()
	s, _ := e.statusOf()["status"].(map[string]any)
	return s["generation"].(float64)
}

// A later run on a host whose clock is behind still has its status stored: recency is the lease, not updated_at.
func TestKVLedgerWriteStatusSlowerClockNotDropped(t *testing.T) {
	e := newKVEnv(t)
	ctx := context.Background()
	now := time.Now()
	first := e.ledger(KVLedgerOptions{Holder: "a"})
	unlock, err := first.Lock(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := first.WriteStatus(ctx, statusGen(5, now)); err != nil {
		t.Fatal(err)
	}
	unlock()
	second := e.ledger(KVLedgerOptions{Holder: "b", Now: func() time.Time { return now.Add(-time.Hour) }})
	unlock, err = second.Lock(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	if err := second.WriteStatus(ctx, statusGen(6, now.Add(-time.Hour))); err != nil {
		t.Fatal(err)
	}
	if got := e.storedGeneration(); got != 6 {
		t.Fatalf("stored generation %v, want 6", got)
	}
}

// A run whose lease expired and was taken over cannot overwrite the new run's status; a ledger with no lease writes none.
func TestKVLedgerWriteStatusFencedByLease(t *testing.T) {
	e := newKVEnv(t)
	ctx := context.Background()
	if err := e.ledger(KVLedgerOptions{}).WriteStatus(ctx, statusGen(1, time.Now())); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("no lease held: %v", err)
	}
	a := e.ledger(KVLedgerOptions{Holder: "a", LeaseTTL: 300 * time.Millisecond})
	unlockA, err := a.Lock(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer unlockA()
	// The lease expires and b takes it over.
	entry, err := e.kv.Get(ctx, LeaseKey(kvAccount))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.kv.Update(ctx, LeaseKey(kvAccount), a.leaseBytes("x", time.Unix(0, 0)), entry.Revision()); err != nil {
		t.Fatal(err)
	}
	b := e.ledger(KVLedgerOptions{Holder: "b", Poll: 20 * time.Millisecond})
	unlockB, err := b.Lock(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer unlockB()
	if err := b.WriteStatus(ctx, statusGen(2, time.Now())); err != nil {
		t.Fatal(err)
	}
	if err := a.WriteStatus(ctx, statusGen(1, time.Now())); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("old run: %v", err)
	}
	if got := e.storedGeneration(); got != 2 {
		t.Fatalf("stored generation %v, want 2", got)
	}
}

// slowPush signals when the push starts and holds it until released.
type slowPush struct {
	Cluster
	entered chan struct{}
	release chan struct{}
}

func (p *slowPush) Push(ctx context.Context, jwt string, expect []string) ([]apply.ServerAck, error) {
	close(p.entered)
	<-p.release
	return p.Cluster.Push(ctx, jwt, expect)
}

// A run slowed after its gate holds the lease until its status is written, so a run that started later and finishes
// later leaves its status, not the earlier run's.
func TestKVLedgerSlowRunDoesNotOverwriteNewerStatus(t *testing.T) {
	e := newKVEnv(t)
	w := newWorld(t)
	first := e.ledger(KVLedgerOptions{Poll: 10 * time.Millisecond})
	second := e.ledger(KVLedgerOptions{Poll: 10 * time.Millisecond})
	if err := first.CompareAndCommitDetail(0, w.rec1(), InForceDetail{JWT: w.j1}); err != nil {
		t.Fatal(err)
	}
	slow := &slowPush{Cluster: w.cluster, entered: make(chan struct{}), release: make(chan struct{})}
	w.prober.allow["s1"] = true // the first run ends partial: nothing is committed
	in1 := w.run(first, set2(), "bytes-2")
	in1.Cluster = slow
	in1.Now = func() time.Time { return time.Date(2026, 1, 1, 0, 0, 1, 0, time.UTC) }
	done := make(chan error, 1)
	go func() { _, err := Run(context.Background(), in1); done <- err }()
	<-slow.entered

	w2 := newWorld(t)
	in2 := w2.run(second, set2(), "bytes-2")
	in2.Now = func() time.Time { return time.Date(2026, 1, 1, 0, 0, 9, 0, time.UTC) }
	done2 := make(chan Status, 1)
	go func() {
		st, err := Run(context.Background(), in2)
		if err != nil {
			t.Error(err)
		}
		done2 <- st
	}()
	time.Sleep(100 * time.Millisecond) // the second run waits for the lease
	close(slow.release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if st := <-done2; st.State != StateApplied {
		t.Fatalf("second run: %+v", st)
	}
	s, _ := e.statusOf()["status"].(map[string]any)
	if s["state"] != "applied" || s["updated_at"] != "2026-01-01T00:00:09Z" {
		t.Fatalf("stored status = %v, want the second run's", s)
	}
}

// fakeIssued is an IssuedAdmin over a map.
type fakeIssued struct {
	recs  map[string]store.Issued
	order []string
	err   error
	reads int // calls of Issued
	// hist is every issue time written for a key, as the bucket's history would be; histErr and truncated are what
	// IssuedHistoryByKey reports for a key, to stand for an incomplete or capped history.
	hist      map[string][]time.Time
	histErr   map[string]error
	truncated map[string]bool
}

func (f *fakeIssued) IssuedHistoryByKey(_ context.Context, pub string) (admin.IssuedTimes, bool, error) {
	if err := f.histErr[pub]; err != nil {
		return admin.IssuedTimes{}, false, err
	}
	h := f.hist[pub]
	if len(h) == 0 {
		return admin.IssuedTimes{}, false, nil
	}
	t := admin.IssuedTimes{Latest: h[len(h)-1], Revisions: len(h), Truncated: f.truncated[pub]}
	for _, x := range h {
		if x.After(t.Max) {
			t.Max = x
		}
	}
	return t, true, nil
}

func (f *fakeIssued) RecordIssuedChecked(_ context.Context, r store.Issued) error {
	if f.err != nil {
		return f.err
	}
	if f.recs == nil {
		f.recs = map[string]store.Issued{}
	}
	if cur, ok := f.recs[r.PublicKey]; ok {
		if cur.RevokedAt != "" {
			return store.ErrKeyRevoked
		}
		if cur.Address != r.Address {
			return store.ErrKeyBoundElsewhere
		}
		if store.PurposeClassChanged(cur.Purpose, r.Purpose) {
			return store.ErrKeyPurposeChanged
		}
		r.RevokedAt = cur.RevokedAt
	} else {
		f.order = append(f.order, r.PublicKey)
	}
	if r.Purpose == "" {
		r.Purpose = store.PurposeIssue
	}
	if at, err := time.Parse(time.RFC3339, r.IssuedAt); err == nil {
		if f.hist == nil {
			f.hist = map[string][]time.Time{}
		}
		f.hist[r.PublicKey] = append(f.hist[r.PublicKey], at.UTC())
	}
	f.recs[r.PublicKey] = r
	return nil
}

func (f *fakeIssued) MarkRevoked(_ context.Context, pub string, at time.Time) error {
	r, ok := f.recs[pub]
	if !ok {
		return admin.ErrNotRecorded
	}
	if r.RevokedAt == "" {
		r.RevokedAt = at.UTC().Format(time.RFC3339)
		f.recs[pub] = r
	}
	return nil
}

func (f *fakeIssued) Issued(context.Context) ([]store.Issued, bool, error) {
	f.reads++
	var out []store.Issued
	for _, k := range f.order {
		out = append(out, f.recs[k])
	}
	return out, true, f.err
}

func TestAdminIssueRecordMapping(t *testing.T) {
	f := &fakeIssued{}
	r := NewAdminIssueRecord(f)
	ctx := context.Background()
	at := time.Date(2026, 3, 4, 5, 6, 7, 0, time.FixedZone("x", 3600))
	if err := r.Add(ctx, IssueEntry{Address: "foo.c.core", PublicKey: "UA", Purpose: PurposeProbe,
		Generation: 7, IssuedAt: at, Expires: at.Add(time.Minute)}); err != nil {
		t.Fatal(err)
	}
	got := f.recs["UA"]
	want := store.Issued{PublicKey: "UA", Address: "foo.c.core", Owner: "c", Kind: store.IssuedEndpoint,
		Generation: 7, IssuedAt: "2026-03-04T04:06:07Z", Purpose: store.PurposeProbe}
	if got.PublicKey != want.PublicKey || got.Address != want.Address || got.Owner != want.Owner || got.Kind != want.Kind ||
		got.Generation != want.Generation || got.IssuedAt != want.IssuedAt || got.Purpose != want.Purpose {
		t.Fatalf("stored %+v, want %+v", got, want)
	}
	reads := f.reads
	if err := r.Add(ctx, IssueEntry{Address: "foo.c.core", PublicKey: "UA", Purpose: PurposeProbe,
		Generation: 7, IssuedAt: at, Expires: at.Add(time.Minute)}); err != nil {
		t.Errorf("reissue of an active key for the same address: %v, %+v", err, f.recs["UA"])
	}
	if err := r.Add(ctx, IssueEntry{Address: "foo.c.other", PublicKey: "UA"}); !errors.Is(err, ErrDuplicateKey) {
		t.Errorf("a key of another address: %v", err)
	}
	if f.reads != reads {
		t.Errorf("Add read the record first (%d reads): the refusals belong to the write's own compare-and-set", f.reads-reads)
	}
	if err := r.MarkRevoked(ctx, "UA", at); err != nil {
		t.Fatal(err)
	}
	if err := r.Add(ctx, IssueEntry{Address: "foo.c.core", PublicKey: "UA"}); !errors.Is(err, ErrRevokedKey) {
		t.Errorf("revoked: %v", err)
	}
	if err := r.MarkRevoked(ctx, "UZ", at); !errors.Is(err, ErrUnknownKey) {
		t.Errorf("unknown: %v", err)
	}
	if err := r.Add(ctx, IssueEntry{Address: "foo.c.sdk", PublicKey: "UB", Purpose: PurposeIssue, IssuedAt: at.Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if err := r.Add(ctx, IssueEntry{Address: "foo.c.x", PublicKey: "UC", Generation: 1<<63 + 5}); err == nil {
		t.Error("a generation that overflows an int was accepted")
	}
	es, err := r.ByAddress(ctx, "foo.c.core")
	if err != nil || len(es) != 1 {
		t.Fatalf("%v %v", es, err)
	}
	e := es[0]
	if e.PublicKey != "UA" || e.Purpose != PurposeProbe || e.Generation != 7 || !e.IssuedAt.Equal(at) || e.RevokedAt == nil ||
		!e.RevokedAt.Equal(at) || !e.Expires.IsZero() {
		t.Errorf("read back %+v", e)
	}
	if es, _ := r.ByAddress(ctx, "foo.c.sdk"); len(es) != 1 || es[0].Purpose != PurposeIssue || es[0].RevokedAt != nil {
		t.Errorf("sdk entries %+v", es)
	}
	if es, _ := r.ByAddress(ctx, "foo.c.none"); len(es) != 0 {
		t.Errorf("none: %+v", es)
	}
}

func TestKVLedgerRequiresBucket(t *testing.T) {
	js, err := jetstream.New(newJetStreamConn(t))
	if err != nil {
		t.Fatal(err)
	}
	_, err = NewKVLedger(context.Background(), js, kvAccount, KVLedgerOptions{})
	if err == nil || !strings.Contains(err.Error(), PolicyBucketEnv) {
		t.Fatalf("err = %v", err)
	}
}

func TestPolicyBucket(t *testing.T) {
	for _, c := range []struct {
		pattern, owner, want string
		ok                   bool
	}{
		{"pol_{owner}_policy", "r1", "pol_r1_policy", true},
		{"{owner}-{owner}", "a", "a-a", true},
		{"fixed_policy", "", "fixed_policy", true},
		{"fixed_policy", "ignored", "fixed_policy", true},
		{"", "r1", "", false},
		{"pol_{owner}_policy", "", "", false},
		{"pol_{owner}_policy", "a.b", "", false},
		{"pol.{owner}", "r1", "", false},
		{"pol {owner}", "r1", "", false},
	} {
		got, err := PolicyBucket(c.pattern, c.owner)
		if (err == nil) != c.ok || got != c.want {
			t.Errorf("PolicyBucket(%q, %q) = %q, %v", c.pattern, c.owner, got, err)
		}
	}
}

func TestKVLedgerInForceDetail(t *testing.T) {
	e := newKVEnv(t)
	l := e.ledger(KVLedgerOptions{})
	if jwt, err := l.InForceJWT(); err != nil || jwt != "" {
		t.Fatalf("empty: %q %v", jwt, err)
	}
	if _, ok, err := l.InForceListSet(); err != nil || ok {
		t.Fatalf("empty list set: %v %v", ok, err)
	}
	ls := set2()
	if err := l.CompareAndCommitDetail(0, testRecord(1), InForceDetail{JWT: "jwt-1", ListSet: &ls}); err != nil {
		t.Fatal(err)
	}
	other := e.ledger(KVLedgerOptions{})
	if jwt, err := other.InForceJWT(); err != nil || jwt != "jwt-1" {
		t.Fatalf("jwt: %q %v", jwt, err)
	}
	got, ok, err := other.InForceListSet()
	if err != nil || !ok || listset.DigestListSet(got) != listset.DigestListSet(ls) {
		t.Fatalf("list set: %+v %v %v", got, ok, err)
	}
	// A status write keeps them; a plain commit clears them, as they would describe the wrong generation.
	if err := l.WriteStatus(context.Background(), Status{State: StatePartial}); err == nil {
		t.Fatal("status written without the lease")
	}
	if err := l.CompareAndCommit(1, testRecord(2)); err != nil {
		t.Fatal(err)
	}
	if jwt, _ := l.InForceJWT(); jwt != "" {
		t.Errorf("jwt after a plain commit = %q", jwt)
	}
	if _, ok, _ := l.InForceListSet(); ok {
		t.Error("list set after a plain commit")
	}
}

func refusalStatus() Status {
	return Status{State: StateRefused, Refusals: []listset.Refusal{{Stage: "signature", Entry: "doc", Reason: "bad signature"}}}
}

func TestKVLedgerWriteRefusal(t *testing.T) {
	e := newKVEnv(t)
	ctx := context.Background()
	l := e.ledger(KVLedgerOptions{})
	set := set1()
	if err := l.CompareAndCommitDetail(0, testRecord(1), InForceDetail{JWT: "jwt-1", ListSet: &set}); err != nil {
		t.Fatal(err)
	}
	pend := testRecord(2)
	if err := l.SetPending(pend); err != nil {
		t.Fatal(err)
	}
	if err := l.WriteRefusal(ctx, refusalStatus()); err != nil {
		t.Fatal(err)
	}
	st, ok, err := l.LatestStatus(context.Background())
	if err != nil || !ok || st.State != StateRefused || st.Generation != 0 || len(st.Refusals) != 1 {
		t.Fatalf("%+v %v %v", st, ok, err)
	}
	if rec, _ := l.InForce(); rec != testRecord(1) {
		t.Errorf("in force = %+v", rec)
	}
	if rec, ok, _ := l.Pending(); !ok || rec != pend {
		t.Errorf("pending = %+v %v", rec, ok)
	}
	if jwt, _ := l.InForceJWT(); jwt != "jwt-1" {
		t.Errorf("jwt = %q", jwt)
	}
	if got, ok, _ := l.InForceListSet(); !ok || got.Owner != set.Owner {
		t.Errorf("list set = %+v %v", got, ok)
	}
	// The lease is released: another ledger takes it at once.
	short, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	unlock, err := e.ledger(KVLedgerOptions{}).Lock(short)
	if err != nil {
		t.Fatal(err)
	}
	unlock()
}

func TestKVLedgerWriteRefusalWaitsForLease(t *testing.T) {
	e := newKVEnv(t)
	ctx := context.Background()
	a, b := e.ledger(KVLedgerOptions{Holder: "a"}), e.ledger(KVLedgerOptions{Holder: "b", Poll: 20 * time.Millisecond})
	unlockA, err := a.Lock(ctx)
	if err != nil {
		t.Fatal(err)
	}
	short, cancel := context.WithTimeout(ctx, 150*time.Millisecond)
	defer cancel()
	if err := b.WriteRefusal(short, refusalStatus()); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("while held: %v", err)
	}
	if _, ok, _ := b.LatestStatus(context.Background()); ok {
		t.Fatal("a refusal was written without the lease")
	}
	got := make(chan error, 1)
	go func() { got <- b.WriteRefusal(ctx, refusalStatus()) }()
	time.Sleep(100 * time.Millisecond)
	unlockA()
	select {
	case err := <-got:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("WriteRefusal did not finish after the lease was released")
	}
	if st, ok, _ := b.LatestStatus(context.Background()); !ok || st.State != StateRefused {
		t.Fatalf("%+v %v", st, ok)
	}
}

func TestKVLedgerWriteRefusalRejectsOthers(t *testing.T) {
	e := newKVEnv(t)
	l := e.ledger(KVLedgerOptions{})
	for _, st := range []Status{
		{State: StateApplied, Refusals: refusalStatus().Refusals},
		{State: StateRefused},
	} {
		if err := l.WriteRefusal(context.Background(), st); !errors.Is(err, ErrNotRefusal) {
			t.Errorf("%+v: err = %v", st, err)
		}
	}
	if _, ok, _ := l.LatestStatus(context.Background()); ok {
		t.Error("a status was written")
	}
}

// A reissue of an active key keeps the greatest issue time in the in-memory record too.
func TestMemIssueRecordKeepsMaxIssuedAt(t *testing.T) {
	ctx := context.Background()
	m := &MemIssueRecord{}
	hi, lo := time.Unix(2000, 0), time.Unix(1000, 0)
	for _, at := range []time.Time{hi, lo} {
		if err := m.Add(ctx, IssueEntry{Address: "foo.c.core", PublicKey: "UK", Purpose: PurposeIssue, IssuedAt: at}); err != nil {
			t.Fatal(err)
		}
	}
	if e := m.Entries(); len(e) != 1 || !e[0].IssuedAt.Equal(hi) {
		t.Errorf("entries = %+v, want issued at the greater time", e)
	}
}

// A same-address reissue cannot turn an issue key into a probe, or the reverse: that would hide an active
// sender credential from the inventory.
func TestMemIssueRecordRefusesPurposeClassChange(t *testing.T) {
	ctx := context.Background()
	for _, c := range [][2]Purpose{{PurposeIssue, PurposeProbe}, {PurposeProbe, PurposeIssue}} {
		m := &MemIssueRecord{}
		if err := m.Add(ctx, IssueEntry{Address: "foo.c.core", PublicKey: "UK", Purpose: c[0]}); err != nil {
			t.Fatal(err)
		}
		if err := m.Add(ctx, IssueEntry{Address: "foo.c.core", PublicKey: "UK", Purpose: c[1]}); !errors.Is(err, ErrDuplicateKey) {
			t.Errorf("%s -> %s: err = %v, want ErrDuplicateKey", c[0], c[1], err)
		}
		if e := m.Entries(); len(e) != 1 || e[0].Purpose != c[0] {
			t.Errorf("%s -> %s: entries = %+v", c[0], c[1], e)
		}
	}
}

func TestAdminIssueRecordRefusesPurposeClassChange(t *testing.T) {
	ctx := context.Background()
	r := NewAdminIssueRecord(&fakeIssued{})
	if err := r.Add(ctx, IssueEntry{Address: "foo.c.core", PublicKey: "UK", Purpose: PurposeIssue}); err != nil {
		t.Fatal(err)
	}
	if err := r.Add(ctx, IssueEntry{Address: "foo.c.core", PublicKey: "UK", Purpose: PurposeProbe}); !errors.Is(err, ErrDuplicateKey) {
		t.Errorf("err = %v, want ErrDuplicateKey", err)
	}
}

// The pending JWT has a key of its own: a JWT near the account limit does not enlarge the status value.
func TestKVLedgerPendingJWTOwnKey(t *testing.T) {
	e := newKVEnv(t)
	ctx := context.Background()
	l := e.ledger(KVLedgerOptions{})
	unlock, err := l.Lock(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	big := strings.Repeat("x", 900<<10)
	if err := l.SetPendingJWT(testRecord(2), big); err != nil {
		t.Fatal(err)
	}
	if got, err := l.PendingJWT(); err != nil || got != big {
		t.Fatalf("pending JWT: %d bytes, %v", len(got), err)
	}
	st, err := e.kv.Get(ctx, StatusKey(kvAccount))
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Value()) > 1024 || strings.Contains(string(st.Value()), "xxxx") {
		t.Errorf("the status value holds the pending JWT: %d bytes", len(st.Value()))
	}
	pk, err := e.kv.Get(ctx, PendingJWTKey(kvAccount))
	if err != nil || len(pk.Value()) < len(big) {
		t.Fatalf("pending key: %v", err)
	}
	if err := l.SetPending(testRecord(2)); err != nil {
		t.Fatal(err)
	}
	if got, _ := l.PendingJWT(); got != big {
		t.Error("SetPending of the same record lost the JWT")
	}
	if err := l.SetPending(testRecord(3)); err != nil {
		t.Fatal(err)
	}
	if got, _ := l.PendingJWT(); got != "" {
		t.Error("a JWT for another record is returned")
	}
	if err := l.SetPendingJWT(testRecord(3), "small"); err != nil {
		t.Fatal(err)
	}
	if err := l.ClearPending(); err != nil {
		t.Fatal(err)
	}
	if got, _ := l.PendingJWT(); got != "" {
		t.Error("pending JWT after ClearPending")
	}
	if v, _ := e.kv.Get(ctx, PendingJWTKey(kvAccount)); strings.Contains(string(v.Value()), "small") {
		t.Error("pending key not cleared")
	}
}

// A value over the limit is refused with a clear error, before anything is written.
func TestKVLedgerValueOverLimitRefused(t *testing.T) {
	e := newKVEnv(t)
	ctx := context.Background()
	l := e.ledger(KVLedgerOptions{MaxValue: 4096})
	unlock, err := l.Lock(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	if err := l.SetPendingJWT(testRecord(2), strings.Repeat("x", 5000)); !errors.Is(err, ErrValueTooLarge) {
		t.Fatalf("pending JWT over the limit: %v", err)
	}
	if _, ok, _ := l.Pending(); ok {
		t.Error("a pending record was written")
	}
	err = l.CompareAndCommitDetail(0, testRecord(1), InForceDetail{JWT: strings.Repeat("x", 5000)})
	if !errors.Is(err, ErrValueTooLarge) || !strings.Contains(err.Error(), "limit 4096") {
		t.Fatalf("status value over the limit: %v", err)
	}
	if rec, _ := l.InForce(); rec.Generation != 0 {
		t.Error("committed")
	}
}

// A target whose JWT fits the account JWT limit but whose status value does not fit the ledger is refused before any
// push: nothing is pushed and nothing is pending.
func TestRunRefusesStatusValueOverLimitBeforePush(t *testing.T) {
	e := newKVEnv(t)
	ctx := context.Background()
	w := newWorld14(t)
	seed := e.ledger(KVLedgerOptions{})
	prevLS := at014Prev()
	if err := seed.CompareAndCommitDetail(0, listset.Record{Generation: 1, Signed: listset.DigestCompiled(w.c1)}, InForceDetail{JWT: w.j1, ListSet: &prevLS}); err != nil {
		t.Fatal(err)
	}
	ent, err := e.kv.Get(ctx, StatusKey(kvAccount))
	if err != nil {
		t.Fatal(err)
	}
	// The seeded value fits; the value with the target's JWT, list set and pending record does not.
	l := e.ledger(KVLedgerOptions{MaxValue: len(ent.Value()) + 40})
	w.in.Ledger = l
	_, err = Run(ctx, w.in)
	if !errors.Is(err, ErrValueTooLarge) {
		t.Fatalf("err = %v, want ErrValueTooLarge", err)
	}
	if n := len(w.cl.pushes); n != 0 {
		t.Errorf("pushes = %d, want 0", n)
	}
	if _, ok, _ := l.Pending(); ok {
		t.Error("a pending record was written")
	}
	if rec, _ := l.InForce(); rec.Generation != 1 {
		t.Errorf("in force = %d", rec.Generation)
	}
}

// A file whose received bytes alone make the pending value too large is refused at planning, a dry run included,
// before the lock and any push; a small file plans as usual.
func TestApplyRefusesPendingValueOverLimitAtPlanning(t *testing.T) {
	e := newKVEnv(t)
	w, _, deps := applyWorld(t)
	set := set1()
	if err := e.ledger(KVLedgerOptions{}).CompareAndCommitDetail(0, w.rec1(), InForceDetail{JWT: w.j1, ListSet: &set}); err != nil {
		t.Fatal(err)
	}
	ent, err := e.kv.Get(context.Background(), StatusKey(kvAccount))
	if err != nil {
		t.Fatal(err)
	}
	// The status value fits; only a large received file makes the pending value too big.
	deps.Ledger = e.ledger(KVLedgerOptions{MaxValue: len(ent.Value()) + 4000})
	for _, dry := range []bool{true, false} {
		req := applyReq()
		req.DryRun = dry
		req.Received = make([]byte, 20000)
		st, err := Apply(context.Background(), req, deps)
		if !errors.Is(err, ErrValueTooLarge) || st.State == StateDryRun {
			t.Fatalf("dry=%v: %+v %v, want ErrValueTooLarge", dry, st, err)
		}
		if n := len(w.cluster.pushes); n != 0 {
			t.Errorf("dry=%v: pushes = %d, want 0", dry, n)
		}
	}
	req := applyReq()
	req.DryRun = true
	if st, err := Apply(context.Background(), req, deps); err != nil || st.State != StateDryRun {
		t.Fatalf("small: %+v %v", st, err)
	}
}

// A retry of a pending generation keeps the value already stored (Run writes none), so a resubmission of the same list
// set whose received bytes are larger is not refused at planning; a list set with other content is refused by Run
// (ErrPendingGeneration), not as a size error.
func TestApplyRetryOfPendingSkipsPlanningSizeCheck(t *testing.T) {
	e := newKVEnv(t)
	w, _, deps := applyWorld(t)
	set := set1()
	if err := e.ledger(KVLedgerOptions{}).CompareAndCommitDetail(0, w.rec1(), InForceDetail{JWT: w.j1, ListSet: &set}); err != nil {
		t.Fatal(err)
	}
	ent, err := e.kv.Get(context.Background(), StatusKey(kvAccount))
	if err != nil {
		t.Fatal(err)
	}
	l := e.ledger(KVLedgerOptions{MaxValue: len(ent.Value()) + 4000})
	deps.Ledger = l
	// Generation 2 is pending with small stored bytes (a first apply that pushed and did not finish).
	base, err := l.InForce()
	if err != nil {
		t.Fatal(err)
	}
	ls := set2()
	ls.Base = base.Generation
	rec, _, err := listset.Accept(base, ls, []byte("bytes-2"))
	if err != nil {
		t.Fatal(err)
	}
	if err := l.SetPendingDetail(rec, "", ls, []byte("bytes-2")); err != nil {
		t.Fatal(err)
	}
	// Other content over the pending generation is refused as pending, not as a size error.
	other := ApplyRequest{ListSet: set1(), Received: []byte("bytes-other")}
	other.ListSet.Owner = "foo"
	other.ListSet.Senders = []listset.SenderLists{{Sender: "foo.c.core", Allow: []string{"foo.c.sdk"}}, {Sender: "foo.c.docs"}, {Sender: "foo.c.sdk"}}
	if _, err := Apply(context.Background(), other, deps); !errors.Is(err, ErrPendingGeneration) || errors.Is(err, ErrValueTooLarge) {
		t.Fatalf("different content over a pending generation: %v, want ErrPendingGeneration", err)
	}
	// The same list set with extra trailing whitespace: the received bytes alone are over the limit.
	req := applyReq()
	req.Received = append([]byte("bytes-2"), make([]byte, 20000)...)
	st, err := Apply(context.Background(), req, deps)
	if errors.Is(err, ErrValueTooLarge) {
		t.Fatalf("a retry of the pending generation was refused for size: %v", err)
	}
	if err != nil || st.State != StateApplied {
		t.Fatalf("retry: %+v %v, want applied", st, err)
	}
}

// A retry of a pending generation that stays partial after the push rewrites only the JWT: the stored list set and
// received bytes stay, so the retry's larger received bytes cannot fail with ErrValueTooLarge after the push.
func TestApplyRetryPartialKeepsStoredPendingBytes(t *testing.T) {
	e := newKVEnv(t)
	w, _, deps := applyWorld(t)
	set := set1()
	if err := e.ledger(KVLedgerOptions{}).CompareAndCommitDetail(0, w.rec1(), InForceDetail{JWT: w.j1, ListSet: &set}); err != nil {
		t.Fatal(err)
	}
	ent, err := e.kv.Get(context.Background(), StatusKey(kvAccount))
	if err != nil {
		t.Fatal(err)
	}
	l := e.ledger(KVLedgerOptions{MaxValue: len(ent.Value()) + 4000})
	deps.Ledger = l
	base, err := l.InForce()
	if err != nil {
		t.Fatal(err)
	}
	ls := set2()
	ls.Base = base.Generation
	rec, _, err := listset.Accept(base, ls, []byte("bytes-2"))
	if err != nil {
		t.Fatal(err)
	}
	if err := l.SetPendingDetail(rec, w.j1, ls, []byte("bytes-2")); err != nil {
		t.Fatal(err)
	}
	w.prober.allow["s1"] = true // a check fails after the push: the run stays partial
	req := applyReq()
	req.Received = append([]byte("bytes-2"), make([]byte, 20000)...)
	st, err := Apply(context.Background(), req, deps)
	if errors.Is(err, ErrValueTooLarge) {
		t.Fatalf("a partial retry failed for size after the push: %v", err)
	}
	if err == nil || st.State != StatePartial {
		t.Fatalf("retry: %+v %v, want partial", st, err)
	}
	if len(w.cluster.pushes) == 0 {
		t.Fatal("nothing was pushed")
	}
	pend, has, err := l.Pending()
	if err != nil || !has || pend.Generation != rec.Generation || pend.Content != rec.Content {
		t.Fatalf("pending = %+v %v %v, want the original %+v", pend, has, err, rec)
	}
	_, got, ok, err := l.PendingListSet()
	if err != nil || !ok || string(got) != "bytes-2" {
		t.Fatalf("stored received bytes = %d bytes %v %v, want the original bytes-2", len(got), ok, err)
	}
}

// retryJWTSizeSetup seeds a pending generation with a short stored JWT, then returns a ledger whose limit is
// slack bytes above the stored value; a negative slack lowers the limit after seeding, to the value without a JWT plus -slack bytes, which stands for a re-signed JWT larger than the stored one, the request to retry it, and the pending record.
func retryJWTSizeSetup(t *testing.T, slack int) (*KVLedger, *world, ApplyDeps, ApplyRequest, listset.Record) {
	t.Helper()
	e := newKVEnv(t)
	w, _, deps := applyWorld(t)
	set := set1()
	if err := e.ledger(KVLedgerOptions{}).CompareAndCommitDetail(0, w.rec1(), InForceDetail{JWT: w.j1, ListSet: &set}); err != nil {
		t.Fatal(err)
	}
	big := e.ledger(KVLedgerOptions{})
	base, err := big.InForce()
	if err != nil {
		t.Fatal(err)
	}
	ls := set2()
	ls.Base = base.Generation
	rec, _, err := listset.Accept(base, ls, []byte("bytes-2"))
	if err != nil {
		t.Fatal(err)
	}
	// Padded so that the pending value is the largest the ledger holds and sets the limit.
	stored := append([]byte("bytes-2"), make([]byte, 6000)...)
	if err := big.SetPendingDetail(rec, w.j1, ls, stored); err != nil {
		t.Fatal(err)
	}
	// The size of the stored value with the short JWT, read from a refusal at a limit of one byte.
	cerr := e.ledger(KVLedgerOptions{MaxValue: 1}).CheckPendingSize(rec, w.j1, ls, stored)
	m := regexp.MustCompile(`would be (\d+) bytes`).FindStringSubmatch(fmt.Sprint(cerr))
	if m == nil {
		t.Fatalf("no size in %v", cerr)
	}
	n, _ := strconv.Atoi(m[1])
	st, err := e.kv.Get(context.Background(), StatusKey(kvAccount))
	if err != nil {
		t.Fatal(err)
	}
	max := n + slack
	if slack < 0 {
		max = n - len(w.j1) - slack // room for the record and bytes, and -slack bytes of JWT
	}
	if v := len(st.Value()); v > max {
		max = v
	}
	l := e.ledger(KVLedgerOptions{MaxValue: max})
	deps.Ledger = l
	return l, w, deps, applyReq(), rec
}

func TestApplyRetryRefusesBeforePushWhenReSignedJWTDoesNotFit(t *testing.T) {
	l, w, deps, req, rec := retryJWTSizeSetup(t, -10)
	w.prober.allow["s1"] = true
	_, err := Apply(context.Background(), req, deps)
	if !errors.Is(err, ErrValueTooLarge) {
		t.Fatalf("retry err = %v, want ErrValueTooLarge", err)
	}
	if !strings.Contains(err.Error(), "nothing was pushed") {
		t.Fatalf("err = %v, want it to say nothing was pushed", err)
	}
	if len(w.cluster.pushes) != 0 {
		t.Fatalf("%d pushes, want none", len(w.cluster.pushes))
	}
	pend, has, err := l.Pending()
	if err != nil || !has || pend != rec {
		t.Fatalf("pending = %+v %v %v, want unchanged %+v", pend, has, err, rec)
	}
	if j, err := l.PendingJWT(); err != nil || j != w.j1 {
		t.Fatalf("pending JWT = %q %v, want the stored one", j, err)
	}
}

func TestApplyRetryProceedsWhenReSignedJWTFits(t *testing.T) {
	_, w, deps, req, _ := retryJWTSizeSetup(t, 100000)
	w.prober.allow["s1"] = true
	_, err := Apply(context.Background(), req, deps)
	if errors.Is(err, ErrValueTooLarge) {
		t.Fatalf("retry refused for size: %v", err)
	}
	if len(w.cluster.pushes) == 0 {
		t.Fatal("nothing was pushed")
	}
}

func TestKVLedgerInForceViewAndStatus(t *testing.T) {
	e := newKVEnv(t)
	ctx := context.Background()
	l := e.ledger(KVLedgerOptions{})
	if _, _, ok, _, hp, _, sok, err := l.InForceViewAndStatus(ctx); err != nil || ok || hp || sok {
		t.Fatalf("empty ledger: ok=%v statusOK=%v err=%v", ok, sok, err)
	}
	set := set1()
	if err := l.CompareAndCommitDetail(0, testRecord(1), InForceDetail{JWT: "jwt-1", ListSet: &set}); err != nil {
		t.Fatal(err)
	}
	if err := l.SetPending(testRecord(2)); err != nil {
		t.Fatal(err)
	}
	if err := l.WriteRefusal(ctx, refusalStatus()); err != nil {
		t.Fatal(err)
	}
	rec, ls, ok, pend, hp, st, sok, err := l.InForceViewAndStatus(ctx)
	if err != nil || !ok || !sok || !hp || pend.Generation != 2 {
		t.Fatalf("ok=%v pending=%+v/%v statusOK=%v err=%v", ok, pend, hp, sok, err)
	}
	wantRec, _ := l.InForce()
	wantSt, _, _ := l.LatestStatus(ctx)
	wantView, wantLS, _, _ := l.InForceView()
	if rec != wantRec || rec != wantView || ls.Owner != wantLS.Owner || ls.Owner != set.Owner {
		t.Errorf("in force %+v %q disagrees with %+v %+v", rec, ls.Owner, wantRec, wantView)
	}
	if st.State != wantSt.State || st.State != StateRefused || st.Generation != wantSt.Generation {
		t.Errorf("status %+v disagrees with %+v", st, wantSt)
	}
}

// A committed record without its list set (the ledger allows the commit) cannot be read: an error, not "nothing in
// force".
func TestKVLedgerInForceViewAndStatusNoListSet(t *testing.T) {
	e := newKVEnv(t)
	l := e.ledger(KVLedgerOptions{})
	if err := l.CompareAndCommit(0, testRecord(1)); err != nil {
		t.Fatal(err)
	}
	_, _, ok, _, _, _, _, err := l.InForceViewAndStatus(context.Background())
	if err == nil || ok || !strings.Contains(err.Error(), "the record in force (generation 1) has no stored list set: it cannot be read") {
		t.Fatalf("ok=%v err=%v", ok, err)
	}
}

func TestAdminIssueRecordAllHistory(t *testing.T) {
	ctx := context.Background()
	t1 := time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)
	t2 := t1.Add(time.Hour)
	mk := func() *fakeIssued {
		f := &fakeIssued{}
		r := NewAdminIssueRecord(f)
		// The later issue first, then a reissue that carries an earlier time (a clock rollback).
		for _, at := range []time.Time{t2, t1} {
			if err := r.Add(ctx, IssueEntry{Address: "foo.c.core", PublicKey: "UA", Purpose: PurposeProbe, IssuedAt: at}); err != nil {
				t.Fatal(err)
			}
		}
		return f
	}
	t.Run("greatest time of the history", func(t *testing.T) {
		got, err := NewAdminIssueRecord(mk()).AllHistory(ctx)
		if err != nil || len(got) != 1 {
			t.Fatalf("%v, %+v", err, got)
		}
		if !got[0].IssuedAt.Equal(t2) {
			t.Errorf("IssuedAt %v, want %v", got[0].IssuedAt, t2)
		}
		all, _ := NewAdminIssueRecord(mk()).All(ctx)
		if !all[0].IssuedAt.Equal(t1) {
			t.Errorf("All changed: %v", all[0].IssuedAt)
		}
	})
	t.Run("incomplete history cannot be judged, others still are", func(t *testing.T) {
		f := mk()
		r := NewAdminIssueRecord(f)
		if err := r.Add(ctx, IssueEntry{Address: "foo.c.other", PublicKey: "UB", Purpose: PurposeProbe, IssuedAt: t2}); err != nil {
			t.Fatal(err)
		}
		f.histErr = map[string]error{"UA": &admin.IncompleteHistoryError{Key: "UA", Retained: 2}}
		got, err := r.AllHistory(ctx)
		if err != nil || len(got) != 2 {
			t.Fatalf("%v, %+v", err, got)
		}
		for _, e := range got {
			switch e.PublicKey {
			case "UA":
				if !e.IssuedAt.IsZero() {
					t.Errorf("UA IssuedAt %v, want zero (cannot be judged)", e.IssuedAt)
				}
			case "UB":
				if !e.IssuedAt.Equal(t2) {
					t.Errorf("UB IssuedAt %v, want %v", e.IssuedAt, t2)
				}
			}
		}
	})
	t.Run("truncated cannot be judged", func(t *testing.T) {
		f := mk()
		f.truncated = map[string]bool{"UA": true}
		got, err := NewAdminIssueRecord(f).AllHistory(ctx)
		if err != nil || len(got) != 1 || !got[0].IssuedAt.IsZero() {
			t.Errorf("%v, %+v", err, got)
		}
	})
	t.Run("another read error fails the read", func(t *testing.T) {
		f := mk()
		f.histErr = map[string]error{"UA": errors.New("boom")}
		if _, err := NewAdminIssueRecord(f).AllHistory(ctx); err == nil {
			t.Error("a read error returned no error")
		}
	})
	t.Run("not in history", func(t *testing.T) {
		f := mk()
		f.hist = nil
		got, err := NewAdminIssueRecord(f).AllHistory(ctx)
		if err != nil || len(got) != 1 || !got[0].IssuedAt.IsZero() {
			t.Errorf("%v, %+v (a key with no history cannot be shown complete: no issue time)", err, got)
		}
	})
}
