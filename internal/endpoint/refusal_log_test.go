package endpoint

import (
	"testing"
	"time"
)

// A refused sign-in is logged once, then at most once a minute, and once it is over the next one is logged at once.
func TestRefusalLog(t *testing.T) {
	var r refusalLog
	t0 := time.Unix(1000, 0)
	if r.over() {
		t.Error("over with nothing refused")
	}
	for _, c := range []struct {
		after time.Duration
		due   bool
	}{{0, true}, {time.Second, false}, {59 * time.Second, false}, {time.Minute, true}, {61 * time.Second, false}, {2 * time.Minute, true}} {
		if got := r.due(t0.Add(c.after)); got != c.due {
			t.Errorf("after %v: due %v", c.after, got)
		}
	}
	if !r.over() || r.over() {
		t.Error("over is not reported once")
	}
	if !r.due(t0.Add(2*time.Minute + time.Second)) {
		t.Error("a new refusal is not logged")
	}
}
