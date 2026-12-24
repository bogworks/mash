//go:build policy

package engine

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/bogworks/mash/internal/listset"
	"github.com/bogworks/mash/internal/policyapply"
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
			kp, err := w.keys.EndpointKey("acme.ops.b", false)
			must(t, err)
			lost, err := kp.PublicKey()
			must(t, err)
			before := w.account(t).SigningKeys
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
			run := func(after error) error {
				_, err := w.s.DeleteEndpoint(ctx, "acme.ops.b", cur.Generation, func(ctx context.Context, write DeleteWriteFunc) error {
					if _, err := write(ctx, user, time.Now()); err != nil {
						return err
					}
					return after
				})
				return err
			}
			// Stopped after the record in force was replaced, as a failed directory purge does; the rerun finishes.
			stopped := errors.New("purge failed")
			if err := run(stopped); !errors.Is(err, stopped) {
				t.Fatal(err)
			}
			if how == "missing" {
				must(t, run(nil))
			}
			unlock()
			now := w.account(t).SigningKeys
			if now.Contains(lost) || len(now) != len(before)-1 {
				t.Errorf("keys %v, were %v, without %s", now.Keys(), before.Keys(), lost)
			}
			for _, k := range before.Keys() {
				if k == lost {
					continue
				}
				was, _ := before.GetScope(k)
				is, ok := now.GetScope(k)
				if !ok || policyapply.ScopeKey(is) != policyapply.ScopeKey(was) {
					t.Errorf("key %s changed", k)
				}
			}
			// The deleted endpoint is no longer in the directory, so no longer in the list set.
			w.ls.Senders = slices.DeleteFunc(w.ls.Senders, func(sl listset.SenderLists) bool { return sl.Sender == "acme.ops.b" })
			w.ls.Base = cur.Generation + 1
			_, err = w.applyHooked(func() error { return nil })
			must(t, err)
		})
	}
}
