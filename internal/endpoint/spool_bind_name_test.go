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

	"github.com/bogworks/mash/internal/delivery"
	"github.com/bogworks/mash/internal/spool"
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

// A bind made after the name went to another serve changes nothing in the spool: its waiting mail, its owner record and
// its stream identity stay as the holder left them.
func TestSpoolBindWithoutTheNameLeavesTheSpool(t *testing.T) {
	t.Parallel()
	f := newFixture(t, "a")
	ep, err := Open(context.Background(), f.cfg("a"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ep.Close() })
	sp := spool.Spool{Dir: filepath.Join(t.TempDir(), "spool")}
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
	before := files(t, sp.Dir)
	ep.leaseGone.Store(true) // another serve took the name
	if err := ep.Delivery().SetSpool(sp, `{"session":"late"}`); err == nil {
		t.Fatal("a bind without the name succeeded")
	}
	after := files(t, sp.Dir)
	delete(after, ".lock") // the lock the check is made under
	delete(before, ".lock")
	if !maps.Equal(before, after) {
		t.Fatalf("spool changed:\nbefore %v\nafter  %v", before, after)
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
