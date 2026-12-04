package policylookback

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/bogworks/mash/internal/admin"
	"github.com/bogworks/mash/internal/sap"
)

var now = time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)

func addr(t *testing.T, s string) sap.Address {
	t.Helper()
	a, err := sap.ParseAddress(s)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

// fakeStream is one inbox: messages with consecutive sequences starting at first.
type fakeStream struct {
	first uint64
	msgs  []admin.InspectedMessage // msgs[i].Seq is first+i
	err   error
	gone  map[uint64]bool // sequences deleted from the stream
}

func newStream(first uint64, msgs ...admin.InspectedMessage) *fakeStream {
	for i := range msgs {
		msgs[i].Seq = first + uint64(i)
	}
	return &fakeStream{first: first, msgs: msgs}
}

type call struct {
	addr string
	opts admin.InspectOptions
}

type fake struct {
	streams map[string]*fakeStream
	calls   []call
	onCall  func(n int)
}

func (f *fake) InspectInbox(ctx context.Context, a sap.Address, o admin.InspectOptions) (*admin.InboxInspection, error) {
	f.calls = append(f.calls, call{a.String(), o})
	if f.onCall != nil {
		f.onCall(len(f.calls))
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s := f.streams[a.String()]
	if s == nil {
		return nil, &admin.RefusedError{Msg: "mash: no inbox stream " + a.InboxStream()}
	}
	if s.err != nil {
		return nil, s.err
	}
	last := s.first + uint64(len(s.msgs)) - 1
	hi := last
	if o.To != 0 && o.To < hi {
		hi = o.To
	}
	lo := s.first
	if hi >= s.first && uint64(o.Limit) < hi-s.first+1 {
		lo = hi - uint64(o.Limit) + 1
	}
	out := &admin.InboxInspection{Stream: admin.InspectedStream{FirstSeq: s.first, LastSeq: last}, Messages: []admin.InspectedMessage{}}
	for q := lo; q <= hi && hi >= s.first; q++ {
		if !s.gone[q] {
			out.Messages = append(out.Messages, s.msgs[q-s.first])
		}
	}
	out.Stream.Messages = uint64(len(s.msgs) - len(s.gone))
	return out, nil
}

func msg(sender string, ago time.Duration) admin.InspectedMessage {
	return admin.InspectedMessage{Sender: sender, StoredAt: now.Add(-ago), Kind: "task"}
}

func TestRead(t *testing.T) {
	const (
		alice = "alice.dev.design"
		bob   = "alice.dev.review"
	)
	h := time.Hour
	tests := []struct {
		name        string
		streams     map[string]*fakeStream
		receivers   []string
		wantPairs   []string // "from>to:count"
		wantForeign int
		wantUnread  []string
	}{
		{
			name:      "in window counts, older does not",
			streams:   map[string]*fakeStream{bob: newStream(1, msg(alice, 8*24*h), msg(alice, 2*h), msg(alice, h))},
			receivers: []string{bob},
			wantPairs: []string{alice + ">" + bob + ":2"},
		},
		{
			name: "window edge counts, one second before does not",
			streams: map[string]*fakeStream{bob: newStream(1,
				msg(alice, Window+time.Second), msg(alice, Window), msg(alice, Window-time.Second))},
			receivers: []string{bob},
			wantPairs: []string{alice + ">" + bob + ":2"},
		},
		{
			name: "a future time is skipped, a minute ahead counts",
			streams: map[string]*fakeStream{bob: newStream(1,
				msg(alice, -time.Minute-time.Second), msg(alice, -time.Minute), msg(alice, h))},
			receivers: []string{bob},
			wantPairs: []string{alice + ">" + bob + ":2"},
		},
		{
			name: "a refused message did not flow",
			streams: map[string]*fakeStream{bob: newStream(1,
				admin.InspectedMessage{Sender: alice, StoredAt: now.Add(-h), Reason: "not verified"}, msg(alice, h))},
			receivers: []string{bob},
			wantPairs: []string{alice + ">" + bob + ":1"},
		},
		{
			name: "other owner, empty and unparseable senders are foreign",
			streams: map[string]*fakeStream{bob: newStream(1,
				msg("bob.dev.design", h), msg("", h), msg("not an address", h), msg(alice, h))},
			receivers:   []string{bob},
			wantPairs:   []string{alice + ">" + bob + ":1"},
			wantForeign: 3,
		},
		{
			name: "a sender of the receiver's own owner counts, itself included",
			streams: map[string]*fakeStream{bob: newStream(1,
				msg("alice.dev.build", h), msg("alice.dev.review", h))},
			receivers: []string{bob},
			wantPairs: []string{"alice.dev.build>" + bob + ":1", bob + ">" + bob + ":1"},
		},
		{
			name: "an unreadable mailbox is listed and its partial counts are dropped",
			streams: map[string]*fakeStream{
				bob:              {first: 1, err: errors.New("stream info: timeout")},
				"alice.dev.edit": newStream(1, msg(alice, h)),
			},
			receivers:  []string{bob, "alice.dev.edit"},
			wantPairs:  []string{alice + ">alice.dev.edit:1"},
			wantUnread: []string{bob},
		},
		{
			name:       "a refused inspection is unreadable too",
			streams:    map[string]*fakeStream{},
			receivers:  []string{bob},
			wantUnread: []string{bob},
		},
		{
			name: "output is sorted by from, then to",
			streams: map[string]*fakeStream{
				"alice.dev.review": newStream(1, msg("alice.dev.edit", h), msg(alice, h)),
				"alice.dev.build":  newStream(1, msg(alice, h), msg("alice.dev.edit", h)),
			},
			receivers: []string{"alice.dev.review", "alice.dev.build"},
			wantPairs: []string{
				"alice.dev.design>alice.dev.build:1", "alice.dev.design>alice.dev.review:1",
				"alice.dev.edit>alice.dev.build:1", "alice.dev.edit>alice.dev.review:1",
			},
		},
		{
			name:      "a repeated receiver is read once",
			streams:   map[string]*fakeStream{bob: newStream(1, msg(alice, h))},
			receivers: []string{bob, bob},
			wantPairs: []string{alice + ">" + bob + ":1"},
		},
		{name: "no receivers", streams: map[string]*fakeStream{}, receivers: nil},
		{name: "an empty stream", streams: map[string]*fakeStream{bob: newStream(1)}, receivers: []string{bob}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var rcv []sap.Address
			for _, r := range tc.receivers {
				rcv = append(rcv, addr(t, r))
			}
			res, err := Read(context.Background(), &fake{streams: tc.streams}, rcv, now)
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, p := range res.Pairs {
				got = append(got, fmt.Sprintf("%s>%s:%d", p.From, p.To, p.Count))
			}
			if !reflect.DeepEqual(got, tc.wantPairs) {
				t.Errorf("pairs = %v, want %v", got, tc.wantPairs)
			}
			if res.Foreign != tc.wantForeign {
				t.Errorf("foreign = %d, want %d", res.Foreign, tc.wantForeign)
			}
			var unread []string
			for _, u := range res.Unreadable {
				unread = append(unread, u.Address.String())
				if u.Err == nil {
					t.Errorf("unreadable %s has no error", u.Address)
				}
			}
			if !reflect.DeepEqual(unread, tc.wantUnread) {
				t.Errorf("unreadable = %v, want %v", unread, tc.wantUnread)
			}
			if res.Capped {
				t.Error("capped")
			}
		})
	}
}

func TestReadUnreadableKeepsErrorAsGiven(t *testing.T) {
	bob := addr(t, "alice.dev.review")
	refused := &admin.RefusedError{Msg: "mash: no inbox stream x"}
	plain := errors.New("boom")
	f := &fake{streams: map[string]*fakeStream{bob.String(): {err: plain}}}
	res, _ := Read(context.Background(), f, []sap.Address{bob}, now)
	if len(res.Unreadable) != 1 || res.Unreadable[0].Err != plain {
		t.Errorf("plain: %+v", res.Unreadable)
	}
	res, _ = Read(context.Background(), &fake{streams: map[string]*fakeStream{}}, []sap.Address{bob}, now)
	var re *admin.RefusedError
	if len(res.Unreadable) != 1 || !errors.As(res.Unreadable[0].Err, &re) {
		t.Errorf("refused: %+v", res.Unreadable)
	}
	_ = refused
}

func TestReadPartialCountsDiscarded(t *testing.T) {
	// The second page fails: the first page's counts must not survive.
	old := pageSize
	pageSize = 2
	t.Cleanup(func() { pageSize = old })
	alice, bob := "alice.dev.design", addr(t, "alice.dev.review")
	s := newStream(1, msg(alice, 5*time.Hour), msg(alice, 4*time.Hour), msg(alice, 3*time.Hour), msg(alice, 2*time.Hour))
	f := &fake{streams: map[string]*fakeStream{bob.String(): s}}
	f.onCall = func(n int) {
		if n == 2 {
			s.err = errors.New("read failed")
		}
	}
	res, err := Read(context.Background(), f, []sap.Address{bob}, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Pairs) != 0 || res.Foreign != 0 || len(res.Unreadable) != 1 {
		t.Errorf("got %+v", res)
	}
}

func TestReadPaging(t *testing.T) {
	old := pageSize
	pageSize = 3
	t.Cleanup(func() { pageSize = old })
	h := time.Hour
	alice, bob := "alice.dev.design", addr(t, "alice.dev.review")

	t.Run("three pages back to FirstSeq", func(t *testing.T) {
		// seqs 10..16: 7 messages, pages of 3 are 14-16, 11-13, 10 (FirstSeq reached).
		var ms []admin.InspectedMessage
		for i := 0; i < 7; i++ {
			ms = append(ms, msg(alice, time.Duration(7-i)*h))
		}
		f := &fake{streams: map[string]*fakeStream{bob.String(): newStream(10, ms...)}}
		res, err := Read(context.Background(), f, []sap.Address{bob}, now)
		if err != nil {
			t.Fatal(err)
		}
		want := []call{
			{bob.String(), admin.InspectOptions{Limit: 3}},
			{bob.String(), admin.InspectOptions{To: 13, Limit: 3}},
			{bob.String(), admin.InspectOptions{To: 10, Limit: 3}},
		}
		if !reflect.DeepEqual(f.calls, want) {
			t.Errorf("calls = %+v, want %+v", f.calls, want)
		}
		if len(res.Pairs) != 1 || res.Pairs[0].Count != 7 {
			t.Errorf("pairs = %+v", res.Pairs)
		}
		if want := now.Add(-h); !res.Pairs[0].Newest.Equal(want) {
			t.Errorf("newest = %v, want %v", res.Pairs[0].Newest, want)
		}
	})

	t.Run("stops at a page that starts before the window", func(t *testing.T) {
		ms := []admin.InspectedMessage{
			msg(alice, 20*24*h), msg(alice, 19*24*h), msg(alice, 18*24*h), // never read
			msg(alice, 9*24*h), msg(alice, 6*24*h), msg(alice, 5*24*h), // page 2: oldest too old
			msg(alice, 4*24*h), msg(alice, 3*24*h), msg(alice, 2*24*h), // page 1
		}
		f := &fake{streams: map[string]*fakeStream{bob.String(): newStream(1, ms...)}}
		res, _ := Read(context.Background(), f, []sap.Address{bob}, now)
		if len(f.calls) != 2 {
			t.Errorf("calls = %+v, want 2", f.calls)
		}
		if len(res.Pairs) != 1 || res.Pairs[0].Count != 5 {
			t.Errorf("pairs = %+v", res.Pairs)
		}
	})

	t.Run("a trimmed stream stops at its FirstSeq", func(t *testing.T) {
		f := &fake{streams: map[string]*fakeStream{bob.String(): newStream(4, msg(alice, h), msg(alice, h))}}
		res, _ := Read(context.Background(), f, []sap.Address{bob}, now)
		if len(f.calls) != 1 || len(res.Pairs) != 1 || res.Pairs[0].Count != 2 {
			t.Errorf("calls = %+v, pairs = %+v", f.calls, res.Pairs)
		}
	})
}

func TestReadCap(t *testing.T) {
	old := pageSize
	pageSize = 2
	t.Cleanup(func() { pageSize = old })
	alice, bob := "alice.dev.design", addr(t, "alice.dev.review")
	n := maxPages*pageSize + 10
	var ms []admin.InspectedMessage
	for i := 0; i < n; i++ {
		ms = append(ms, msg(alice, time.Hour))
	}
	f := &fake{streams: map[string]*fakeStream{bob.String(): newStream(1, ms...)}}
	res, err := Read(context.Background(), f, []sap.Address{bob}, now)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Capped || len(f.calls) != maxPages {
		t.Errorf("capped = %v, calls = %d", res.Capped, len(f.calls))
	}
	if len(res.Pairs) != 1 || res.Pairs[0].Count != maxPages*pageSize {
		t.Errorf("pairs = %+v", res.Pairs)
	}

	// Exactly maxPages pages of messages, all of the stream: not capped.
	f = &fake{streams: map[string]*fakeStream{bob.String(): newStream(1, ms[:maxPages*pageSize]...)}}
	res, _ = Read(context.Background(), f, []sap.Address{bob}, now)
	if res.Capped {
		t.Error("capped for a stream read to its start")
	}
}

func TestReadCancelled(t *testing.T) {
	alice := "alice.dev.design"
	bob, carol := addr(t, "alice.dev.review"), addr(t, "alice.dev.build")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f := &fake{streams: map[string]*fakeStream{
		bob.String():   newStream(1, msg(alice, time.Hour)),
		carol.String(): newStream(1, msg(alice, time.Hour)),
	}}
	f.onCall = func(n int) {
		if n == 2 {
			cancel()
		}
	}
	res, err := Read(ctx, f, []sap.Address{bob, carol}, now)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	if len(res.Pairs) != 1 || res.Pairs[0].To != bob || len(res.Unreadable) != 0 {
		t.Errorf("result so far = %+v", res)
	}

	// Cancelled before any read.
	f = &fake{streams: map[string]*fakeStream{}}
	if _, err := Read(ctx, f, []sap.Address{bob}, now); !errors.Is(err, context.Canceled) || len(f.calls) != 0 {
		t.Errorf("err = %v, calls = %d", err, len(f.calls))
	}
}

// TestReadFlatSender: the real inbox read names the sender by its flat directory key.
func TestReadFlatSender(t *testing.T) {
	rcv := addr(t, "alice.dev.review")
	in := &fake{streams: map[string]*fakeStream{rcv.String(): newStream(1,
		msg("alice_dev_design", time.Hour), msg("bob_dev_design", time.Hour), msg("junk_only", time.Hour))}}
	res, err := Read(context.Background(), in, []sap.Address{rcv}, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Pairs) != 1 || res.Pairs[0].From != addr(t, "alice.dev.design") || res.Pairs[0].Count != 1 || res.Foreign != 2 {
		t.Fatalf("got %+v", res)
	}
}

// TestReadSparse: a page whose sequences are all deleted does not end the read.
func TestReadSparse(t *testing.T) {
	old := pageSize
	pageSize = 3
	defer func() { pageSize = old }()
	rcv := addr(t, "alice.dev.review")
	var ms []admin.InspectedMessage
	for i := 0; i < 12; i++ {
		ms = append(ms, msg("alice_dev_design", time.Duration(12-i)*time.Hour))
	}
	st := newStream(1, ms...)
	st.gone = map[uint64]bool{}
	for q := uint64(4); q <= 12; q++ { // seqs 4..12 deleted: the newest three pages are empty
		st.gone[q] = true
	}
	in := &fake{streams: map[string]*fakeStream{rcv.String(): st}}
	res, err := Read(context.Background(), in, []sap.Address{rcv}, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Pairs) != 1 || res.Pairs[0].Count != 3 {
		t.Fatalf("got %+v", res)
	}
}

// TestReadUnproven: mail marked not verified is counted apart, in neither Pairs nor Foreign.
func TestReadUnproven(t *testing.T) {
	rcv := addr(t, "alice.dev.review")
	in := &fake{streams: map[string]*fakeStream{rcv.String(): newStream(1,
		admin.InspectedMessage{Sender: "alice_dev_design", StoredAt: now.Add(-time.Hour), Reason: "not verified"},
		msg("alice_dev_design", time.Hour))}}
	res, err := Read(context.Background(), in, []sap.Address{rcv}, now)
	if err != nil {
		t.Fatal(err)
	}
	if res.Unproven != 1 || res.Foreign != 0 || len(res.Pairs) != 1 || res.Pairs[0].Count != 1 {
		t.Fatalf("got %+v", res)
	}
}
