package main

import (
	"context"
	"io"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bogworks/mash/internal/admin"
	"github.com/bogworks/mash/internal/config"
	"github.com/bogworks/mash/internal/enroll"
	"github.com/bogworks/mash/internal/sap"
	"github.com/bogworks/mash/internal/store"
	"github.com/nats-io/jwt/v2"
)

// goneRefusal checks a refusal for a deleted address: the message says why, names no new key, and the only hint moves
// pending aside, or there is none when pending is "".
func goneRefusal(t *testing.T, so, se string, code int, why, pending string) {
	t.Helper()
	hint := ""
	if pending != "" {
		hint = epAsideHint(pending, "")
	}
	said := squeezed(se)
	if code != 1 || so != "" || !strings.Contains(said, squeezed(why)) ||
		!strings.Contains(said, squeezed("the address was deleted and cannot be used again")) ||
		strings.Contains(said, squeezed("new key")) || !hinted(se, hint) {
		t.Errorf("%d %q %q, want %q and hint %q", code, so, se, why, hint)
	}
}

// goneStates each make the address a deleted one whose key pub cannot be signed, for a different reason.
var goneStates = []struct {
	name, why string
	make      func(t *testing.T, h *fleetEnv, a sap.Address, pub string)
}{
	{"revoked", "was revoked", func(t *testing.T, h *fleetEnv, a sap.Address, pub string) {
		h.seed(a)
		if _, se, code := h.run("endpoint", "delete", a.String(), "--yes"); code != 0 {
			t.Fatalf("delete: %d %q", code, se)
		}
		fakeKeyRevoked(t, func(p string) (bool, error) { return p == pub, nil })
	}},
	{"no record", "has no issue record", func(t *testing.T, h *fleetEnv, a sap.Address, pub string) {
		if _, err := h.adminOf().Provision(context.Background(), a, pub, h.accountPub(), "", admin.Meta{}); err != nil {
			t.Fatal(err)
		}
		h.markRetired(a, store.RetiredPending)
		fakeKeyRevoked(t, func(p string) (bool, error) { return p == pub, nil })
	}},
	{"no room", "has no room for another entry", func(t *testing.T, h *fleetEnv, a sap.Address, pub string) {
		if _, err := h.adminOf().Provision(context.Background(), a, pub, h.accountPub(), "", admin.Meta{}); err != nil {
			t.Fatal(err)
		}
		at := time.Now().Add(-time.Hour)
		h.recordTaggedAt(a, pub, renewTag, at)
		for h.issuedHistory0(pub) < store.IssuedMinHistory-1 {
			h.recordAt(a, pub, at.Add(-time.Hour))
		}
		h.oldIssuedStream()
		h.markRetired(a, store.RetiredPending)
		fakeKeyRevokedAt(t, pub, at.Add(-time.Second))
	}},
}

// create --public-key with a key that cannot be signed, at a deleted address: with no rotation marker there is no file
// to move and no hint, and with one the hint only moves it.
func TestEndpointGoneAddressSuppliedKey(t *testing.T) {
	for _, s := range goneStates {
		for _, marker := range []bool{false, true} {
			for _, dry := range []bool{false, true} {
				name := s.name + map[bool]string{true: ", marker"}[marker] + map[bool]string{true: ", dry-run"}[dry]
				t.Run(name, func(t *testing.T) {
					h := markerEnv(t)
					a := ad("gone-key")
					out := filepath.Join(t.TempDir(), "g.join")
					pub, file, _ := epKey(t, t.TempDir(), "k")
					s.make(t, h, a, pub)
					args := []string{"endpoint", "create", a.String(), "--out", out, "--public-key", file}
					if dry {
						args = append(args, "--dry-run")
					}
					pending := ""
					if marker {
						pending = out + ".pending"
						mustWrite(t, pending, epMarker(pub, a, false))
					}
					so, se, code := h.run(args...)
					goneRefusal(t, so, se, code, s.why, pending)
				})
			}
		}
	}
}

// A staged key that cannot be signed, at a deleted address: the hint only moves the .pending file.
func TestEndpointGoneAddressStagedKey(t *testing.T) {
	for _, s := range goneStates[1:] {
		for _, dry := range []bool{false, true} {
			t.Run(s.name+map[bool]string{true: ", dry-run"}[dry], func(t *testing.T) {
				h := markerEnv(t)
				a := ad("gone-staged")
				pub, _, seed := epKey(t, t.TempDir(), "k")
				s.make(t, h, a, pub)
				pending := h.creds(a) + ".pending"
				mustWrite(t, pending, seed)
				args := []string{"endpoint", "create", a.String()}
				if dry {
					args = append(args, "--dry-run")
				}
				so, se, code := h.run(args...)
				// a dry run asks whether the address was deleted before it gets to the room
				if s.name == "no room" && dry {
					if code != 1 || !strings.Contains(flat(se), "was deleted and its address cannot be used again") || !hinted(se, epAsideHint(pending, "")) {
						t.Errorf("%d %q %q", code, so, se)
					}
					return
				}
				goneRefusal(t, so, se, code, s.why, pending)
			})
		}
	}
}

// An address deleted while a reissue waits for its lock, after another run moved the endpoint to the supplied key: the
// refusal that nothing would be rotated names no new key.
func TestEndpointGoneAddressKeyUnchangedDuringReissue(t *testing.T) {
	h := markerEnv(t)
	a := ad("gone-same")
	h.seed(a)
	pub, file, _ := epKey(t, t.TempDir(), "k")
	epBeforeReissueLock = func() {
		if _, err := enroll.Reissue(context.Background(), enroll.Deps{Keys: h.keys(), Admin: h.adminOf(), Account: h.accountPub(),
			Revoke: func(context.Context, admin.NameLock, string) error { return nil }}, a, pub); err != nil {
			t.Error(err)
		}
		h.markRetired(a, store.RetiredPending)
	}
	t.Cleanup(func() { epBeforeReissueLock = nil })
	so, se, code := h.run("endpoint", "reissue", a.String(), "--out", filepath.Join(t.TempDir(), "g.join"), "--public-key", file)
	goneRefusal(t, so, se, code, "already this endpoint's key", "")
}

// An address deleted while renew runs, the delete stopped with the record still there: the refusal of the revoked key
// hints no reissue.
func TestEndpointGoneAddressDuringRenew(t *testing.T) {
	for _, when := range []string{"before the push", "after the push"} {
		t.Run(when, func(t *testing.T) {
			h := newFleetEnv(t)
			a := ad("gone-renew")
			h.seed(a)
			f := renewAtProof(t, h, a, true, func(f *renewFake, uc *jwt.UserClaims) {
				if when == "before the push" {
					h.markRetired(a, store.RetiredPending)
					f.revoked[uc.Subject] = time.Unix(uc.IssuedAt+1, 0)
				}
			})
			if when == "after the push" {
				push := revokeUsersAt
				revokeUsersAt = func(ctx context.Context, cfg config.Config, env func(string) string, n int, at map[string]time.Time, out io.Writer, check func(context.Context) error) (int, error) {
					acked, err := push(ctx, cfg, env, n, at, out, check)
					h.markRetired(a, store.RetiredPending)
					f.mu.Lock()
					defer f.mu.Unlock()
					for k, v := range at {
						f.revoked[k] = v.Add(time.Second)
					}
					return acked, err
				}
			}
			so, se, code := h.run("endpoint", "renew", a.String())
			goneRefusal(t, so, se, code, "a server holds a revocation", "")
		})
	}
}

// An address deleted while a reissue waits for its lock, the record still there: the refusal of the key names no new
// key and no reissue.
func TestEndpointGoneAddressDuringReissue(t *testing.T) {
	for _, staged := range []bool{false, true} {
		t.Run(map[bool]string{false: "supplied key", true: "staged key"}[staged], func(t *testing.T) {
			h := markerEnv(t)
			a := ad("gone-meanwhile")
			h.seed(a)
			pub, file, seed := epKey(t, t.TempDir(), "k")
			gone := false
			fakeKeyRevoked(t, func(p string) (bool, error) { return gone && p == pub, nil })
			epBeforeReissueLock = func() { h.markRetired(a, store.RetiredPending); gone = true }
			t.Cleanup(func() { epBeforeReissueLock = nil })
			args := []string{"endpoint", "reissue", a.String()}
			pending, why := "", "revoked"
			if staged {
				pending = h.creds(a) + ".pending"
				mustWrite(t, pending, seed)
			} else {
				args = append(args, "--out", filepath.Join(t.TempDir(), "g.join"), "--public-key", file)
			}
			so, se, code := h.run(args...)
			if !gone {
				t.Fatalf("the hook did not run: %d %q", code, se)
			}
			goneRefusal(t, so, se, code, why, pending)
		})
	}
}

// An address deleted after the first checks of a reissue, before its lock, by which time another run had moved the
// endpoint to the supplied key: the refusal that nothing would be rotated names no new key.
func TestEndpointGoneAddressKeyUnchangedBeforeTheLock(t *testing.T) {
	h := markerEnv(t)
	a := ad("gone-early")
	h.seed(a)
	pub, file, _ := epKey(t, t.TempDir(), "k")
	ran := false
	fakeKeyRevoked(t, func(p string) (bool, error) {
		if p == pub && !ran {
			ran = true
			if _, err := enroll.Reissue(context.Background(), enroll.Deps{Keys: h.keys(), Admin: h.adminOf(), Account: h.accountPub(),
				Revoke: func(context.Context, admin.NameLock, string) error { return nil }}, a, pub); err != nil {
				t.Error(err)
			}
			h.markRetired(a, store.RetiredPending)
		}
		return false, nil
	})
	so, se, code := h.run("endpoint", "reissue", a.String(), "--out", filepath.Join(t.TempDir(), "g.join"), "--public-key", file)
	if !ran {
		t.Fatal("the seam did not run")
	}
	goneRefusal(t, so, se, code, "already this endpoint's key", "")
}
