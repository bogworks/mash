package endpoint

import (
	"context"
	"log"
	"strings"
	"testing"
	"time"
)

// lossAtLine notes, when the line of a newer session is written, whether the endpoint already knows of the loss.
type lossAtLine struct {
	e     *Endpoint
	wrote chan bool
}

func (w *lossAtLine) Write(p []byte) (int, error) {
	if strings.Contains(string(p), "a newer session took") {
		select {
		case w.wrote <- w.e.leaseGone.Load():
		default:
		}
	}
	return len(p), nil
}

// The check at delivery and ack time tells the loss before it writes its line.
func TestLossFoundByTheReadIsToldBeforeItsLine(t *testing.T) {
	setVar(t, &LeaseWatchEvery, time.Hour)
	setVar(t, &LeaseRefresh, time.Hour)
	f := newFixture(t, "a")
	e := f.client(t, "a")
	w := &lossAtLine{e: e, wrote: make(chan bool, 1)}
	e.log = log.New(w, "", 0)
	if err := e.TakeName(context.Background()); err != nil {
		t.Fatal(err)
	}
	putLease(t, f, tkey("a"), leaseValue{Instance: "other", Host: "h", PID: "1", Since: "x"})
	if v := e.verdict(); v != verdictLost {
		t.Fatalf("verdict %d", v)
	}
	select {
	case told := <-w.wrote:
		if !told {
			t.Error("the line was written before the loss was told")
		}
	default:
		t.Error("no line")
	}
}
