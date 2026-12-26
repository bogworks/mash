package admin_test

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/bogworks/mash/internal/admin"
	"github.com/bogworks/mash/internal/store"
)

// flood writes unsigned entries under key until stop is called, as an endpoint can by having the server store its
// answers there.
func flood(t *testing.T, js jetstream.JetStream, bucket, key string, value []byte) (stop func()) {
	t.Helper()
	quit, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-quit:
				return
			default:
				_, _ = js.Publish(context.Background(), "$KV."+bucket+"."+key, value)
			}
		}
	}()
	return func() { close(quit); <-done }
}

// Unsigned entries of a key in the issue record choose nothing and stop nothing: not the newest, not a full history of
// them, and not a writer that does not stop.
func TestIssuedIgnoresUnsignedEntries(t *testing.T) {
	_, a, js := setup(t)
	ctx := context.Background()
	kv, err := js.KeyValue(ctx, store.IssuedBucket)
	if err != nil {
		t.Fatal(err)
	}
	key, alone := userKey(t), userKey(t)
	if err := a.RecordIssued(ctx, store.Issued{PublicKey: key, Address: "acme.dev.alice", Kind: store.IssuedEndpoint, IssuedAt: "2026-01-01T00:00:00Z"}); err != nil {
		t.Fatal(err)
	}
	put := func(k, value string) {
		t.Helper()
		if _, err := kv.Put(ctx, k, []byte(value)); err != nil {
			t.Fatal(err)
		}
	}
	lie := `{"public_key":"` + key + `","address":"acme.dev.bob","kind":"endpoint","issued_at":"2999-01-01T00:00:00Z","revoked_at":"2026-01-02T00:00:00Z"}`
	put(key, "not json")
	put(key, lie)
	put(alone, `{"public_key":"`+alone+`","address":"acme.dev.eve","kind":"endpoint","issued_at":"2026-01-01T00:00:00Z"}`)

	recs, unsigned, present, err := a.IssuedUnsigned(ctx)
	if err != nil || !present || unsigned != 1 || len(recs) != 1 || recs[0].PublicKey != key || recs[0].Address != "acme.dev.alice" || recs[0].RevokedAt != "" {
		t.Fatalf("%+v unsigned=%d %v %v", recs, unsigned, present, err)
	}
	if r, found, err := a.IssuedByKey(ctx, key); err != nil || !found || r.Address != "acme.dev.alice" {
		t.Errorf("by key: %+v %v %v", r, found, err)
	}
	if _, found, err := a.IssuedByKey(ctx, alone); err != nil || found {
		t.Errorf("a key with a false record only: %v %v", found, err)
	}
	if h, found, err := a.IssuedHistoryByKey(ctx, alone); err != nil || found || h.PushedOut {
		t.Errorf("the history of a key with a false record only: %+v %v %v", h, found, err)
	}
	h, found, err := a.IssuedHistoryByKey(ctx, key)
	if err != nil || !found || h.Revisions != 1 || h.Truncated || h.PushedOut || h.Max.Year() != 2026 {
		t.Errorf("history: %+v %v %v", h, found, err)
	}

	// The administrator's write lands over them and is the record.
	if err := a.MarkRevoked(ctx, key, time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)); err != nil {
		t.Fatal(err)
	}
	if r, _, err := a.IssuedByKey(ctx, key); err != nil || r.RevokedAt != "2026-02-01T00:00:00Z" || r.Address != "acme.dev.alice" {
		t.Errorf("after the mark: %+v %v", r, err)
	}
	if err := a.MarkRevoked(ctx, alone, time.Now()); !errors.Is(err, admin.ErrNotRecorded) {
		t.Errorf("mark of a key with a false record only: %v", err)
	}

	for range store.IssuedHistory - 1 {
		put(key, lie)
	}
	if h, found, err := a.IssuedHistoryByKey(ctx, key); err != nil || !found || h.Revisions != 1 || h.Truncated || !h.PushedOut {
		t.Errorf("one signed record in a full history: %+v %v %v", h, found, err)
	}
	put(key, lie)
	if h, found, err := a.IssuedHistoryByKey(ctx, key); err != nil || found || !h.PushedOut {
		t.Errorf("no signed record left: %+v %v %v", h, found, err)
	}

	stop := flood(t, js, store.IssuedBucket, key, []byte(lie))
	if _, _, err := a.IssuedHistoryByKey(ctx, key); err != nil { // what a removal asks before it cancels the key
		t.Errorf("history under a writer: %v", err)
	}
	stop()
	if err := a.RecordIssued(ctx, store.Issued{PublicKey: key, Address: "acme.dev.alice", Kind: store.IssuedEndpoint, IssuedAt: "2026-03-01T00:00:00Z"}); err != nil {
		t.Errorf("a write after it: %v", err)
	}
}

// max_issued_at says that no older record can hold a later time. So a record written after unsigned entries that may have
// pushed signed ones out does not carry it, and one written after a few of them does.
func TestIssuedMaxAfterUnsignedEntries(t *testing.T) {
	_, a, js := setup(t)
	ctx := context.Background()
	kv, err := js.KeyValue(ctx, store.IssuedBucket)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name       string
		recorded   bool // a signed record, dated ahead, comes first
		oldFormat  bool // it has no max_issued_at
		junk       int
		covered    bool
		wantMaxNow bool // Max is the new record's own time: the record dated ahead is gone
	}{
		{"a few, no record", false, false, 3, true, true},
		{"full, no record", false, false, store.IssuedHistory, false, true},
		{"full, the record pushed out", true, false, store.IssuedHistory, false, true},
		{"full but for the record", true, false, store.IssuedHistory - 1, true, false},
		{"full but for a record with no max", true, true, store.IssuedHistory - 1, false, true},
		{"a few after a record with no max", true, true, 3, true, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			key := userKey(t)
			now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
			ahead := now.Add(1000 * time.Hour)
			if c.oldFormat {
				putOldIssued(t, js, key, ahead)
			} else if c.recorded {
				if err := a.RecordIssued(ctx, store.Issued{PublicKey: key, Address: "x", Kind: store.IssuedEndpoint, IssuedAt: ahead.Format(time.RFC3339)}); err != nil {
					t.Fatal(err)
				}
			}
			for range c.junk {
				if _, err := kv.Put(ctx, key, []byte("junk")); err != nil {
					t.Fatal(err)
				}
			}
			if err := a.RecordIssued(ctx, store.Issued{PublicKey: key, Address: "x", Kind: store.IssuedEndpoint, IssuedAt: now.Format(time.RFC3339)}); err != nil {
				t.Fatal(err)
			}
			h, found, err := a.IssuedHistoryByKey(ctx, key)
			if err != nil || !found || h.Covered != c.covered || h.PushedOut != (c.junk > 3) || h.Max.Equal(now) != c.wantMaxNow {
				t.Errorf("%+v %v %v", h, found, err)
			}
		})
	}
}

// The oldest record of a key is the oldest signed one.
func TestFirstIssuedIgnoresUnsignedEntries(t *testing.T) {
	_, a, js := setup(t)
	ctx := context.Background()
	kv, err := js.KeyValue(ctx, store.IssuedBucket)
	if err != nil {
		t.Fatal(err)
	}
	key := userKey(t)
	junk := func() {
		if _, err := kv.Put(ctx, key, []byte(`{"public_key":"`+key+`","purpose":"probe"}`)); err != nil {
			t.Fatal(err)
		}
	}
	junk()
	if _, found, err := a.FirstIssuedByKey(ctx, key); found || err != nil {
		t.Fatalf("no signed entry: %v %v", found, err)
	}
	for _, p := range []string{store.PurposeRotation, store.PurposeIssue} {
		if err := a.RecordIssued(ctx, store.Issued{PublicKey: key, Address: "x", Kind: store.IssuedEndpoint, Purpose: p}); err != nil {
			t.Fatal(err)
		}
		junk()
	}
	if r, found, err := a.FirstIssuedByKey(ctx, key); !found || err != nil || r.Purpose != store.PurposeRotation {
		t.Errorf("%+v %v %v", r, found, err)
	}
}

// An unsigned entry in the list of retired names keeps the name refused, gives no key, and does not stop the removal of
// the endpoint that has the name.
func TestRetiredIgnoresUnsignedEntries(t *testing.T) {
	ctx := context.Background()
	lies := map[string]string{
		"not json":           "not json",
		"final, another key": `{"owner":"acme","group":"team1","instance":"ops1","user":"UOTHER","retired_at":"2026-01-01T00:00:00Z"}`,
		"pending":            `{"owner":"acme","group":"team1","instance":"ops1","user":"UOTHER","retired_at":"2026-01-01T00:00:00Z","state":"pending"}`,
	}
	for name, lie := range lies {
		t.Run(name, func(t *testing.T) {
			e, a, js := setup(t)
			kv, err := js.KeyValue(ctx, store.RetiredBucket)
			if err != nil {
				t.Fatal(err)
			}
			id, user := provNewForm(t, e, a, "acme", "team1", "ops1")
			if _, err := kv.Put(ctx, id.Flat(), []byte(lie)); err != nil {
				t.Fatal(err)
			}
			if burned, err := a.IsBurned(ctx, id); err != nil || !burned {
				t.Errorf("burned: %v %v", burned, err)
			}
			if s, err := a.RetireState(ctx, id); err != nil || s != admin.RetireUnsigned {
				t.Errorf("state: %q %v", s, err)
			}
			free := epIn(t, "acme", "team1", "ops2")
			if _, err := kv.Put(ctx, free.Flat(), []byte(lie)); err != nil {
				t.Fatal(err)
			}
			_, u2 := e.Mint(t, free)
			_, err = a.Provision(ctx, free, u2, e.Account, "", admin.Meta{})
			wantRetired(t, err, free)
			if strings.Contains(err.Error(), "UOTHER") || strings.Contains(err.Error(), "2026-01-01") {
				t.Errorf("the refusal quotes the entry: %v", err)
			}
			if err := a.DeprovisionIfUser(ctx, free, "UOTHER"); !errors.Is(err, admin.ErrNoRecord) {
				t.Errorf("a removal by key with no record: %v", err)
			}

			stop := flood(t, js, store.RetiredBucket, id.Flat(), []byte(lie))
			revoked := false
			err = a.WithRevoker(func(context.Context, admin.NameLock, string) error { stop(); revoked = true; return nil }).DeprovisionIfUser(ctx, id, user)
			if !revoked {
				stop()
			}
			if err != nil {
				t.Fatalf("removal: %v", err)
			}
			if slices.Contains(dirKeys(t, js), id.Flat()) {
				t.Error("the record is still there")
			}
			wantMarker(t, js, id.Flat(), store.RetiredFinal, user)
			if s, err := a.RetireState(ctx, id); err != nil || s != store.RetiredFinal {
				t.Errorf("state after the removal: %q %v", s, err)
			}
		})
	}
}

// A finished removal leaves a signed final marker over an unsigned entry, and a plain removal of a name whose removal
// stopped half way signs one too.
func TestRetiredMarkerIsSignedOverAnUnsignedOne(t *testing.T) {
	e, a, js := setup(t)
	ctx := context.Background()
	kv, err := js.KeyValue(ctx, store.RetiredBucket)
	if err != nil {
		t.Fatal(err)
	}
	id, user := provNewForm(t, e, a, "acme", "team1", "ops1")
	old, _ := json.Marshal(store.Retired{Owner: "acme", Group: "team1", Instance: "ops1", User: "UOTHER", RetiredAt: "2026-01-01T00:00:00Z"})
	if _, err := kv.Put(ctx, id.Flat(), old); err != nil {
		t.Fatal(err)
	}
	if err := a.Deprovision(ctx, id); err != nil {
		t.Fatal(err)
	}
	wantMarker(t, js, id.Flat(), store.RetiredFinal, user)
	if s, err := a.RetireState(ctx, id); err != nil || s != store.RetiredFinal {
		t.Errorf("state: %q %v", s, err)
	}

	gone := epIn(t, "acme", "team1", "ops2")
	if _, err := kv.Put(ctx, gone.Flat(), old); err != nil {
		t.Fatal(err)
	}
	if err := a.Deprovision(ctx, gone); err != nil {
		t.Fatal(err)
	}
	if m := wantMarker(t, js, gone.Flat(), store.RetiredFinal, ""); m.User != "" {
		t.Errorf("the marker has a key from an unsigned entry: %+v", m)
	}
}
