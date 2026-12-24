package apply

import (
	"context"
	"testing"
	"time"
)

// meetingResolver answers a read only once the other read runs too.
type meetingResolver struct {
	Resolver
	applied, stored       chan struct{}
	appliedReads, lookups int
	expect                int
}

func meet(mine, other chan struct{}) error {
	close(mine)
	select {
	case <-other:
		return nil
	case <-time.After(10 * time.Second):
		return context.DeadlineExceeded
	}
}

func (r *meetingResolver) AppliedAll(context.Context, string) (map[string]Applied, error) {
	r.appliedReads++
	return map[string]Applied{"S1": {JWT: "a"}}, meet(r.applied, r.stored)
}

func (r *meetingResolver) LookupAll(_ context.Context, _ string, expect int) ([]string, error) {
	r.lookups++
	r.expect = expect
	return []string{"a"}, meet(r.stored, r.applied)
}

// The two reads run at the same time, once each, and the stored copies are collected over the full window.
func TestAtOnceReadsBothSetsTogether(t *testing.T) {
	m := &meetingResolver{applied: make(chan struct{}), stored: make(chan struct{})}
	r := AtOnce(m)
	for range 2 {
		applied, err := r.AppliedAll(context.Background(), "A")
		if err != nil || applied["S1"].JWT != "a" {
			t.Fatalf("%v, %v", applied, err)
		}
		stored, err := r.LookupAll(context.Background(), "A", 1)
		if err != nil || len(stored) != 1 {
			t.Fatalf("%v, %v", stored, err)
		}
	}
	if m.appliedReads != 1 || m.lookups != 1 || m.expect != LookupFullWindow {
		t.Errorf("%d applied reads, %d lookups, expect %d", m.appliedReads, m.lookups, m.expect)
	}
}
