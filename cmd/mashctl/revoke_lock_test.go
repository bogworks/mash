package main

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bogworks/mash/internal/config"
	"github.com/bogworks/mash/internal/sap"
	"github.com/bogworks/mash/internal/store"
)

// The name lock is checked again right before a revocation is pushed (ADR 0058, #2676), because the reads before the
// push take seconds. In these tests another administrator takes the lock during those reads: the command pushes
// nothing and says so, and the same command run again finishes the work.

// takeLockDuringReads makes the first real revocation lose the name lock of addr to another administrator after
// apply.RevokeUsers has read the account record and before it pushes: it asks for the revocation time between its two
// reads. free ends the other administrator's lock; taken says whether the lock was taken at all.
func (w againWorld) takeLockDuringReads(addr sap.Address) (free func(), taken *bool) {
	w.t.Helper()
	kv := partialKV(w.t, w.confWorld, store.LeaseBucket)
	key := "limits-lock." + addr.Flat()
	taken = new(bool)
	lose := func(at time.Time) func() time.Time {
		return func() time.Time {
			if !*taken {
				*taken = true
				v := `{"owner":"other","until":"` + time.Now().Add(time.Minute).UTC().Format(time.RFC3339) + `"}`
				if _, err := kv.Put(w.ctx, key, []byte(v)); err != nil {
					w.t.Error(err)
				}
			}
			return at
		}
	}
	prev, prevAt := revokeUsers, revokeUsersAt
	w.t.Cleanup(func() { revokeUsers, revokeUsersAt = prev, prevAt })
	revokeUsers = func(ctx context.Context, cfg config.Config, env func(string) string, n int, users []string, out io.Writer, now func() time.Time, check func(context.Context) error) (int, error) {
		return revokeUserKeys(ctx, cfg, env, n, users, out, lose(now()), check)
	}
	revokeUsersAt = func(ctx context.Context, cfg config.Config, env func(string) string, n int, at map[string]time.Time, out io.Writer, check func(context.Context) error) (int, error) {
		var users []string
		for u := range at {
			users = append(users, u)
		}
		return revokeKeysAt(ctx, cfg, env, n, users, at, out, lose(time.Now()), check)
	}
	return func() {
		if err := kv.Delete(w.ctx, key); err != nil {
			w.t.Error(err)
		}
	}, taken
}

const lostLockText = "the lock of acme_demo_alice was lost or is about to expire; nothing further was changed; try again: the lock was lost or is about to expire"

// lostLockRun checks the run that lost its lock: exit 1 and the error (all space run together) with its hint.
func lostLockRun(t *testing.T, r confRan, taken bool, want string) {
	t.Helper()
	t.Logf("exit %d\n%s%s", r.code, r.out, r.errs)
	if !taken {
		t.Fatal("the lock was not lost during the reads, so this proves nothing")
	}
	if r.code != 1 || r.out != "" || !strings.HasSuffix(flat(r.errs), "error: "+want) {
		t.Errorf("%d %q %q, want it to end with %q", r.code, r.out, flat(r.errs), want)
	}
}

func TestEndpointDeleteLosesTheLockBeforeThePush(t *testing.T) {
	w := newAgainWorld(t)
	w.do("endpoint", "create", againAlice)
	creds := w.keepCreds(againAlice)
	free, taken := w.takeLockDuringReads(againAddr(t, againAlice))
	r := w.run("endpoint", "delete", againAlice, "--yes")
	lostLockRun(t, r, *taken, lostLockText+"; nothing was revoked; the key is still valid; the delete stays pending until it is run again hint: mashctl endpoint delete "+againAlice)
	if !w.accepts(creds) {
		t.Error("the key was cancelled")
	}
	if _, err := os.Stat(w.credsPath(againAlice)); err != nil {
		t.Errorf("creds file: %v", err)
	}
	if m, found, err := w.adm.RetiredMarker(w.ctx, againAddr(t, againAlice)); err != nil || !found || !m.IsPending() {
		t.Errorf("marker %+v %v %v, want a pending one", m, found, err)
	}
	w.key(againAlice) // the directory record is still there
	free()
	w.do("endpoint", "delete", againAlice, "--yes")
	if w.accepts(creds) {
		t.Error("the key still works after the second run")
	}
}

func TestEndpointDeleteAgainLosesTheLockBeforeThePush(t *testing.T) {
	w := newAgainWorld(t)
	w.do("endpoint", "create", againAlice)
	key, creds := w.key(againAlice), w.keepCreds(againAlice)
	w.do("endpoint", "delete", againAlice, "--yes")
	w.setRevocation(key, 0)
	free, taken := w.takeLockDuringReads(againAddr(t, againAlice))
	r := w.run("endpoint", "delete", againAlice)
	lostLockRun(t, r, *taken, lostLockText+"; nothing was revoked hint: mashctl endpoint delete "+againAlice)
	if !w.accepts(creds) {
		t.Fatal("the key was cancelled")
	}
	free()
	if r := w.run("endpoint", "delete", againAlice); r.code != 0 || r.out != againLine {
		t.Fatalf("second run: %d %q %q", r.code, r.out, r.errs)
	}
	if w.accepts(creds) {
		t.Error("the key still works after the second run")
	}
}

func TestEndpointReissueLosesTheLockBeforeThePush(t *testing.T) {
	for _, supplied := range []bool{false, true} {
		t.Run(map[bool]string{false: "key made here", true: "public key given"}[supplied], func(t *testing.T) {
			w := newAgainWorld(t)
			w.do("endpoint", "create", againAlice)
			key, creds := w.key(againAlice), w.keepCreds(againAlice)
			args := []string{"endpoint", "reissue", againAlice}
			if supplied {
				dir := t.TempDir()
				_, file, _ := epKey(t, dir, "alice")
				args = append(args, "--out", filepath.Join(dir, "alice.join"), "--public-key", file)
			}
			free, taken := w.takeLockDuringReads(againAddr(t, againAlice))
			r := w.run(args...)
			lostLockRun(t, r, *taken, "enroll: the old key "+key[:8]+"... was not revoked, nothing else was changed: mash: "+lostLockText+
				"; the endpoint may be partly reissued hint: mashctl "+strings.Join(args, " "))
			if w.key(againAlice) != key || !w.accepts(creds) {
				t.Fatal("the key was changed or cancelled")
			}
			free()
			w.do(args...)
			if w.key(againAlice) == key || w.accepts(creds) {
				t.Error("the second run did not replace and cancel the key")
			}
		})
	}
}

func TestEndpointRenewLosesTheLockBeforeThePush(t *testing.T) {
	m := newRenewTwoMachines(t)
	free, taken := againWorld{confWorld: m.w}.takeLockDuringReads(m.addr)
	r := m.w.run("endpoint", "renew", againAlice)
	lostLockRun(t, r, *taken, againAlice+" uses the new credential, but the old one is not cancelled: mash: "+lostLockText+
		"; run the same command again hint: mashctl endpoint renew "+againAlice)
	sent := m.mailed()
	if !m.accepted(m.old, m.seed) || !m.accepted(sent, m.seed) {
		t.Fatal("a credential was cancelled")
	}
	free()
	m.w.do("endpoint", "renew", againAlice)
	if m.accepted(m.old, m.seed) || !m.accepted(sent, m.seed) || m.mailed() != sent {
		t.Error("the second run did not cancel the old credential and keep the new one")
	}
}
