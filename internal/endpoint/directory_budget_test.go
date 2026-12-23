package endpoint

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/bogworks/mash/internal/store"
)

const (
	budgetRecords   = 20 // records in the directory before the write
	budgetEndpoints = 3  // running endpoints polling it
	budgetPoll      = 100 * time.Millisecond
	// the admin that writes the record reads it back once (one direct get), and the counter sees that too
	budgetWriterGets = 1
)

// writeReloadBudget is the most direct gets one running endpoint may make for one directory write.
//
// One write costs each running endpoint one direct get, of the newest record (issue #2048).
func writeReloadBudget() int { return 1 }

// One directory write costs each running endpoint at most writeReloadBudget direct gets (and no filtered stream info). The counter sees all
// endpoints together, so the total is checked against the budget times the number of endpoints, plus the writer's own read.
func TestDirectoryWriteBudget(t *testing.T) {
	// no forced reload within the test: only the write can cause a reload
	setPoll(t, budgetPoll, time.Hour)
	// Only the running endpoints are provisioned (each provision makes an inbox stream, and the test server's storage
	// holds few of them); the other records are put in the directory directly.
	f := newFixture(t, "n00", "n01", "n02")
	putFillerRecords(t, f, budgetRecords-budgetEndpoints)
	d := f.watchDirTraffic(t)

	eps := make([]*Endpoint, budgetEndpoints)
	for i := 0; i < budgetEndpoints; i++ {
		eps[i], _ = f.run(t, fmt.Sprintf("n%02d", i))
	}
	waitLoaded(t, d, eps)
	g0, before := d.gets.Load(), d.endpointGets(2*budgetRecords)

	f.add(t, "new")
	for i := 0; i < budgetEndpoints; i++ {
		ep := eps[i]
		waitFor(t, fmt.Sprintf("endpoint %d to see the new record", i), 30*time.Second, func() bool { return hasName(ep.Who(), "new") })
	}
	// two more polls by each endpoint, so a second reload for the same write would be counted too
	waitPolledAfter(t, d, before)

	gets := d.gets.Load() - g0
	if gets < budgetEndpoints { // the counter works: each endpoint made at least one get
		t.Fatalf("direct gets for one write: %d, want at least one per endpoint (%d); the counter saw nothing", gets, budgetEndpoints)
	}
	if limit := int64(budgetEndpoints*writeReloadBudget() + budgetWriterGets); gets > limit {
		t.Fatalf("direct gets for one write: %d across %d endpoints (%.1f each), budget %d each plus %d for the write (%d in all)",
			gets, budgetEndpoints, float64(gets)/budgetEndpoints, writeReloadBudget(), budgetWriterGets, limit)
	}
	t.Logf("direct gets for one write in a directory of %d: %d across %d endpoints", budgetRecords, gets, budgetEndpoints)
}

// waitLoaded waits until each endpoint has made both of its full loads, one when it opens and one at its first poll, and
// has then polled twice without a get. The first poll can come late on a busy machine, whatever the others have polled by
// then, so each endpoint is judged by its own requests: a load still to come would be counted as the cost of the write.
// Each must also hold every record: the counts alone would pass a load that fetched a record and lost it.
func waitLoaded(t *testing.T, d *dirTraffic, eps []*Endpoint) {
	t.Helper()
	waitFor(t, "every endpoint to have loaded the directory twice and settled", 30*time.Second, func() bool {
		return d.settled(2*budgetRecords) == budgetEndpoints
	})
	for i, ep := range eps {
		if n := len(ep.Who()); n != budgetRecords {
			t.Fatalf("endpoint %d holds %d records after its loads, want %d", i, n, budgetRecords)
		}
	}
}

// waitPolledAfter waits until each endpoint in before (its direct gets before a change) has made a get since, and then
// polled twice without one. Each is judged by its own requests: polls of all of them together can all come from two fast
// endpoints, and a second reload by the third would then come after the gets are read.
func waitPolledAfter(t *testing.T, d *dirTraffic, before map[string]int) {
	t.Helper()
	if len(before) != budgetEndpoints {
		t.Fatalf("connections that made the full loads: %d, want %d", len(before), budgetEndpoints)
	}
	waitFor(t, "every endpoint to have polled twice after its get for the change", 30*time.Second, func() bool {
		return d.polledAfter(before, 3) == budgetEndpoints // a third request says the second poll is done
	})
}

// budgetRun starts budgetEndpoints running endpoints on a directory of budgetRecords records and waits until each has
// loaded it, at its opening and at its first poll. It returns the endpoints, the traffic counter and the admin's KV handle.
func budgetRun(t *testing.T) ([]*Endpoint, *dirTraffic, jetstream.KeyValue) {
	t.Helper()
	setPoll(t, budgetPoll, time.Hour)
	f := newFixture(t, "n00", "n01", "n02")
	putFillerRecords(t, f, budgetRecords-budgetEndpoints)
	d := f.watchDirTraffic(t)
	eps := make([]*Endpoint, budgetEndpoints)
	for i := range eps {
		eps[i], _ = f.run(t, fmt.Sprintf("n%02d", i))
	}
	waitLoaded(t, d, eps)
	js, err := jetstream.New(f.e.Conn(t, f.e.AdminCreds))
	if err != nil {
		t.Fatal(err)
	}
	kv, err := js.KeyValue(context.Background(), store.DirectoryBucket)
	if err != nil {
		t.Fatal(err)
	}
	return eps, d, kv
}

// A delete of one record costs each running endpoint one direct get (the delete marker), and the record is gone from
// every endpoint's directory.
func TestDirectoryDeleteBudget(t *testing.T) {
	eps, d, kv := budgetRun(t)
	g0, before := d.gets.Load(), d.endpointGets(2*budgetRecords)
	if err := kv.Delete(context.Background(), tkey("filler00")); err != nil {
		t.Fatal(err)
	}
	for i, ep := range eps {
		waitFor(t, fmt.Sprintf("endpoint %d to drop the deleted record", i), 30*time.Second, func() bool {
			return len(ep.Who()) == budgetRecords-1 && !hasName(ep.Who(), "filler00")
		})
	}
	waitPolledAfter(t, d, before)
	gets := d.gets.Load() - g0
	if gets < budgetEndpoints || gets > int64(budgetEndpoints*writeReloadBudget()) {
		t.Fatalf("direct gets for one delete: %d across %d endpoints, want %d each", gets, budgetEndpoints, writeReloadBudget())
	}
	t.Logf("direct gets for one delete in a directory of %d: %d across %d endpoints", budgetRecords, gets, budgetEndpoints)
}

// A delete that the one-message path applies also drops the key's presence.
func TestDirectoryDeleteClearsPresence(t *testing.T) {
	eps, _, kv := budgetRun(t)
	ep := eps[0]
	key := tkey("filler00")
	ep.mu.Lock()
	ep.lastSeen[key] = time.Now()
	ep.mu.Unlock()
	if err := kv.Delete(context.Background(), key); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the endpoint to drop the deleted record", 30*time.Second, func() bool { return !hasName(ep.Who(), "filler00") })
	ep.mu.RLock()
	_, ok := ep.lastSeen[key]
	ep.mu.RUnlock()
	if ok {
		t.Fatal("the deleted key kept its presence")
	}
}

// Two writes that land within one poll move the stream by two messages: the endpoints fall back to the full reload and
// still see both.
func TestDirectoryTwoWritesInOnePollConverge(t *testing.T) {
	eps, _, kv := budgetRun(t)
	// Both puts go out back to back, so a poll sees both or one at a time; either way every endpoint must end with both.
	for _, name := range []string{"twoa", "twob"} {
		val := fmt.Sprintf(`{"owner":%q,"group":%q,"instance":%q,"user":"U%s","mail_subject":%q}`,
			taddr(name).Owner, taddr(name).Group, name, name, taddr(name).MailSubject())
		if _, err := kv.Put(context.Background(), tkey(name), []byte(val)); err != nil {
			t.Fatal(err)
		}
	}
	for i, ep := range eps {
		waitFor(t, fmt.Sprintf("endpoint %d to see both records", i), 30*time.Second, func() bool {
			return hasName(ep.Who(), "twoa") && hasName(ep.Who(), "twob") && len(ep.Who()) == budgetRecords+2
		})
	}
}

// putRecord puts a valid directory record for an endpoint that does not exist.
func putRecord(t *testing.T, kv jetstream.KeyValue, name string) {
	t.Helper()
	val := fmt.Sprintf(`{"owner":%q,"group":%q,"instance":%q,"user":"U%s","mail_subject":%q}`,
		taddr(name).Owner, taddr(name).Group, name, name, taddr(name).MailSubject())
	if _, err := kv.Put(context.Background(), tkey(name), []byte(val)); err != nil {
		t.Fatal(err)
	}
}

// F1: the stream moves by one message and the count is as it was, but the newest message is a new key and a record
// we hold is gone. The directory holds the endpoint's own record and X; X's message is purged (Msgs 2 -> 1) and a new
// key B is put (Msgs 1 -> 2, LastSeq +1). The newest message does not explain the count, so the endpoint reloads in
// full and drops X. Whether a poll sees the purge alone or both, X must be gone and B present at the end.
func TestDirectoryRemovedRecordNotKeptByNewKey(t *testing.T) {
	setPoll(t, 300*time.Millisecond, time.Hour)
	f := newFixture(t, "n00")
	putFillerRecords(t, f, 1) // X is filler00
	ep, _ := f.run(t, "n00")
	waitFor(t, "the endpoint to load the directory", 30*time.Second, func() bool { return len(ep.Who()) == 2 && hasName(ep.Who(), "filler00") })
	js, err := jetstream.New(f.e.Conn(t, f.e.AdminCreds))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	kv, err := js.KeyValue(ctx, store.DirectoryBucket)
	if err != nil {
		t.Fatal(err)
	}
	st, err := js.Stream(ctx, "KV_"+store.DirectoryBucket)
	if err != nil {
		t.Fatal(err)
	}
	// let the polling settle so the purge and the put are the next change
	time.Sleep(2 * budgetPoll)
	if err := st.Purge(ctx, jetstream.WithPurgeSubject("$KV."+store.DirectoryBucket+"."+tkey("filler00"))); err != nil {
		t.Fatal(err)
	}
	putRecord(t, kv, "newb")
	waitFor(t, "the endpoint to drop X and see B", 30*time.Second, func() bool {
		w := ep.Who()
		return !hasName(w, "filler00") && hasName(w, "newb") && hasName(w, "n00") && len(w) == 2
	})
	ep.mu.Lock()
	_, byUser := ep.byUser["UFILLER00"]
	ep.mu.Unlock()
	if byUser {
		t.Fatal("X is still in the user lookup")
	}
}

// F1, the reviewer's case: the whole stream is purged and one record is put, so the count is one again and LastSeq is
// one higher. The directory held the endpoint's own record and X; B is the only record left.
func TestDirectoryPurgedStreamThenOnePutDropsAll(t *testing.T) {
	setPoll(t, 300*time.Millisecond, time.Hour)
	f := newFixture(t, "n00")
	putFillerRecords(t, f, 1)
	ep, _ := f.run(t, "n00")
	waitFor(t, "the endpoint to load the directory", 30*time.Second, func() bool { return len(ep.Who()) == 2 })
	js, err := jetstream.New(f.e.Conn(t, f.e.AdminCreds))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	kv, err := js.KeyValue(ctx, store.DirectoryBucket)
	if err != nil {
		t.Fatal(err)
	}
	st, err := js.Stream(ctx, "KV_"+store.DirectoryBucket)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(2 * budgetPoll)
	if err := st.Purge(ctx); err != nil {
		t.Fatal(err)
	}
	putRecord(t, kv, "newb")
	waitFor(t, "the endpoint to hold only B", 30*time.Second, func() bool {
		w := ep.Who()
		return len(w) == 1 && hasName(w, "newb")
	})
}

// putFillerRecords puts n directory records for endpoints that do not exist, valid enough to be loaded and listed.
func putFillerRecords(t *testing.T, f *fixture, n int) {
	t.Helper()
	js, err := jetstream.New(f.e.Conn(t, f.e.AdminCreds))
	if err != nil {
		t.Fatal(err)
	}
	kv, err := js.KeyValue(context.Background(), store.DirectoryBucket)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < n; i++ {
		name := fmt.Sprintf("filler%02d", i)
		val := fmt.Sprintf(`{"owner":%q,"group":%q,"instance":%q,"user":"UFILLER%02d","mail_subject":%q}`,
			taddr(name).Owner, taddr(name).Group, name, i, taddr(name).MailSubject())
		if _, err := kv.Put(context.Background(), tkey(name), []byte(val)); err != nil {
			t.Fatal(err)
		}
	}
}
