package engine

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/bogworks/mash/internal/listset"
	"github.com/bogworks/mash/internal/policyapply"
)

// sizedLedger refuses a replacement whose JWT is over max, as a KVLedger refuses a value over its limit.
type sizedLedger struct {
	*lockLedger
	max int
}

func (l *sizedLedger) CheckReplaceSize(rec listset.Record, d policyapply.InForceDetail) error {
	if len(d.JWT) > l.max {
		return fmt.Errorf("%w: the value would be over %d bytes", policyapply.ErrValueTooLarge, l.max)
	}
	return nil
}

// A replacement that the ledger could not store is refused before the push: no server holds the new key.
func TestCreateEndpointRefusesOversizeRecordBeforePush(t *testing.T) {
	for _, tc := range []struct {
		name    string
		max     int
		refused bool
	}{{"over the limit", 10, true}, {"under the limit", 1 << 20, false}} {
		t.Run(tc.name, func(t *testing.T) {
			w := newCreateWorld(t, true)
			kp, _ := w.keys.EndpointKey("acme.dev.c", true)
			pub, _ := kp.PublicKey()
			kp.Wipe()
			w.adder.tok, w.adder.done = w.accountToken(t, 0, pub), false
			w.d.Ledger = &sizedLedger{lockLedger: w.ledger, max: tc.max}
			_, err := createEndpoint(context.Background(), w.d, "acme.dev.c", w.rec.Generation, nil)
			if tc.refused {
				if !errors.Is(err, policyapply.ErrValueTooLarge) {
					t.Fatalf("err = %v, want ErrValueTooLarge", err)
				}
				if w.cl.pushes != 0 || w.ledger.replaced != 0 {
					t.Errorf("pushes %d, replacements %d, want none", w.cl.pushes, w.ledger.replaced)
				}
				return
			}
			if err != nil || w.cl.pushes != 1 || w.ledger.replaced != 1 {
				t.Errorf("err %v, pushes %d, replacements %d", err, w.cl.pushes, w.ledger.replaced)
			}
		})
	}
}
