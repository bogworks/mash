package endpoint

import (
	"context"
	"strings"
	"testing"

	"github.com/bogworks/mash/internal/admin"
	"github.com/bogworks/mash/internal/sap"
)

// A record removed with no marker (a raw message delete) while a new key is added leaves the message count flat. When
// reloadSender learns the new key before the poll's one-message step, the step must not take the insertion for a
// replacement: it returns an error so the full load runs, which drops the removed record.
// NEEDS A NATS SERVER (testenv.Start, in process).
func TestLoadDirectoryNewestLearnedOutsideKeyIsNotAReplacement(t *testing.T) {
	f := newFixture(t, "a", "b")
	a := f.client(t, "a")
	ctx := context.Background()
	if err := a.loadDirectory(ctx); err != nil {
		t.Fatal(err)
	}
	a.mu.RLock()
	_, held := a.dir[tkey("b")]
	n := len(a.learnedOutside)
	a.mu.RUnlock()
	if !held {
		t.Fatal("b is not held after the full load")
	}
	if n != 0 {
		t.Fatalf("learnedOutside holds %d keys after the full load, want 0", n)
	}

	// ghost stands for a record the stream lost with no marker (a raw message delete): the cache still holds it.
	ghost := tkey("ghost")
	a.learn(map[string]recordResult{ghost: {rec: lrRecord(f.users["b"])}})
	f.add(t, "c") // a new key in the same interval
	st, err := a.directoryState(ctx)
	if err != nil {
		t.Fatal(err)
	}
	cur := f.record(t, tkey("c"))
	if !a.reloadSender(sap.SenderHeader{V: 1, User: cur.User, Name: tkey("c")}) {
		t.Fatal("reloadSender did not install c")
	}
	err = a.loadDirectoryNewest(ctx, st.LastSeq, false)
	if err == nil || !strings.Contains(err.Error(), "learned outside the poll") {
		t.Fatalf("the one-message step returned %v, want the learned-outside error", err)
	}
	if err := a.loadDirectory(ctx); err != nil { // what the poller does next
		t.Fatal(err)
	}
	a.mu.RLock()
	_, stillB := a.dir[ghost]
	_, hasC := a.dir[tkey("c")]
	n = len(a.learnedOutside)
	a.mu.RUnlock()
	if stillB {
		t.Error("the record removed with no marker is still trusted after the full load")
	}
	if !hasC {
		t.Error("c is missing after the full load")
	}
	if n != 0 {
		t.Errorf("learnedOutside holds %d keys after the full load, want 0", n)
	}
}

// A held key loaded by a full load is not in learnedOutside, so a replacement of it is still applied by the
// one-message step.
// NEEDS A NATS SERVER (testenv.Start, in process).
func TestLoadDirectoryNewestReplacesAKeyFromTheFullLoad(t *testing.T) {
	f := newFixture(t, "a", "b")
	a := f.client(t, "a")
	ctx := context.Background()
	if err := a.loadDirectory(ctx); err != nil {
		t.Fatal(err)
	}
	role := "reviewer"
	if _, err := f.adm.SetMeta(ctx, taddr("b"), admin.MetaUpdate{Role: &role}); err != nil {
		t.Fatal(err)
	}
	st, err := a.directoryState(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.loadDirectoryNewest(ctx, st.LastSeq, false); err != nil {
		t.Fatalf("a replacement of a key from the full load: %v", err)
	}
	a.mu.RLock()
	got := a.dir[tkey("b")].Role
	a.mu.RUnlock()
	if got != role {
		t.Errorf("b's role = %q, want %q", got, role)
	}
}
