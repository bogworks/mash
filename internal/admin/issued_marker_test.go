package admin_test

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/bogworks/mash/internal/admin"
	"github.com/bogworks/mash/internal/store"
)

// setIssuedStream rewrites the issue stream's history limit and its marker ("" removes the marker), the way an older
// deployment's bucket looks.
func setIssuedStream(t *testing.T, js jetstream.JetStream, limit int, marker string) {
	t.Helper()
	sc := issuedStreamConfig(t, js)
	md := map[string]string{}
	for k, v := range sc.Metadata {
		md[k] = v
	}
	if marker == "" {
		delete(md, store.IssuedMarkerKey)
	} else {
		md[store.IssuedMarkerKey] = marker
	}
	sc.Metadata = md
	sc.MaxMsgsPerSubject = int64(limit)
	if _, err := js.UpdateStream(context.Background(), sc); err != nil {
		t.Fatal(err)
	}
}

func issuedStreamInfo(t *testing.T, js jetstream.JetStream) *jetstream.StreamInfo {
	t.Helper()
	s, err := js.Stream(context.Background(), store.IssuedStreamName)
	if err != nil {
		t.Fatal(err)
	}
	info, err := s.Info(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return info
}

func issuedStreamConfig(t *testing.T, js jetstream.JetStream) jetstream.StreamConfig {
	t.Helper()
	return issuedStreamInfo(t, js).Config
}

func issuedLastSeq(t *testing.T, js jetstream.JetStream) uint64 {
	t.Helper()
	return issuedStreamInfo(t, js).State.LastSeq
}

func recordN(t *testing.T, a *admin.Admin, key string, n int) {
	t.Helper()
	for i := 0; i < n; i++ {
		if err := a.RecordIssued(context.Background(), store.Issued{PublicKey: key, Address: "x", Kind: store.IssuedEndpoint, IssuedAt: "2026-01-01T00:00:00Z"}); err != nil {
			t.Fatal(err)
		}
	}
}

func TestCreateIssuedBucketWritesTheFullMarker(t *testing.T) {
	_, _, js := setup(t)
	c := issuedStreamConfig(t, js)
	if c.Metadata[store.IssuedMarkerKey] != "full" || !c.DenyDelete || !c.DenyPurge {
		t.Fatalf("config %+v", c)
	}
}

// Whether a key's retained history is provably complete follows the bucket's marker. Each case writes `before`
// revisions while the bucket keeps 8 and has no marker, sets the limit and marker (raised:8:SEQ takes the stream's
// last sequence at that moment), then writes `more`.
func TestIssuedHistoryByKeyMarkerStates(t *testing.T) {
	ctx := context.Background()
	type tcase struct {
		name         string
		marker       string
		before, more int
		wantErr      bool
	}
	cases := []tcase{
		{"full marker", "full", 30, 0, false},
		{"raised, fewer than N before the raise", "raised:8:SEQ", 5, 20, false},
		{"raised, exactly N before the raise", "raised:8:SEQ", 8, 0, true},
		{"raised, more than N written before, some evicted", "raised:8:SEQ", 12, 3, true},
		{"no marker, 7 revisions", "", 7, 0, false},
		{"no marker, 8 revisions", "", 8, 0, true},
		{"unreadable marker", "raised:x", 2, 0, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, a, js := setup(t)
			key := userKey(t)
			setIssuedStream(t, js, 8, "") // an old bucket: 8 revisions, no marker
			recordN(t, a, key, tc.before)
			marker := tc.marker
			if marker == "raised:8:SEQ" {
				marker = store.IssuedMarkerRaised(8, issuedLastSeq(t, js))
			}
			setIssuedStream(t, js, store.IssuedHistory, marker)
			recordN(t, a, key, tc.more)
			got, found, err := a.IssuedHistoryByKey(ctx, key)
			if tc.wantErr {
				var inc *admin.IncompleteHistoryError
				if !errors.As(err, &inc) || found {
					t.Fatalf("want an incomplete-history error, got %+v found=%v err=%v", got, found, err)
				}
				return
			}
			if err != nil || !found {
				t.Fatalf("%+v found=%v err=%v", got, found, err)
			}
		})
	}
}

// Unsigned entries that filled a history before it was raised may have pushed out signed ones too.
func TestIssuedHistoryByKeyUnsignedBeforeTheRaise(t *testing.T) {
	ctx := context.Background()
	for unsigned, want := range map[int]bool{6: false, 7: true, 8: true} {
		_, a, js := setup(t)
		key := userKey(t)
		setIssuedStream(t, js, 8, "")
		recordN(t, a, key, 1)
		for range unsigned {
			if _, err := js.Publish(ctx, "$KV."+store.IssuedBucket+"."+key, []byte("{}")); err != nil {
				t.Fatal(err)
			}
		}
		setIssuedStream(t, js, store.IssuedHistory, store.IssuedMarkerRaised(8, issuedLastSeq(t, js)))
		if h, found, err := a.IssuedHistoryByKey(ctx, key); err != nil || found != (unsigned < 8) || h.PushedOut != want {
			t.Errorf("%d unsigned: %+v %v %v", unsigned, h, found, err)
		}
	}
}

// Unsigned entries that filled a history before it was raised hide what the record said of the key: a key that somebody
// supplies is refused then, also when the raised history has room again.
func TestAKeyHiddenBeforeTheRaiseIsRefused(t *testing.T) {
	ctx := context.Background()
	for unsigned, want := range map[int]bool{7: false, 8: true} {
		_, a, js := setup(t)
		key := userKey(t)
		setIssuedStream(t, js, 8, "")
		junk := func(n int) {
			for range n {
				if _, err := js.Publish(ctx, "$KV."+store.IssuedBucket+"."+key, []byte("{}")); err != nil {
					t.Fatal(err)
				}
			}
		}
		junk(unsigned)
		setIssuedStream(t, js, store.IssuedHistory, store.IssuedMarkerRaised(8, issuedLastSeq(t, js)))
		junk(3)
		if full, err := a.IssuedHistoryFull(ctx, key); err != nil || full != want {
			t.Errorf("%d unsigned: full %v %v", unsigned, full, err)
		}
		if _, keys, _, err := a.IssuedUnsignedKeys(ctx); err != nil || len(keys) != 1 || keys[0].Full != want {
			t.Errorf("%d unsigned: the list %+v %v", unsigned, keys, err)
		}
		err := a.RecordIssuedGiven(ctx, store.Issued{PublicKey: key, Address: "x", Kind: store.IssuedEndpoint})
		if errors.Is(err, store.ErrKeyHistoryFull) != want || !want && err != nil {
			t.Errorf("%d unsigned: the write: %v", unsigned, err)
		}
	}
}

// An entry that comes while a key's entries are read may push out one that was not read yet: the history then counts as
// pushed out. It is not read again.
func TestIssuedHistoryUnderAWriter(t *testing.T) {
	_, a, js := setup(t)
	ctx := context.Background()
	signed, unsigned := userKey(t), userKey(t)
	recordN(t, a, signed, 1)
	put := func(key string) {
		if _, err := js.Publish(ctx, "$KV."+store.IssuedBucket+"."+key, []byte("{}")); err != nil {
			t.Error(err)
		}
	}
	put(signed)
	put(unsigned)
	check := func(want bool) {
		t.Helper()
		for _, key := range []string{signed, unsigned} {
			if h, found, err := a.IssuedHistoryByKey(ctx, key); err != nil || found != (key == signed) || h.PushedOut != want {
				t.Errorf("history: %+v %v %v, want PushedOut %v", h, found, err, want)
			}
		}
		if _, keys, _, err := a.IssuedUnsignedKeys(ctx); err != nil || len(keys) != 1 || keys[0].Full != want {
			t.Errorf("the list: %+v %v, want Full %v", keys, err, want)
		}
	}
	check(false)
	var reads atomic.Int32
	prev := admin.SetIssuedScanned(func(key string) { reads.Add(1); put(key) })
	t.Cleanup(func() { admin.SetIssuedScanned(prev) })
	check(true)
	if n := reads.Load(); n > 4 {
		t.Errorf("%d reads", n)
	}
	admin.SetIssuedScanned(prev)
	check(false)
}

// An older mashctl signed no entry. When its clock stood ahead at an issue, the entry says so, and the signed ones that
// came later do not: the history counts as pushed out until that time is past. Its ordinary entries change nothing, even
// when they are later than the signed one, and neither does an entry without a time.
func TestAnUnsignedIssueDatedAhead(t *testing.T) {
	_, a, js := setup(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	for name, c := range map[string]struct {
		unsigned []string
		want     bool
	}{
		"ahead":              {[]string{now.Add(24 * time.Hour).Format(time.RFC3339), now.Add(-2 * time.Hour).Format(time.RFC3339)}, true},
		"ordinary":           {[]string{now.Add(-2 * time.Hour).Format(time.RFC3339), now.Add(-time.Hour + 2*time.Second).Format(time.RFC3339)}, false},
		"no time to be read": {[]string{"", "tomorrow"}, false},
	} {
		key := userKey(t)
		for _, at := range c.unsigned {
			if _, err := js.Publish(ctx, "$KV."+store.IssuedBucket+"."+key, []byte(`{"public_key":"`+key+`","issued_at":"`+at+`"}`)); err != nil {
				t.Fatal(err)
			}
		}
		if h, found, err := a.IssuedHistoryByKey(ctx, key); err != nil || found || h.PushedOut != c.want {
			t.Errorf("%s, nothing signed: %+v %v %v", name, h, found, err)
		}
		if err := a.RecordIssued(ctx, store.Issued{PublicKey: key, Address: "x", Kind: store.IssuedEndpoint, IssuedAt: now.Add(-time.Hour).Format(time.RFC3339)}); err != nil {
			t.Fatal(err)
		}
		h, found, err := a.IssuedHistoryByKey(ctx, key)
		if err != nil || !found || h.PushedOut != c.want || !h.Max.Equal(now.Add(-time.Hour)) {
			t.Errorf("%s: %+v %v %v", name, h, found, err)
		}
		a.UseClock(func() time.Time { return now.Add(25 * time.Hour) })
		if h, _, err := a.IssuedHistoryByKey(ctx, key); err != nil || h.PushedOut {
			t.Errorf("%s, a day later: %+v %v", name, h, err)
		}
		a.UseClock(nil)
	}
}

// Init writes raised:<N>:<S> when it raises a bucket with no marker, once, and keeps the hardening.
func TestInitRaiseWritesTheRaisedMarkerOnce(t *testing.T) {
	_, a, js := setup(t)
	ctx := context.Background()
	key := userKey(t)
	setIssuedStream(t, js, 8, "")
	recordN(t, a, key, 10) // 8 retained, 2 evicted
	last := issuedLastSeq(t, js)
	if err := a.Init(ctx); err != nil {
		t.Fatal(err)
	}
	c := issuedStreamConfig(t, js)
	want := store.IssuedMarkerRaised(8, last)
	if c.MaxMsgsPerSubject != store.IssuedHistory || c.Metadata[store.IssuedMarkerKey] != want || !c.DenyDelete || !c.DenyPurge || c.AllowRollup || c.Discard != jetstream.DiscardNew {
		t.Fatalf("after the raise %+v, want marker %q", c, want)
	}
	if _, _, err := a.IssuedHistoryByKey(ctx, key); !errors.As(err, new(*admin.IncompleteHistoryError)) {
		t.Fatalf("the key lost revisions before the raise: %v", err)
	}
	// More writes and a second init change nothing.
	recordN(t, a, userKey(t), 3)
	if err := a.Init(ctx); err != nil {
		t.Fatal(err)
	}
	if c := issuedStreamConfig(t, js); c.Metadata[store.IssuedMarkerKey] != want {
		t.Fatalf("the marker changed: %q", c.Metadata[store.IssuedMarkerKey])
	}
}

// A raise never replaces an existing marker, and a bucket already at the full limit gets none.
func TestInitRaiseKeepsAnExistingMarker(t *testing.T) {
	ctx := context.Background()
	for _, marker := range []string{"full", "raised:8:3"} {
		_, a, js := setup(t)
		setIssuedStream(t, js, 8, marker)
		if err := a.Init(ctx); err != nil {
			t.Fatal(err)
		}
		if c := issuedStreamConfig(t, js); c.Metadata[store.IssuedMarkerKey] != marker || c.MaxMsgsPerSubject != store.IssuedHistory {
			t.Fatalf("marker %q became %+v", marker, c.Metadata)
		}
	}
	_, a, js := setup(t)
	setIssuedStream(t, js, store.IssuedHistory, "")
	if err := a.Init(ctx); err != nil {
		t.Fatal(err)
	}
	if c := issuedStreamConfig(t, js); c.Metadata[store.IssuedMarkerKey] != "" {
		t.Fatalf("a bucket already at the limit was marked: %q", c.Metadata[store.IssuedMarkerKey])
	}
}

// The raise comes first and S is read after it, so S is at least the sequence before the raise and equals the stream's
// last sequence afterwards.
func TestInitRaiseReadsTheSequenceAfterTheRaise(t *testing.T) {
	_, a, js := setup(t)
	ctx := context.Background()
	setIssuedStream(t, js, 8, "")
	recordN(t, a, userKey(t), 10)
	before := issuedLastSeq(t, js)
	if err := a.Init(ctx); err != nil {
		t.Fatal(err)
	}
	after := issuedLastSeq(t, js)
	got := issuedStreamConfig(t, js).Metadata[store.IssuedMarkerKey]
	if want := store.IssuedMarkerRaised(8, after); got != want || after < before {
		t.Fatalf("marker %q, want %q (before %d, after %d)", got, want, before, after)
	}
}

// A fault between the two updates leaves the limit raised and no marker; init reports it and the legacy 8-revision
// rule applies.
func TestInitRaiseFaultBetweenUpdatesLeavesNoMarker(t *testing.T) {
	_, a, js := setup(t)
	ctx := context.Background()
	key := userKey(t)
	setIssuedStream(t, js, 8, "")
	recordN(t, a, key, 8)
	prev := admin.SetIssuedMarkerFault(func() error { return errors.New("injected") })
	err := a.Init(ctx)
	admin.SetIssuedMarkerFault(prev)
	if err == nil {
		t.Fatal("init reported no error")
	}
	c := issuedStreamConfig(t, js)
	if c.MaxMsgsPerSubject != store.IssuedHistory || !c.DenyDelete || !c.DenyPurge {
		t.Fatalf("the raise did not stay: %+v", c)
	}
	if v, ok := c.Metadata[store.IssuedMarkerKey]; ok {
		t.Fatalf("a marker was written: %q", v)
	}
	if _, _, err := a.IssuedHistoryByKey(ctx, key); !errors.As(err, new(*admin.IncompleteHistoryError)) {
		t.Fatalf("8 revisions with no marker must not be shown complete: %v", err)
	}
	other := userKey(t)
	recordN(t, a, other, 7)
	if _, found, err := a.IssuedHistoryByKey(ctx, other); err != nil || !found {
		t.Fatalf("7 revisions with no marker: found=%v err=%v", found, err)
	}
}

// In a bucket with no marker a checked write is refused when its entry would leave the key's history not provably
// complete, and nothing is written. MarkRevoked and the unchecked write are never refused for it. A bucket whose marker
// shows that nothing was dropped has no such limit.
func TestRecordIssuedCheckedRefusesAHistoryWithNoRoom(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name   string
		limit  int
		marker string
		noRoom bool
	}{
		{"first version", store.IssuedMinHistory, "", true},
		{"raised with no marker", store.IssuedHistory, "", true},
		{"raised", store.IssuedHistory, "raised:8:SEQ", false},
		{"full", store.IssuedHistory, "full", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, a, js := setup(t)
			key := userKey(t)
			rec := store.Issued{PublicKey: key, Address: "x", Kind: store.IssuedEndpoint}
			setIssuedStream(t, js, store.IssuedMinHistory, "")
			recordN(t, a, key, store.IssuedMinHistory-2)
			marker := tc.marker
			if marker == "raised:8:SEQ" {
				marker = store.IssuedMarkerRaised(8, issuedLastSeq(t, js))
			}
			setIssuedStream(t, js, tc.limit, marker)
			if err := a.CheckIssuedRoom(ctx, key); err != nil {
				t.Fatalf("room for the seventh entry: %v", err)
			}
			if err := a.RecordIssuedChecked(ctx, rec); err != nil {
				t.Fatalf("the seventh entry: %v", err)
			}
			last := issuedLastSeq(t, js)
			for _, c := range []struct {
				name string
				err  error
			}{{"check", a.CheckIssuedRoom(ctx, key)}, {"write", a.RecordIssuedChecked(ctx, rec)}} {
				var full *admin.NoRoomError
				if errors.As(c.err, &full) != tc.noRoom || (c.err != nil) != tc.noRoom {
					t.Fatalf("%s: %v", c.name, c.err)
				}
				if tc.noRoom && (full.Key != key || full.Limit != tc.limit) {
					t.Fatalf("%s: %+v", c.name, full)
				}
			}
			if !tc.noRoom {
				return
			}
			if got := issuedLastSeq(t, js); got != last {
				t.Fatalf("the refused write wrote: %d, was %d", got, last)
			}
			recordN(t, a, userKey(t), store.IssuedMinHistory) // the unchecked write
			if err := a.MarkRevoked(ctx, key, time.Now()); err != nil {
				t.Fatalf("MarkRevoked: %v", err)
			}
			if r, _, err := a.IssuedByKey(ctx, key); err != nil || r.RevokedAt == "" {
				t.Fatalf("%+v %v", r, err)
			}
			// a revoked key is refused as revoked, whatever its history
			if err := a.RecordIssuedChecked(ctx, rec); !errors.Is(err, admin.ErrKeyRevoked) {
				t.Fatalf("a revoked key: %v", err)
			}
		})
	}
}

// Writers of one key at the same moment, with room for one entry: exactly one writes it, and the others, which lose
// the race and try again, are refused.
func TestRecordIssuedCheckedRacingForTheLastRoom(t *testing.T) {
	_, a, js := setup(t)
	ctx := context.Background()
	setIssuedStream(t, js, store.IssuedMinHistory, "")
	for round := range 10 {
		key := userKey(t)
		recordN(t, a, key, store.IssuedMinHistory-2)
		const writers = 4
		errs := make(chan error, writers)
		start := make(chan struct{})
		for range writers {
			go func() {
				<-start
				errs <- a.RecordIssuedChecked(ctx, store.Issued{PublicKey: key, Address: "x", Kind: store.IssuedEndpoint})
			}()
		}
		close(start)
		wrote := 0
		for range writers {
			err := <-errs
			var full *admin.NoRoomError
			switch {
			case err == nil:
				wrote++
			case !errors.As(err, &full):
				t.Fatal(err)
			}
		}
		times, _, err := a.IssuedHistoryByKey(ctx, key)
		if wrote != 1 || err != nil || times.Revisions != store.IssuedMinHistory-1 {
			t.Fatalf("round %d: %d wrote, history %+v %v", round, wrote, times, err)
		}
	}
}

// A key whose record was removed, or that already has a history no command can use, is recorded as before.
func TestRecordIssuedCheckedStillWritesAnUnusableHistory(t *testing.T) {
	_, a, js := setup(t)
	ctx := context.Background()
	setIssuedStream(t, js, store.IssuedHistory, "")
	kv, err := js.KeyValue(ctx, store.IssuedBucket)
	if err != nil {
		t.Fatal(err)
	}
	deleted, incomplete := userKey(t), userKey(t)
	recordN(t, a, deleted, 1)
	if err := kv.Delete(ctx, deleted); err != nil {
		t.Fatal(err)
	}
	recordN(t, a, incomplete, store.IssuedMinHistory)
	// An older entry that cannot be decoded, or names another key, under a newest one that is good.
	damaged := func(value string) string {
		key := userKey(t)
		recordN(t, a, key, 1)
		good, err := kv.Get(ctx, key)
		if err != nil {
			t.Fatal(err)
		}
		signed := issuedBucket(t, js) // an entry counts only when the administrator signed it
		for _, v := range [][]byte{[]byte(value), good.Value()} {
			if _, err := signed.Put(ctx, key, v); err != nil {
				t.Fatal(err)
			}
		}
		if _, _, err := a.IssuedHistoryByKey(ctx, key); err == nil {
			t.Fatalf("the history with %s reads", value)
		}
		return key
	}
	unreadable, other := damaged("{"), damaged(`{"public_key":"`+deleted+`"}`)
	for _, key := range []string{deleted, deleted, incomplete, unreadable, other} {
		if err := a.CheckIssuedRoom(ctx, key); err != nil {
			t.Error(err)
		}
		if err := a.RecordIssuedChecked(ctx, store.Issued{PublicKey: key, Address: "x", Kind: store.IssuedEndpoint}); err != nil {
			t.Error(err)
		}
	}
}

// The check of the room refuses whenever the write would fail on what it reads, so that a caller that changes something
// in between changes nothing for a key that cannot be recorded; and it passes what the write accepts.
func TestCheckIssuedRoomJudgesAsTheWriteDoes(t *testing.T) {
	_, a, js := setup(t)
	ctx := context.Background()
	setIssuedStream(t, js, store.IssuedHistory, "")
	signed := issuedBucket(t, js)
	// noMax is an entry as an older mashctl wrote it, with no max_issued_at.
	noMax := func(key string) string {
		return `{"public_key":"` + key + `","address":"x","kind":"endpoint","tags":[],"issued_at":"2026-01-02T03:04:05Z"}`
	}
	badTime := func(key string) string { return `{"public_key":"` + key + `","address":"x","issued_at":"x"}` }
	for _, tc := range []struct {
		name   string
		values func(key string) []string // put after one good entry, oldest first
		fails  bool
	}{
		{"older unreadable, newest without max", func(k string) []string { return []string{"{", noMax(k)} }, true},
		{"older names another key, newest without max", func(k string) []string {
			return []string{noMax(userKey(t)), noMax(k)}
		}, true},
		{"newest unreadable", func(string) []string { return []string{"{"} }, true},
		{"newest unreadable, older malformed", func(k string) []string { return []string{badTime(k), "{"} }, true},
		{"older malformed, newest without max", func(k string) []string { return []string{badTime(k), noMax(k)} }, false},
		{"newest without max", func(k string) []string { return []string{noMax(k)} }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			key := userKey(t)
			recordN(t, a, key, 1)
			for _, v := range tc.values(key) {
				if _, err := signed.Put(ctx, key, []byte(v)); err != nil {
					t.Fatal(err)
				}
			}
			check := a.CheckIssuedRoom(ctx, key)
			last := issuedLastSeq(t, js)
			write := a.RecordIssuedChecked(ctx, store.Issued{PublicKey: key, Address: "x", Kind: store.IssuedEndpoint})
			if (write != nil) != tc.fails || (check != nil) != tc.fails {
				t.Fatalf("check: %v; write: %v; want an error %v", check, write, tc.fails)
			}
			if tc.fails && (check.Error() != write.Error() || issuedLastSeq(t, js) != last) {
				t.Fatalf("check: %v; write: %v", check, write)
			}
		})
	}
}
