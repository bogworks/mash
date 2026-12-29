package endpoint

import (
	"context"
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bogworks/mash/internal/config"
	"github.com/bogworks/mash/internal/delivery"
	"github.com/bogworks/mash/internal/spool"
	"github.com/nats-io/nats.go/jetstream"
)

// A late bind that is still waiting for the spool lock ends with the deliver loop, not only with its caller's context:
// the loop ends when the name goes to another serve, and Run does not wait for a bind nobody may make any more.
func TestPendingSpoolBindEndsWithTheDeliverLoop(t *testing.T) {
	t.Parallel()
	f := newFixture(t, "a")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ep, err := Open(ctx, f.cfg("a"))
	if err != nil {
		t.Fatal(err)
	}
	sp := spool.Spool{Dir: filepath.Join(t.TempDir(), "spool")}
	if err := sp.Init(); err != nil {
		t.Fatal(err)
	}
	unlock, err := sp.Lock()
	if err != nil {
		t.Fatal(err)
	}
	unlock = sync.OnceFunc(unlock)
	done := make(chan struct{})
	go func() { _ = ep.Run(ctx, (&events{}).deliver); close(done) }()
	t.Cleanup(func() { cancel(); unlock(); <-done; ep.Close() })
	res := make(chan error, 1)
	ep.Delivery().SpoolReq <- delivery.SpoolBind{Ctx: context.Background(), S: sp, Res: res} // the loop has it
	cancel()
	select {
	case err := <-res:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("bind = %v, want canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the bind still waits after the loop's context ended")
	}
}

// A late bind made after the name went to another serve changes nothing in the spool: its waiting mail, its owner
// record and its stream identity stay as the holder left them.
func TestSpoolBindWithoutTheNameLeavesTheSpool(t *testing.T) {
	t.Parallel()
	f := newFixture(t, "a")
	f.state = t.TempDir()
	ep, err := Open(context.Background(), f.cfg("a"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ep.Close() })
	sp := holdersSpool(t, f.cfg("a"))
	before := files(t, sp.Dir)
	ep.leaseGone.Store(true) // another serve took the name
	lateBindRefused(t, ep, sp, before)
}

// A late bind reads the lease afresh: a name confirmed held a moment ago, and taken by another since, does not pass on
// the cached confirmation.
func TestLateSpoolBindReadsTheLeaseAfresh(t *testing.T) {
	t.Parallel()
	f := newFixture(t, "a")
	f.state = t.TempDir()
	ep, err := Open(context.Background(), f.cfg("a"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ep.Close() })
	sp := holdersSpool(t, f.cfg("a"))
	before := files(t, sp.Dir)
	if !ep.mayAck(delivery.Pending{}) {
		t.Fatal("the name is not confirmed held")
	}
	kv, _, _ := ep.heldLease()
	ep.live.mu.Lock()
	ep.live.at = time.Now().Add(time.Hour) // the confirmation stays inside its window, however slow this run is
	ep.live.get = func(ctx context.Context, key string) (jetstream.KeyValueEntry, error) {
		cur, err := kv.Get(ctx, key)
		return takenEntry{cur}, err
	}
	ep.live.mu.Unlock()
	if !ep.mayAck(delivery.Pending{}) || ep.leaseGone.Load() {
		t.Fatal("the confirmation must be cached, and the takeover not yet noticed")
	}
	lateBindRefused(t, ep, sp, before)
}

// takenEntry is a lease key that another serve now holds.
type takenEntry struct{ jetstream.KeyValueEntry }

func (takenEntry) Value() []byte { return []byte(`{"instance_id":"another"}`) }

// holdersSpool is the spool of cfg's endpoint as the serve that holds the name left it.
func holdersSpool(t *testing.T, cfg config.Config) spool.Spool {
	t.Helper()
	dir, err := SpoolDir(cfg)
	if err != nil {
		t.Fatal(err)
	}
	sp := spool.Spool{Dir: dir}
	if err := sp.Init(); err != nil {
		t.Fatal(err)
	}
	if err := sp.BindStream("", "the holder's stream"); err != nil {
		t.Fatal(err)
	}
	if err := sp.Own(`{"session":"holder"}`); err != nil {
		t.Fatal(err)
	}
	if err := sp.Put(spool.Entry{Seq: 7, Body: []byte("the holder's")}); err != nil {
		t.Fatal(err)
	}
	return sp
}

// lateBindRefused binds sp as the deliver loop does for a late bind, which must fail and leave sp as before.
func lateBindRefused(t *testing.T, ep *Endpoint, sp spool.Spool, before map[string]string) {
	t.Helper()
	res := make(chan error, 1)
	ep.Delivery().ServeBind(context.Background(),
		delivery.SpoolBind{Ctx: context.Background(), S: sp, Owner: `{"session":"late"}`, FromStart: true, Res: res})
	err := <-res
	after := files(t, sp.Dir)
	delete(after, ".lock") // the lock the check is made under
	delete(before, ".lock")
	if !maps.Equal(before, after) {
		t.Errorf("spool changed:\nbefore %v\nafter  %v", before, after)
	}
	if err == nil {
		t.Error("a bind without the name succeeded")
	}
}

// files is the content of each file under dir, by its path there.
func files(t *testing.T, dir string) map[string]string {
	t.Helper()
	m := map[string]string{}
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := os.ReadFile(p)
		m[strings.TrimPrefix(p, dir+"/")] = string(b)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return m
}
