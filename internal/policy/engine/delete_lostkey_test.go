//go:build policy

package engine

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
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
					if _, err := write(ctx, []string{user}, time.Now(), func(context.Context) error { return nil }); err != nil {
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
			must(t, run(nil))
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
			// The deleted endpoint is no longer in the list set, and the survivor's permissions change: the next
			// generation is signed and pushed.
			gf := listset.GroupFile{Schema: listset.GroupsSchema, Owner: "acme",
				Rules: []listset.FileRule{{Verbs: []listset.Verb{listset.Mail}, From: "dev", To: "dev"}}, Exceptions: []listset.FileException{}}
			w.rcv, err = json.Marshal(gf)
			must(t, err)
			w.ls, err = listset.Lower(gf, []string{"acme.dev.a"})
			must(t, err)
			w.ls.Base = cur.Generation
			st, err := w.applyHooked(func() error { return nil })
			must(t, err)
			after := w.account(t).SigningKeys
			committed, err := w.s.ledger.InForce()
			must(t, err)
			if committed.Generation != cur.Generation+1 {
				t.Fatalf("generation %d in force, was %d: %+v", committed.Generation, cur.Generation, st)
			}
			got, want := after.Keys(), now.Keys()
			slices.Sort(got)
			slices.Sort(want)
			if !slices.Equal(got, want) {
				t.Errorf("keys %v, want %v", got, want)
			}
			changed := 0
			for _, k := range want {
				was, _ := now.GetScope(k)
				if is, ok := after.GetScope(k); ok && policyapply.ScopeKey(is) != policyapply.ScopeKey(was) {
					changed++
				}
			}
			if changed != 1 {
				t.Errorf("%d scoped keys changed, want the survivor's", changed)
			}
		})
	}
}

// With the key file missing, a delete removes the recorded key with the permissions mash gave it, and keeps one of the
// same name with other permissions.
func TestDeleteEndpointKeepsAnotherScopeWithTheSameName(t *testing.T) {
	w := newLiveWorld(t)
	ctx := context.Background()
	keys := os.Getenv("MASH_KEYS_DIR")
	file := filepath.Join(keys, "endpoints", "acme.ops.b.nk")
	public := func() string {
		kp, err := w.keys.EndpointKey("acme.ops.b", false)
		must(t, err)
		defer kp.Wipe()
		pub, err := kp.PublicKey()
		must(t, err)
		return pub
	}
	// The key in the account now, with its wider permissions, becomes another tool's: its file goes, and mash makes a
	// new one.
	other := public()
	must(t, os.Rename(file, filepath.Join(t.TempDir(), "other")))
	_, err := w.keys.EndpointKey("acme.ops.b", true)
	must(t, err)
	mine := public()
	c, err := listset.Compile(w.ls)
	must(t, err)
	for _, ep := range c.Endpoints {
		if ep.Sender != "acme.ops.b" {
			continue
		}
		// Wider than the policy's, as the world's own keys are, so that the apply has something to narrow.
		ep.Permissions.Pub.Allow = append(slices.Clone(ep.Permissions.Pub.Allow), "old.reach")
		_, err := policyapply.WriteEndpoint(ctx, policyapply.WriteEndpointInput{Cluster: w.s.cl, Issuer: w.s.iss, Endpoint: ep,
			Owner: "acme", Account: w.s.account, Trust: w.s.trust, Servers: 1})
		must(t, err)
	}
	st, err := w.applyHooked(func() error { return nil })
	if err != nil {
		t.Fatalf("%v: %+v", err, st)
	}
	before := w.account(t).SigningKeys
	if !before.Contains(other) || !before.Contains(mine) {
		t.Fatalf("keys %v, want %s and %s", before.Keys(), other, mine)
	}
	must(t, os.Rename(file, filepath.Join(t.TempDir(), "mine")))
	u, err := nkeys.CreateUser()
	must(t, err)
	user, err := u.PublicKey()
	must(t, err)
	cur, err := w.s.ledger.InForce()
	must(t, err)
	unlock, err := w.s.LockPolicy(ctx)
	must(t, err)
	defer unlock()
	_, err = w.s.DeleteEndpoint(ctx, "acme.ops.b", cur.Generation, func(ctx context.Context, write DeleteWriteFunc) error {
		_, err := write(ctx, []string{user}, time.Now(), func(context.Context) error { return nil })
		return err
	})
	must(t, err)
	now := w.account(t).SigningKeys
	was, _ := before.GetScope(other)
	is, ok := now.GetScope(other)
	if now.Contains(mine) || !ok || policyapply.ScopeKey(is) != policyapply.ScopeKey(was) {
		t.Errorf("keys %v, want %s unchanged and not %s", now.Keys(), other, mine)
	}
}

// The advice to delete an endpoint with no key file is left out while a newer generation is pending.
func TestApplyMissingKeyAdvice(t *testing.T) {
	w := newLiveWorld(t)
	file := filepath.Join(os.Getenv("MASH_KEYS_DIR"), "endpoints", "acme.ops.b.nk")
	kept := filepath.Join(t.TempDir(), "kept")
	advice := func() string {
		t.Helper()
		must(t, os.Rename(file, kept))
		_, err := w.applyHooked(func() error { return nil })
		must(t, os.Rename(kept, file))
		if err == nil || !strings.Contains(err.Error(), "restore the file") {
			t.Fatalf("err = %v", err)
		}
		return err.Error()
	}
	if got := advice(); !strings.Contains(got, "delete the endpoint") {
		t.Errorf("nothing pending: %s", got)
	}
	if _, err := w.applyHooked(func() error { return errors.New("stopped") }); err == nil {
		t.Fatal("the push was not stopped")
	}
	if _, ok, err := w.s.ledger.Pending(); err != nil || !ok {
		t.Fatalf("pending = %v, %v", ok, err)
	}
	if got := advice(); strings.Contains(got, "delete the endpoint") {
		t.Errorf("pending: %s", got)
	}
}
