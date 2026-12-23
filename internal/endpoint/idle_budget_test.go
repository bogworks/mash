package endpoint

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"testing"
	"time"
)

// Issue #2046: an idle `mash serve` endpoint costs its server about 0.5 msgs/s each way, nearly all of it watchLease's
// read of the lease key every 5 s; the 30 s lease refresh and SAP heartbeat are small. This holds that figure: the test
// fails if an idle endpoint costs the server more than idleBudgetMsgs msgs/s each way, or less than idleFloorMsgs
// (idle serving is then broken or not measured). The measured endpoints serve like `mash serve`: the SAP service is
// started on each, so its heartbeat traffic is in the figure.
const (
	idleBudgetMsgs      = 0.8 // msgs/s each way, per idle endpoint
	idleFloorMsgs       = 0.2
	idleBudgetEndpoints = 3
)

// idleWindow is how long the server's counters are watched; MASH_IDLE_BUDGET_WINDOW (seconds) changes it.
var idleWindow = 40 * time.Second

func TestIdleEndpointStaysWithinMessageBudget(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("takes about 50 s of real time")
	}
	if v := os.Getenv("MASH_IDLE_BUDGET_WINDOW"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 {
			t.Fatalf("MASH_IDLE_BUDGET_WINDOW=%q: want seconds", v)
		}
		idleWindow = time.Duration(n) * time.Second
	}
	names := make([]string, idleBudgetEndpoints)
	for i := range names {
		names[i] = fmt.Sprintf("idle%d", i)
	}
	f := newFixture(t, names...)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make([]chan struct{}, len(names))
	errs := make([]error, len(names))
	for i, n := range names { // real intervals: nothing is overridden
		ep, err := Open(ctx, f.cfg(n))
		if err != nil {
			t.Fatal(err)
		}
		ep.duplicateWindow = f.dup
		if err := ep.StartService(ctx, func(PromptEvent) {}); err != nil { // as `mash serve` does, before Run
			t.Fatal(err)
		}
		ev := &events{}
		done[i] = make(chan struct{})
		go func() { errs[i] = ep.Run(ctx, ev.deliver); close(done[i]) }()
		t.Cleanup(func() { cancel(); <-done[i]; ep.Close() })
	}
	time.Sleep(10 * time.Second) // startup traffic is not idle traffic: let it end

	in0, out0, inB0, outB0 := f.e.Traffic()
	time.Sleep(idleWindow)
	in1, out1, inB1, outB1 := f.e.Traffic()

	for i, d := range done { // a Run that ended would silence its traffic and pass the test
		select {
		case <-d:
			t.Fatalf("endpoint %s stopped during the test: %v", names[i], errs[i])
		default:
		}
	}

	per := idleWindow.Seconds() * idleBudgetEndpoints
	inRate, outRate := float64(in1-in0)/per, float64(out1-out0)/per
	t.Logf("idle, per endpoint over %s: in %.2f msgs/s (%.0f B/s), out %.2f msgs/s (%.0f B/s)", idleWindow,
		inRate, float64(inB1-inB0)/per, outRate, float64(outB1-outB0)/per)
	for _, c := range []struct {
		dir  string
		rate float64
	}{{"in", inRate}, {"out", outRate}} {
		if c.rate > idleBudgetMsgs {
			t.Errorf("an idle endpoint costs the server %.2f msgs/s %s, over the %.1f budget (issue #2046). "+
				"If the higher figure is intended, the lead decides: raise idleBudgetMsgs in this file with the reason.",
				c.rate, c.dir, idleBudgetMsgs)
		}
		if c.rate < idleFloorMsgs {
			t.Errorf("an idle endpoint costs the server only %.2f msgs/s %s, under the %.1f floor: idle serving is broken "+
				"or not measured (expected about 0.5)", c.rate, c.dir, idleFloorMsgs)
		}
	}
}
