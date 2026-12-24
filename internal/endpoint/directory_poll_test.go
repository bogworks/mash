package endpoint

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/bogworks/mash/internal/admin"
	"github.com/bogworks/mash/internal/store"
	"github.com/bogworks/mash/internal/testenv"
)

// dirTraffic counts the requests on the directory stream, seen by a core subscription of the test's admin connection.
type dirTraffic struct {
	state, filtered, gets atomic.Int64

	mu       sync.Mutex
	bySource map[string]*sourceTraffic // by the reply inbox of the asking connection
}

// sourceTraffic is what one connection asked: its direct gets, and its state requests since the last of them.
type sourceTraffic struct{ gets, idle int }

// settled is how many connections have made at least gets direct gets and then three state requests without one: the
// one that ends a full load, and two polls.
func (d *dirTraffic) settled(gets int) (n int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, s := range d.bySource {
		if s.gets >= gets && s.idle >= 3 {
			n++
		}
	}
	return n
}

// endpointGets is the direct gets so far of each connection that has made at least least of them.
func (d *dirTraffic) endpointGets(least int) map[string]int {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := map[string]int{}
	for src, s := range d.bySource {
		if s.gets >= least {
			out[src] = s.gets
		}
	}
	return out
}

// polledAfter is how many connections in before have made a direct get since, and then at least polls state requests
// without one.
func (d *dirTraffic) polledAfter(before map[string]int, polls int) (n int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for src, gets := range before {
		if s := d.bySource[src]; s != nil && s.gets > gets && s.idle >= polls {
			n++
		}
	}
	return n
}

func (d *dirTraffic) note(reply string, get bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	src := reply[:max(strings.LastIndex(reply, "."), 0)]
	s := d.bySource[src]
	if s == nil {
		s = &sourceTraffic{}
		d.bySource[src] = s
	}
	if get {
		s.gets++
		s.idle = 0
		return
	}
	s.idle++
}

func (d *dirTraffic) snap() [3]int64 {
	return [3]int64{d.state.Load(), d.filtered.Load(), d.gets.Load()}
}

func (f *fixture) watchDirTraffic(t *testing.T) *dirTraffic {
	t.Helper()
	nc := f.e.Conn(t, f.e.AdminCreds)
	d := &dirTraffic{bySource: map[string]*sourceTraffic{}}
	info, get := "$JS.API.STREAM.INFO.KV_"+store.DirectoryBucket, "$JS.API.DIRECT.GET.KV_"+store.DirectoryBucket+"."
	// one subscription, so that one connection's requests are counted in the order it made them
	if _, err := nc.Subscribe("$JS.API.>", func(m *nats.Msg) {
		switch {
		case strings.HasPrefix(m.Subject, get):
			d.gets.Add(1)
			d.note(m.Reply, true)
		case m.Subject != info:
		case strings.Contains(string(m.Data), "subjects_filter"):
			d.filtered.Add(1)
		default:
			d.state.Add(1)
			d.note(m.Reply, false)
		}
	}); err != nil {
		t.Fatal(err)
	}
	if err := nc.Flush(); err != nil {
		t.Fatal(err)
	}
	return d
}

func setPoll(t *testing.T, poll, full time.Duration) {
	t.Helper()
	op, of := DirectoryPoll, DirectoryFullReload
	DirectoryPoll = poll
	if full > 0 {
		DirectoryFullReload = full
	}
	t.Cleanup(func() { DirectoryPoll, DirectoryFullReload = op, of })
}

func waitFor(t *testing.T, what string, within time.Duration, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(within)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out: %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// Bounds for TestDirectoryPollIdleCostsOneStateRequest. None of them depends on how fast the machine is: the lower
// ones are waited for with a deadline, the upper one scales with the time that really passed.
const (
	idlePollInterval  = 100 * time.Millisecond
	idlePollMinWait   = idlePollInterval * 3 / 4 // the shortest wait between two polls (the jitter floor)
	idlePollWindow    = 1500 * time.Millisecond
	idlePollSettle    = 3                // state requests after the endpoint runs before the window opens: the first load is done
	idlePollWantPolls = 8                // polls that must show up after the window opened
	idlePollSlack     = 3                // a poll in flight at a snapshot, and a count delivered a moment late
	idlePollDeadline  = 30 * time.Second // generous: a loaded runner is slow, not wrong
)

// An idle directory costs one small request per poll: no filtered stream info and no direct get after the first load.
// A poll waits at least idlePollMinWait after the one before it, so however slow the machine is, a window that really
// lasted d holds at most d/idlePollMinWait polls (plus slack); a poll that cost more than one request would exceed it.
// How many polls a slow runner fits in the window is not asserted (it only has to keep polling).
func TestDirectoryPollIdleCostsOneStateRequest(t *testing.T) {
	setPoll(t, idlePollInterval, 0)
	f := newFixture(t, "a", "b", "c")
	d := f.watchDirTraffic(t)
	s0 := d.state.Load()
	f.run(t, "a")
	// the first poll (within one interval) reloads once; the polls after it find the state recorded
	waitFor(t, "the first polls to have run", idlePollDeadline, func() bool { return d.state.Load() >= s0+idlePollSettle })
	before, t0 := d.snap(), time.Now()
	time.Sleep(idlePollWindow)
	after, elapsed := d.snap(), time.Since(t0)
	states := after[0] - before[0]
	if limit := int64(elapsed/idlePollMinWait) + idlePollSlack; states > limit {
		t.Fatalf("state requests in %s at a %s poll: %d, more than one per poll (at most %d)", elapsed, idlePollInterval, states, limit)
	}
	waitFor(t, "an idle directory still being polled", idlePollDeadline, func() bool { return d.state.Load() >= before[0]+idlePollWantPolls })
	final := d.snap()
	if final[1] != before[1] || final[2] != before[2] {
		t.Fatalf("an unchanged directory was reloaded: filtered infos %d -> %d, direct gets %d -> %d",
			before[1], final[1], before[2], final[2])
	}
}

func TestDirectoryPollSeesChangeAddAndDelete(t *testing.T) {
	setPoll(t, 100*time.Millisecond, 0)
	f := newFixture(t, "a", "b")
	d := f.watchDirTraffic(t)
	a, _ := f.run(t, "a")
	time.Sleep(500 * time.Millisecond)

	role := "reviewer"
	if _, err := f.adm.SetMeta(context.Background(), taddr("b"), admin.MetaUpdate{Role: &role}); err != nil {
		t.Fatal(err)
	}
	roleOf := func(n string) string {
		for _, p := range a.Who() {
			if p.Record.Instance == n {
				return p.Record.Role
			}
		}
		return "<absent>"
	}
	waitFor(t, "a changed record seen", 3*time.Second, func() bool { return roleOf("b") == "reviewer" })

	g0 := d.gets.Load()
	f.add(t, "c")
	waitFor(t, "an added record seen", 3*time.Second, func() bool { return hasName(a.Who(), "c") })
	if d.gets.Load() == g0 {
		t.Fatal("the add was seen without a reload")
	}
	if err := f.adm.Deprovision(context.Background(), taddr("c")); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "a deleted record gone", 3*time.Second, func() bool { return !hasName(a.Who(), "c") })
	if !hasName(a.Who(), "b") {
		t.Fatal("b must remain")
	}
}

// A directory stream deleted and recreated with the same records is reloaded: its Created (and last time) differ even
// when the message count and last sequence repeat.
func TestDirectoryPollSeesRecreatedStream(t *testing.T) {
	setPoll(t, 100*time.Millisecond, 0)
	f := newFixture(t, "a", "b")
	d := f.watchDirTraffic(t)
	a, _ := f.run(t, "a")
	time.Sleep(500 * time.Millisecond)

	ctx := context.Background()
	js, err := jetstream.New(f.e.Conn(t, f.e.AdminCreds))
	if err != nil {
		t.Fatal(err)
	}
	kv, err := testenv.Directory(ctx, js)
	if err != nil {
		t.Fatal(err)
	}
	keys, err := kv.Keys(ctx)
	if err != nil {
		t.Fatal(err)
	}
	vals := map[string][]byte{}
	for _, k := range keys {
		e, err := kv.Get(ctx, k)
		if err != nil {
			t.Fatal(err)
		}
		vals[k] = e.Value()
	}
	g0 := d.gets.Load() // before the stream is touched: a poll may reload while the records are being put back
	if err := js.DeleteKeyValue(ctx, store.DirectoryBucket); err != nil {
		t.Fatal(err)
	}
	if _, err = js.CreateKeyValue(ctx, store.DirectoryConfig()); err != nil {
		t.Fatal(err)
	}
	if kv, err = testenv.Directory(ctx, js); err != nil {
		t.Fatal(err)
	}
	// b is put back with a changed description, so that seeing it proves the recreated stream's records were
	// installed: b was already cached from the old stream, and the unchanged records would look the same either way.
	const newDesc = "b after the stream was recreated"
	for _, k := range keys {
		v := vals[k]
		var rec map[string]any
		if err := json.Unmarshal(v, &rec); err != nil {
			t.Fatal(err)
		}
		if rec["instance"] == "b" {
			rec["description"] = newDesc
			if v, err = json.Marshal(rec); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := kv.Put(ctx, k, v); err != nil {
			t.Fatal(err)
		}
	}
	// A poll that ran while the stream was being recreated may have reloaded a partial directory, so a raised
	// gets count alone does not mean the final state was loaded. Every state request counted after s1 was sent
	// after the last Put, so it sees the final stream. A poll sends one state request, and a full load sends a
	// second one (the confirm read) before it installs. Polls are sequential, so s1+1 and s1+2 include a poll's
	// own request, the confirm read of its load (if any) follows, and the next poll's request, at most s1+4, is
	// sent after that load was installed.
	s1 := d.state.Load()
	waitFor(t, "a poll after the records were put back has finished reloading", 5*time.Second, func() bool { return d.state.Load() >= s1+4 })
	waitFor(t, "a reload after the stream was recreated", 3*time.Second, func() bool { return d.gets.Load() > g0 })
	waitFor(t, "the recreated directory installed (b's new value)", 3*time.Second, func() bool {
		for _, p := range a.Who() {
			if p.Record.Instance == "b" && p.Record.Description == newDesc {
				return true
			}
		}
		return false
	})
}

// With nothing changing, the forced reload still happens (jittered 0.75x to 1.25x of DirectoryFullReload).
func TestDirectoryPollForcedReload(t *testing.T) {
	setPoll(t, 100*time.Millisecond, 300*time.Millisecond)
	f := newFixture(t, "a", "b")
	d := f.watchDirTraffic(t)
	f.run(t, "a")
	time.Sleep(500 * time.Millisecond)
	g0 := d.gets.Load()
	waitFor(t, "a forced reload with an unchanged state", 4*time.Second, func() bool { return d.gets.Load() > g0 })
	g1 := d.gets.Load()
	waitFor(t, "and another", 4*time.Second, func() bool { return d.gets.Load() > g1 })
}

func setFetchHook(t *testing.T, h func(key string) error) {
	t.Helper()
	fetchRecordHook.Store(&h)
	t.Cleanup(func() { fetchRecordHook.Store(nil) })
}

// A transient failure to read one record is not a successful load: the old record stays, the next poll reloads in
// full (not the forced reload), and the directory converges once the read works.
func TestDirectoryPollTransientFailureKeepsRecordAndRetries(t *testing.T) {
	setPoll(t, 100*time.Millisecond, time.Hour)
	f := newFixture(t, "a", "b")
	d := f.watchDirTraffic(t)
	a, _ := f.run(t, "a")
	waitFor(t, "b known", 3*time.Second, func() bool { return hasName(a.Who(), "b") })
	time.Sleep(500 * time.Millisecond) // the first poll has recorded the state

	var failing atomic.Bool
	failing.Store(true)
	setFetchHook(t, func(key string) error {
		if key == tkey("b") && failing.Load() {
			return errors.New("timeout")
		}
		return nil
	})
	role := "reviewer"
	if _, err := f.adm.SetMeta(context.Background(), taddr("b"), admin.MetaUpdate{Role: &role}); err != nil {
		t.Fatal(err)
	}
	roleOf := func() string {
		for _, p := range a.Who() {
			if p.Record.Instance == "b" {
				return p.Record.Role
			}
		}
		return "<absent>"
	}
	g0 := d.gets.Load()
	waitFor(t, "a reload", 3*time.Second, func() bool { return d.gets.Load() > g0 })
	// The failure repeats at every poll: direct gets keep coming (a full reload each poll, no recorded state) while
	// the old record stays.
	g1 := d.gets.Load()
	time.Sleep(600 * time.Millisecond)
	if d.gets.Load() < g1+3 {
		t.Fatalf("direct gets did not resume at the next polls: %d -> %d", g1, d.gets.Load())
	}
	if r := roleOf(); r == "<absent>" || r == "reviewer" {
		t.Fatalf("b's record after failed reads: role %q (want the old record kept)", r)
	}
	failing.Store(false)
	waitFor(t, "convergence", 3*time.Second, func() bool { return roleOf() == "reviewer" })
	// converged: the state is recorded, so no more direct gets
	time.Sleep(300 * time.Millisecond)
	g2 := d.gets.Load()
	time.Sleep(600 * time.Millisecond)
	if d.gets.Load() != g2 {
		t.Fatalf("still reloading after convergence: %d -> %d", g2, d.gets.Load())
	}
}

// A key that is gone is dropped and is not a failure: no retries.
func TestDirectoryPollDeletedKeyIsNotRetried(t *testing.T) {
	setPoll(t, 100*time.Millisecond, time.Hour)
	f := newFixture(t, "a", "b", "c")
	d := f.watchDirTraffic(t)
	a, _ := f.run(t, "a")
	time.Sleep(500 * time.Millisecond)
	if err := f.adm.Deprovision(context.Background(), taddr("c")); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "c dropped", 3*time.Second, func() bool { return !hasName(a.Who(), "c") })
	time.Sleep(300 * time.Millisecond)
	g := d.gets.Load()
	time.Sleep(600 * time.Millisecond)
	if d.gets.Load() != g {
		t.Fatalf("a deleted key caused retries: %d -> %d", g, d.gets.Load())
	}
}

// installDirectory: a failed key keeps its old record, a gone key is dropped.
func TestInstallDirectoryFailedKeepsGoneDrops(t *testing.T) {
	e := &Endpoint{dir: map[string]store.Record{"x": {Instance: "x", User: "ux"}, "y": {Instance: "y", User: "uy"}}}
	failed := e.installDirectory(map[string]recordResult{
		"x": {err: errors.New("timeout")},
		"y": {err: jetstream.ErrKeyNotFound, gone: true},
		"z": {err: errors.New("timeout")},
	})
	if failed != 2 {
		t.Fatalf("failed = %d", failed)
	}
	if _, ok := e.dir["x"]; !ok {
		t.Fatal("x dropped")
	}
	if _, ok := e.dir["y"]; ok {
		t.Fatal("y kept")
	}
	if e.byUser["ux"] != "x" {
		t.Fatal("byUser")
	}
}

// installDirectory: a key that is not in the new directory loses its presence, so a later record under the same key
// does not appear online on the old record's answers.
func TestInstallDirectoryRemovedKeyClearsPresence(t *testing.T) {
	e := &Endpoint{
		dir:      map[string]store.Record{"x": {Instance: "x", User: "ux"}, "y": {Instance: "y", User: "uy"}},
		lastSeen: map[string]time.Time{"x": time.Now(), "y": time.Now()},
	}
	e.installDirectory(map[string]recordResult{
		"x": {rec: store.Record{Instance: "x", User: "ux"}},
		"y": {err: jetstream.ErrKeyNotFound, gone: true},
	})
	if _, ok := e.lastSeen["y"]; ok {
		t.Fatal("the removed key y kept its presence")
	}
	if _, ok := e.lastSeen["x"]; !ok {
		t.Fatal("the kept key x lost its presence")
	}
	e.installDirectory(map[string]recordResult{}) // x absent from the new directory
	if _, ok := e.lastSeen["x"]; ok {
		t.Fatal("x, left out of the new directory, kept its presence")
	}
}

// A directory value that is not a record of this release (a record of the removed form keyed by a bare name, one under a
// flat key whose mail subject is another's, junk) is absent from the listing, like a deleted key: no error, no special
// text, and the usable records around it are still listed. Nothing here reads or converts it.
func TestUnparseableDirectoryRecordIsSkipped(t *testing.T) {
	f := newFixture(t, "a", "b")
	js, err := jetstream.New(f.e.Conn(t, f.e.AdminCreds))
	if err != nil {
		t.Fatal(err)
	}
	kv, err := testenv.Directory(context.Background(), js)
	if err != nil {
		t.Fatal(err)
	}
	for key, val := range map[string]string{
		"old":             `{"name":"old","owner":"o","agent":"claude-code","agent_token":"cc","user":"U1","mail_subject":"agents.mail.cc.o.old"}`,
		tkey("wrongmail"): `{"owner":"o","group":"dev","instance":"wrongmail","user":"U2","mail_subject":"agents.mail.o.dev.other"}`,
		tkey("nouser"):    `{"owner":"o","group":"dev","instance":"nouser","mail_subject":"` + taddr("nouser").MailSubject() + `"}`,
		"o_dev_junk":      `not json`,
	} {
		if _, err := kv.Put(context.Background(), key, []byte(val)); err != nil {
			t.Fatal(err)
		}
	}
	for opener, open := range map[string]func() (*Endpoint, error){
		"OpenClient": func() (*Endpoint, error) { return OpenClient(context.Background(), f.cfg("a")) },
		"Open":       func() (*Endpoint, error) { return Open(context.Background(), f.cfg("a")) },
	} {
		ep, err := open()
		if err != nil {
			t.Fatalf("%s with unparseable records in the directory: %v", opener, err)
		}
		var got []string
		for _, p := range ep.Who() {
			got = append(got, flatOf(p.Record))
		}
		if want := tkey("a") + "," + tkey("b"); strings.Join(got, ",") != want {
			t.Errorf("%s: listing %v, want %s", opener, got, want)
		}
		ep.Close()
	}
}

// A message at a directory key that no KV client wrote (it was stored with a server's header, or with a status) is
// skipped like a record that cannot be read: a change to another key is still seen, the state is recorded so the polls
// do not go on reloading, and the key is read again once a record is written to it.
func TestDirectoryPollSkipsMessageThatIsNoEntry(t *testing.T) {
	for _, c := range []struct {
		name string
		hdr  nats.Header
		body bool // the record itself, else an empty body
	}{
		{"server header", nats.Header{"Nats-Stream": {"other"}, "Nats-Subject": {"other"}, "Nats-Sequence": {"9999"}, "Nats-Time-Stamp": {"2026-01-01T00:00:00Z"}}, true},
		{"batch header", nats.Header{"Nats-Num-Pending": {"0"}}, true},
		{"status 404", nats.Header{"Status": {"404"}}, false},
		{"status 408", nats.Header{"Status": {"408"}}, false},
		{"status 503", nats.Header{"Status": {"503"}}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			ctx := context.Background()
			setPoll(t, 100*time.Millisecond, time.Hour)
			f := newFixture(t, "a", "b", "c")
			d := f.watchDirTraffic(t)
			a, _ := f.run(t, "a")
			waitFor(t, "b known", 3*time.Second, func() bool { return hasName(a.Who(), "b") })
			time.Sleep(500 * time.Millisecond) // the first poll has recorded the state

			nc := f.e.Conn(t, f.e.AdminCreds)
			js, err := jetstream.New(nc)
			if err != nil {
				t.Fatal(err)
			}
			kv, err := testenv.Directory(ctx, js)
			if err != nil {
				t.Fatal(err)
			}
			rec, err := kv.Get(ctx, tkey("b"))
			if err != nil {
				t.Fatal(err)
			}
			m := &nats.Msg{Subject: "$KV." + store.DirectoryBucket + "." + tkey("b"), Header: c.hdr}
			if c.body {
				m.Data = rec.Value()
			}
			if _, err := js.PublishMsg(ctx, m); err != nil {
				t.Fatal(err)
			}
			waitFor(t, "b skipped", 3*time.Second, func() bool { return !hasName(a.Who(), "b") })

			role := "reviewer"
			if _, err := f.adm.SetMeta(ctx, taddr("c"), admin.MetaUpdate{Role: &role}); err != nil {
				t.Fatal(err)
			}
			waitFor(t, "a later change to c seen", 3*time.Second, func() bool {
				for _, p := range a.Who() {
					if p.Record.Instance == "c" {
						return p.Record.Role == role
					}
				}
				return false
			})
			time.Sleep(300 * time.Millisecond)
			g := d.gets.Load()
			time.Sleep(600 * time.Millisecond)
			if d.gets.Load() != g {
				t.Fatalf("the skipped key caused reloads: %d -> %d", g, d.gets.Load())
			}
			if _, err := kv.Put(ctx, tkey("b"), rec.Value()); err != nil {
				t.Fatal(err)
			}
			waitFor(t, "b back once its record is written", 3*time.Second, func() bool { return hasName(a.Who(), "b") })
		})
	}
}
