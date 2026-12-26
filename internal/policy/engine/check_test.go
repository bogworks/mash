package engine

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/bogworks/mash/internal/listset"
	"github.com/bogworks/mash/internal/policyapply"
)

// checkedLedger notes that the size check of the record after the push was made.
type checkedLedger struct {
	policyapply.ReceivedLedger
	sized *bool
}

func (l checkedLedger) CheckReplaceSize(r listset.Record, d policyapply.InForceDetail) error {
	*l.sized = true
	return l.ReceivedLedger.CheckReplaceSize(r, d)
}

// The caller's check of a delete's writes runs after the size check and before the push, and the lease is asked again
// after it.
func TestDeleteWritesAskTheCallersCheck(t *testing.T) {
	ctx := context.Background()
	for _, mode := range []string{"refused", "lease lost in it"} {
		t.Run("delete, "+mode, func(t *testing.T) {
			w := newDeleteWorld(t, threeEndpoints, "s1", "s2")
			sized, asked := false, false
			w.dd.Ledger = checkedLedger{w.ledger, &sized}
			boom := errors.New("lost")
			_, err := deleteHeld(ctx, w.dd, "acme.dev.c", w.rec.Generation, func(ctx context.Context, write DeleteWriteFunc) error {
				_, err := write(ctx, []string{"UUSER"}, time.Now(), func(context.Context) error {
					asked = true
					if !sized || w.cl.pushes != 0 {
						t.Errorf("asked with sized %v, pushes %d", sized, w.cl.pushes)
					}
					if mode == "refused" {
						return boom
					}
					w.ledger.locked = false
					return nil
				})
				w.ledger.locked = true
				return err
			})
			if err == nil || !asked || w.cl.pushes != 0 || w.ledger.replaced != 0 || (mode == "refused" && !errors.Is(err, boom)) {
				t.Errorf("err %v, asked %v, pushes %d, replaced %d", err, asked, w.cl.pushes, w.ledger.replaced)
			}
		})
		t.Run("cancel, "+mode, func(t *testing.T) {
			w := newReissueWorld(t, []string{"acme.dev.a", "acme.ops.b"}, "s1", "s2")
			w.commit(w.keyedToken(t, "acme.dev.a", "acme.ops.b"))
			sized, asked := false, false
			w.rd.Ledger = checkedLedger{w.ledger, &sized}
			have, err := w.ledger.InForceJWT()
			if err != nil {
				t.Fatal(err)
			}
			w.cl = newFakeCluster(have, "s1", "s2")
			w.rd.Cluster = w.cl
			w.rev.from = have
			unlock, err := w.ledger.Lock(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer unlock()
			boom := errors.New("lost")
			_, err = cancelKeys(ctx, w.rd, "acme.dev.gone", w.rec.Generation, []string{"U1"}, time.Unix(200, 0), func(context.Context) error {
				asked = true
				if !sized || w.cl.pushes != 0 {
					t.Errorf("asked with sized %v, pushes %d", sized, w.cl.pushes)
				}
				if mode == "refused" {
					return boom
				}
				w.ledger.locked = false
				return nil
			})
			w.ledger.locked = true
			if err == nil || !asked || w.cl.pushes != 0 || w.ledger.replaced != 0 || (mode == "refused" && !errors.Is(err, boom)) {
				t.Errorf("err %v, asked %v, pushes %d, replaced %d", err, asked, w.cl.pushes, w.ledger.replaced)
			}
		})
	}
}
