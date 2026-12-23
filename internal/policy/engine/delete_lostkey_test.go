//go:build policy

package engine

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/bogworks/mash/internal/listset"
	"github.com/nats-io/nkeys"
)

// A delete removes the signing key the record in force names, also when the key file is missing or holds another key.
func TestDeleteEndpointLostKey(t *testing.T) {
	for _, how := range []string{"missing", "changed"} {
		t.Run(how, func(t *testing.T) {
			w := newLiveWorld(t)
			ctx := context.Background()
			_, err := w.applyHooked(func() error { return nil })
			must(t, err)
			before := len(w.account(t).SigningKeys)
			keys := os.Getenv("MASH_KEYS_DIR")
			if err := os.Rename(filepath.Join(keys, "endpoints", "acme.ops.b.nk"), filepath.Join(t.TempDir(), "kept")); err != nil {
				t.Fatal(err)
			}
			if how == "changed" {
				if _, err := w.keys.EndpointKey("acme.ops.b", true); err != nil {
					t.Fatal(err)
				}
			}
			u, err := nkeys.CreateUser()
			must(t, err)
			user, err := u.PublicKey()
			must(t, err)
			cur, err := w.s.ledger.InForce()
			must(t, err)
			unlock, err := w.s.LockPolicy(ctx)
			must(t, err)
			_, err = w.s.DeleteEndpoint(ctx, "acme.ops.b", cur.Generation, func(ctx context.Context, write DeleteWriteFunc) error {
				_, err := write(ctx, user, time.Now())
				return err
			})
			unlock()
			must(t, err)
			if got := len(w.account(t).SigningKeys); got != before-1 {
				t.Errorf("%d signing keys, was %d", got, before)
			}
			// The deleted endpoint is no longer in the directory, so no longer in the list set.
			w.ls.Senders = slices.DeleteFunc(w.ls.Senders, func(sl listset.SenderLists) bool { return sl.Sender == "acme.ops.b" })
			w.ls.Base = cur.Generation + 1
			_, err = w.applyHooked(func() error { return nil })
			must(t, err)
		})
	}
}
