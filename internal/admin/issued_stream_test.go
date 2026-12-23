package admin_test

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/bogworks/mash/internal/admin"
	"github.com/bogworks/mash/internal/natsauth"
	"github.com/bogworks/mash/internal/store"
	"github.com/bogworks/mash/internal/testenv"
)

// putIssued writes a plain record of key straight to the bucket; tag tells one revision from another.
func putIssued(t *testing.T, kv jetstream.KeyValue, key, tag string) {
	t.Helper()
	b, err := json.Marshal(store.Issued{PublicKey: key, Address: "x", Kind: store.IssuedEndpoint, Purpose: store.PurposeIssue, Tags: []string{tag}, IssuedAt: "2026-01-01T00:00:00Z"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := kv.Put(context.Background(), key, b); err != nil {
		t.Fatal(err)
	}
}

func issuedBucket(t *testing.T, js jetstream.JetStream) jetstream.KeyValue {
	t.Helper()
	kv, err := js.KeyValue(context.Background(), store.IssuedBucket)
	if err != nil {
		t.Fatal(err)
	}
	return kv
}

// fillIssued records n keys, every third of them twice, and returns the keys in the order written.
func fillIssued(t *testing.T, kv jetstream.KeyValue, n int) []string {
	t.Helper()
	keys := make([]string, n)
	for i := range keys {
		keys[i] = userKey(t)
		if i%3 == 0 {
			putIssued(t, kv, keys[i], "old")
		}
		putIssued(t, kv, keys[i], fmt.Sprint(i))
	}
	return keys
}

// adminAt is an Admin on its own connection to url.
func adminAt(t *testing.T, e *testenv.Env, url string) (*admin.Admin, *nats.Conn) {
	t.Helper()
	nc, err := nats.Connect(url, nats.Timeout(15*time.Second), nats.NoReconnect(), natsauth.UserCredentials(e.AdminCreds))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(nc.Close)
	a, err := admin.New(nc, e.Owner, e.AccountKey())
	if err != nil {
		t.Fatal(err)
	}
	return a, nc
}

// Hundreds of entries are read with a few requests, not one for each entry, and the result is that of single gets.
func TestIssuedReadableManyEntriesFewRequests(t *testing.T) {
	const n = 300
	e, _, js := setup(t)
	ctx := context.Background()
	kv := issuedBucket(t, js)
	keys := fillIssued(t, kv, n)

	var want []store.Issued
	slices.Sort(keys)
	for _, k := range keys {
		got, err := kv.Get(ctx, k)
		if err != nil {
			t.Fatal(err)
		}
		var r store.Issued
		if err := json.Unmarshal(got.Value(), &r); err != nil {
			t.Fatal(err)
		}
		want = append(want, r)
	}

	p := testenv.NewRTTProxy(t, e.URL, 5*time.Millisecond) // a round trip of 10 ms
	a, nc := adminAt(t, e, p.URL())
	watch := e.Conn(t, e.AdminCreds)
	sub, err := watch.SubscribeSync("$JS.API.>")
	if err != nil {
		t.Fatal(err)
	}
	if err := watch.Flush(); err != nil {
		t.Fatal(err)
	}

	start := time.Now()
	recs, present, damaged, err := a.IssuedReadable(ctx)
	took := time.Since(start)
	if err != nil || !present || len(damaged) != 0 {
		t.Fatalf("present %v damaged %v err %v", present, damaged, err)
	}
	if !reflect.DeepEqual(recs, want) {
		t.Errorf("%d records, not the %d that single gets return", len(recs), len(want))
	}

	if err := nc.Flush(); err != nil {
		t.Fatal(err)
	}
	if err := watch.Flush(); err != nil {
		t.Fatal(err)
	}
	count := map[string]int{}
	total := 0
	for {
		m, err := sub.NextMsg(100 * time.Millisecond)
		if errors.Is(err, nats.ErrTimeout) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(m.Subject, store.IssuedStreamName) {
			before, _, _ := strings.Cut(m.Subject, store.IssuedStreamName)
			count[before]++
			total++
		}
	}
	t.Logf("%d entries: %d requests %v in %v", n, total, count, took.Round(time.Millisecond))
	if total == 0 || total > 5 { // the bucket, the stream's start and its end
		t.Errorf("%d requests for %d entries, want at most 5: %v", total, n, count)
	}
}

// Damaged entries among many are reported in key order with their texts, and the rest is read.
func TestIssuedReadableDamagedAmongMany(t *testing.T) {
	_, a, js := setup(t)
	ctx := context.Background()
	kv := issuedBucket(t, js)
	keys := fillIssued(t, kv, 60)
	slices.Sort(keys)
	unreadable, other := keys[40], keys[7]
	if _, err := kv.Put(ctx, unreadable, []byte("{")); err != nil {
		t.Fatal(err)
	}
	if _, err := kv.Put(ctx, other, []byte(`{"public_key":"`+keys[0]+`"}`)); err != nil {
		t.Fatal(err)
	}
	recs, present, damaged, err := a.IssuedReadable(ctx)
	if err != nil || !present || len(recs) != len(keys)-2 {
		t.Fatalf("%d records, present %v, err %v", len(recs), present, err)
	}
	if slices.ContainsFunc(recs, func(r store.Issued) bool { return r.PublicKey == unreadable || r.PublicKey == other }) {
		t.Error("a damaged entry is among the records")
	}
	want := []string{
		"mash: issue record " + other + ": the entry names another key",
		"mash: issue record " + unreadable + ": unreadable entry",
	}
	if len(damaged) != 2 || damaged[0].Error() != want[0] || damaged[1].Error() != want[1] {
		t.Errorf("damaged %v, want %v", damaged, want)
	}
	if recs, present, err := a.Issued(ctx); err == nil || err.Error() != want[0] || !present || recs != nil {
		t.Errorf("Issued: %d records, present %v, err %v", len(recs), present, err)
	}
}

// A bucket with no entry, or with deleted keys only, gives an empty list that is not nil; no bucket gives none.
func TestIssuedReadableEmptyDeletedAndMissing(t *testing.T) {
	_, a, js := setup(t)
	ctx := context.Background()
	kv := issuedBucket(t, js)
	empty := func(what string) {
		t.Helper()
		recs, present, damaged, err := a.IssuedReadable(ctx)
		if err != nil || !present || recs == nil || len(recs) != 0 || damaged != nil {
			t.Errorf("%s: recs %#v present %v damaged %v err %v", what, recs, present, damaged, err)
		}
	}
	empty("new bucket")
	keys := fillIssued(t, kv, 3)
	for _, k := range keys {
		if err := kv.Delete(ctx, k); err != nil {
			t.Fatal(err)
		}
	}
	empty("deleted keys only")
	// A deleted key among others, the last write of the bucket: it is left out and the read still ends.
	left, gone := userKey(t), userKey(t)
	putIssued(t, kv, left, "left")
	putIssued(t, kv, gone, "gone")
	if err := kv.Delete(ctx, gone); err != nil {
		t.Fatal(err)
	}
	if recs, _, _, err := a.IssuedReadable(ctx); err != nil || len(recs) != 1 || recs[0].PublicKey != left {
		t.Errorf("with a deleted key: %+v %v", recs, err)
	}

	a2, _ := initOn(t, testenv.Start(t))
	if recs, present, damaged, err := a2.IssuedReadable(ctx); err != nil || present || recs != nil || damaged != nil {
		t.Errorf("no bucket: recs %#v present %v damaged %v err %v", recs, present, damaged, err)
	}
}

type entryAct int

const (
	passEntry entryAct = iota
	dropEntry          // this one frame is lost
	muteFrom           // this frame and everything the server sends after it is lost
)

// entryProxy is a TCP proxy that asks on, for the n-th consumer delivery (from 1) the server sends, what to do with it.
func entryProxy(t *testing.T, natsURL string, on func(n int) entryAct) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		cl, err := ln.Accept()
		if err != nil {
			return
		}
		sv, err := net.Dial("tcp", strings.TrimPrefix(natsURL, "nats://"))
		if err != nil {
			_ = cl.Close()
			return
		}
		go func() {
			_, _ = io.Copy(sv, cl)
			_ = sv.Close()
		}()
		defer cl.Close()
		r := bufio.NewReader(sv)
		n, mute := 0, false
		for {
			frame, err := r.ReadBytes('\n')
			if err != nil {
				return
			}
			act := passEntry
			if f := strings.Fields(string(frame)); len(f) > 3 && (f[0] == "MSG" || f[0] == "HMSG") {
				size, _ := strconv.Atoi(f[len(f)-1])
				body := make([]byte, size+2)
				if _, err := io.ReadFull(r, body); err != nil {
					return
				}
				if strings.HasPrefix(f[3], "$JS.ACK.") {
					n++
					act = on(n)
				}
				frame = append(frame, body...)
			}
			mute = mute || act == muteFrom
			if mute || act == dropEntry {
				continue
			}
			if _, err := cl.Write(frame); err != nil {
				return
			}
		}
	}()
	return "nats://" + ln.Addr().String()
}

// A context that ends and a connection that closes in the middle of the read are errors, never a short list.
func TestIssuedReadableCutShortIsAnError(t *testing.T) {
	e, _, js := setup(t)
	fillIssued(t, issuedBucket(t, js), 300)
	for _, c := range []struct {
		name string
		cut  func(cancel func(), nc *nats.Conn)
		is   error
	}{
		{"context", func(cancel func(), _ *nats.Conn) { cancel() }, context.Canceled},
		{"connection", func(_ func(), nc *nats.Conn) { nc.Close() }, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			reached := make(chan struct{})
			a, nc := adminAt(t, e, entryProxy(t, e.URL, func(n int) entryAct {
				if n < 100 {
					return passEntry
				}
				if n == 100 {
					close(reached)
				}
				return muteFrom
			}))
			go func() {
				<-reached
				time.Sleep(50 * time.Millisecond) // the entries let through arrive
				c.cut(cancel, nc)
			}()
			recs, present, damaged, err := a.IssuedReadable(ctx)
			if err == nil || recs != nil || damaged != nil || !present {
				t.Fatalf("%d records, present %v, damaged %v, err %v", len(recs), present, damaged, err)
			}
			if !strings.HasPrefix(err.Error(), "mash: issue record bucket: ") || (c.is != nil && !errors.Is(err, c.is)) {
				t.Errorf("err %v", err)
			}
			if c.is == nil && ctx.Err() != nil {
				t.Error("the read noticed the closed connection only when its context ended")
			}
		})
	}
}

// A delivery lost on the way makes the client start its consumer again from there, now with every old revision. The
// client counts those as current entries and gives its end mark too early; the read goes on to the real end.
func TestIssuedReadableLostDeliveryIsComplete(t *testing.T) {
	e, _, js := setup(t)
	kv := issuedBucket(t, js)
	var keys []string
	add := func(revisions int) {
		k := userKey(t)
		keys = append(keys, k)
		for i := range revisions {
			putIssued(t, kv, k, fmt.Sprint(i+1))
		}
	}
	add(1)
	add(1)
	add(40) // its last revision, the third delivery, is the lost one
	for range 7 {
		add(1)
	}
	var sent atomic.Int64
	a, _ := adminAt(t, e, entryProxy(t, e.URL, func(n int) entryAct {
		sent.Store(int64(n))
		if n == 3 {
			return dropEntry
		}
		return passEntry
	}))
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	recs, _, _, err := a.IssuedReadable(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if sent.Load() < 40 {
		t.Fatalf("%d deliveries: the consumer was not started again over the old revisions", sent.Load())
	}
	got := map[string]string{}
	for _, r := range recs {
		got[r.PublicKey] = r.Tags[0]
	}
	if len(recs) != len(keys) || len(got) != len(keys) || got[keys[2]] != "40" {
		t.Errorf("%d records of %d keys, want %d; the key with 40 revisions reads %q", len(recs), len(got), len(keys), got[keys[2]])
	}
}

// Keys written while the record is read appear once each.
func TestIssuedReadableWhileKeysAreWritten(t *testing.T) {
	_, a, js := setup(t)
	kv := issuedBucket(t, js)
	keys := fillIssued(t, kv, 100)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			k := keys[i%len(keys)]
			if _, err := kv.Put(ctx, k, []byte(`{"public_key":"`+k+`","kind":"endpoint"}`)); err != nil {
				t.Error(err)
				return
			}
		}
	}()
	want := slices.Sorted(slices.Values(keys))
	for i := range 30 {
		recs, _, damaged, err := a.IssuedReadable(ctx)
		if err != nil || len(damaged) != 0 {
			t.Errorf("read %d: damaged %v err %v", i, damaged, err)
			break
		}
		got := make([]string, len(recs))
		for j, r := range recs {
			got[j] = r.PublicKey
		}
		if !slices.Equal(got, want) {
			t.Errorf("read %d: %d records, not each of the %d keys once in order", i, len(got), len(want))
			break
		}
	}
	close(stop)
	wg.Wait()
}

// fakeEntry, fakeWatcher and fakeKV give IssuedEntries a stream made by the test.
type fakeEntry struct {
	jetstream.KeyValueEntry
	key        string
	rev, delta uint64
	op         jetstream.KeyValueOp
}

func (e fakeEntry) Key() string                     { return e.key }
func (e fakeEntry) Revision() uint64                { return e.rev }
func (e fakeEntry) Delta() uint64                   { return e.delta }
func (e fakeEntry) Operation() jetstream.KeyValueOp { return e.op }

type fakeWatcher struct {
	updates chan jetstream.KeyValueEntry
	stopped atomic.Bool
}

func (w *fakeWatcher) Updates() <-chan jetstream.KeyValueEntry { return w.updates }
func (w *fakeWatcher) Stop() error                             { w.stopped.Store(true); return nil }

type fakeKV struct {
	jetstream.KeyValue
	w *fakeWatcher
}

func (k fakeKV) WatchAll(context.Context, ...jetstream.WatchOpt) (jetstream.KeyWatcher, error) {
	return k.w, nil
}

func TestIssuedEntriesEndOfStream(t *testing.T) {
	put := func(key string, rev, delta uint64) jetstream.KeyValueEntry {
		return fakeEntry{key: key, rev: rev, delta: delta, op: jetstream.KeyValuePut}
	}
	del := func(key string, rev, delta uint64) jetstream.KeyValueEntry {
		return fakeEntry{key: key, rev: rev, delta: delta, op: jetstream.KeyValueDelete}
	}
	for _, c := range []struct {
		name   string
		stream []jetstream.KeyValueEntry // nil is the end mark
		closed bool                      // the stream closes after the last one; otherwise it goes silent
		want   string                    // key:revision of each entry; "" with fail
		fail   bool
	}{
		{"whole", []jetstream.KeyValueEntry{put("b", 1, 1), put("a", 2, 0), nil}, false, "a:2 b:1", false},
		{"empty", []jetstream.KeyValueEntry{nil}, false, "", false},
		{"closed at once", nil, true, "", true},
		{"closed before the mark", []jetstream.KeyValueEntry{put("a", 1, 1), put("b", 2, 1)}, true, "", true},
		{"closed after the last entry, before the mark", []jetstream.KeyValueEntry{put("a", 1, 0)}, true, "", true},
		{"silent before the mark", []jetstream.KeyValueEntry{put("a", 1, 1)}, false, "", true},
		{"updated meanwhile", []jetstream.KeyValueEntry{put("a", 1, 1), put("b", 2, 1), put("a", 3, 0), nil}, false, "a:3 b:2", false},
		{"deleted meanwhile", []jetstream.KeyValueEntry{put("a", 1, 1), put("b", 2, 1), del("a", 3, 0), nil}, false, "b:2", false},
		{"an older revision again", []jetstream.KeyValueEntry{put("a", 3, 1), put("a", 1, 0), nil}, false, "a:3", false},
		{"mark too early", []jetstream.KeyValueEntry{put("a", 1, 2), nil, put("b", 2, 1), put("c", 3, 0)}, false, "a:1 b:2 c:3", false},
		{"mark too early, then closed", []jetstream.KeyValueEntry{put("a", 1, 2), nil, put("b", 2, 1)}, true, "", true},
		{"mark too early, then silent", []jetstream.KeyValueEntry{put("a", 1, 2), nil}, false, "", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := &fakeWatcher{updates: make(chan jetstream.KeyValueEntry, len(c.stream))}
			for _, e := range c.stream {
				w.updates <- e
			}
			if c.closed {
				close(w.updates)
			} else { // the read goes on taking entries until the channel closes
				t.Cleanup(func() { close(w.updates) })
			}
			limit := 10 * time.Second
			if c.fail && !c.closed {
				limit = 100 * time.Millisecond
			}
			ctx, cancel := context.WithTimeout(context.Background(), limit)
			defer cancel()
			entries, err := admin.IssuedEntries(ctx, fakeKV{w: w})
			if c.fail {
				if err == nil || entries != nil {
					t.Fatalf("%d entries, err %v", len(entries), err)
				}
				if c.closed == errors.Is(err, context.DeadlineExceeded) {
					t.Errorf("err %v", err)
				}
				return
			}
			var got []string
			for _, e := range entries {
				got = append(got, fmt.Sprintf("%s:%d", e.Key(), e.Revision()))
			}
			if err != nil || strings.Join(got, " ") != c.want {
				t.Errorf("%v, err %v, want %s", got, err, c.want)
			}
			if !w.stopped.Load() {
				t.Error("the watcher was not stopped")
			}
		})
	}
}
