package endpoint

import (
	"context"
	"reflect"
	"testing"
)

// After given as 0 (FromStart) lists the oldest Limit, as any other After lists the first Limit above it; without
// either, the list is the newest Limit (#2474).
func TestReadInboxAfterZeroStartsAtTheOldest(t *testing.T) {
	f := newFixture(t, "a", "b")
	ctx := context.Background()
	for range 5 {
		if _, err := f.client(t, "b").Send(ctx, tdot("a"), "x", 0); err != nil {
			t.Fatal(err)
		}
	}
	a := f.client(t, "a")
	for _, c := range []struct {
		name string
		q    InboxQuery
		want []uint64
	}{
		{"after 0 given", InboxQuery{Limit: 2, FromStart: true}, []uint64{1, 2}},
		{"no after", InboxQuery{Limit: 2}, []uint64{4, 5}},
		{"after 2", InboxQuery{Limit: 2, After: 2, FromStart: true}, []uint64{3, 4}},
		{"after 2 plain", InboxQuery{Limit: 2, After: 2}, []uint64{3, 4}},
	} {
		r, err := a.ReadInbox(ctx, c.q)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		var got []uint64
		for _, m := range r.Mail {
			got = append(got, m.Seq)
		}
		if !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: listed %v, want %v", c.name, got, c.want)
		}
	}
}
