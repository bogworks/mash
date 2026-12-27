package endpoint

import (
	"bytes"
	"context"
	"errors"
	"log"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/bogworks/mash/internal/delivery"
)

type nakMsg struct {
	jetstream.Msg
	naks *int
}

func (m nakMsg) NakWithDelay(time.Duration) error { *m.naks++; return nil }

// A delivery cut short by the end of the program is nak'd without a log line: stderr may be the blocked terminal (#2468).
func TestDeliveryCutShortByTheEndIsNotLogged(t *testing.T) {
	for _, c := range []struct {
		err    error
		logged bool
	}{{context.Canceled, false}, {errors.New("boom"), true}} {
		var out bytes.Buffer
		naks := 0
		e := &Endpoint{log: log.New(&out, "", 0)}
		e.deliverBatch(func(string, map[string]string) error { return c.err }, []delivery.Pending{{Msg: nakMsg{naks: &naks}}}, nil)
		if naks != 1 || (out.Len() > 0) != c.logged {
			t.Errorf("%v: %d naks, log %q", c.err, naks, out.String())
		}
	}
}
