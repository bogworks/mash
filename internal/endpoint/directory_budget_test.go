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

// writeReloadBudget is the most direct gets one running endpoint may make for one directory write in a directory of
// records records.
//
// Today a write makes every running endpoint re-read the whole directory (issue #2048). The fix lowers this budget to
// the changed keys; until then it pins today's cost so it cannot grow.
//
// Today's cost: one direct get per key in the directory after the write, which is the records already there plus the
// new one.
func writeReloadBudget(records int) int { return records + 1 }

// One directory write costs each running endpoint at most writeReloadBudget direct gets. The counter sees all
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
	for i := 0; i < budgetEndpoints; i++ {
		ep := eps[i]
		waitFor(t, fmt.Sprintf("endpoint %d to load the directory", i), 30*time.Second, func() bool { return len(ep.Who()) == budgetRecords })
	}
	// enough polls after the loads that no first load is still to come
	s := d.state.Load()
	waitFor(t, "the endpoints to settle", 30*time.Second, func() bool { return d.state.Load() >= s+2*budgetEndpoints })
	g0 := d.gets.Load()

	f.add(t, "new")
	for i := 0; i < budgetEndpoints; i++ {
		ep := eps[i]
		waitFor(t, fmt.Sprintf("endpoint %d to see the new record", i), 30*time.Second, func() bool { return hasName(ep.Who(), "new") })
	}
	// a few more polls, so a second reload for the same write would be counted too
	s = d.state.Load()
	waitFor(t, "polls after the write", 30*time.Second, func() bool { return d.state.Load() >= s+2*budgetEndpoints })

	gets := d.gets.Load() - g0
	if gets < budgetEndpoints { // the counter works: each endpoint made at least one get
		t.Fatalf("direct gets for one write: %d, want at least one per endpoint (%d); the counter saw nothing", gets, budgetEndpoints)
	}
	if limit := int64(budgetEndpoints*writeReloadBudget(budgetRecords) + budgetWriterGets); gets > limit {
		t.Fatalf("direct gets for one write: %d across %d endpoints (%.1f each), budget %d each plus %d for the write (%d in all)",
			gets, budgetEndpoints, float64(gets)/budgetEndpoints, writeReloadBudget(budgetRecords), budgetWriterGets, limit)
	}
	t.Logf("direct gets for one write in a directory of %d: %d across %d endpoints", budgetRecords, gets, budgetEndpoints)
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
