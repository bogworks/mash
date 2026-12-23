package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/jwt/v2"

	"github.com/bogworks/mash/internal/apply"
	"github.com/bogworks/mash/internal/sap"
)

// issueRevision is the revision of the issue record entry of pub: it moves with every write.
func (h *fleetEnv) issueRevision(pub string) uint64 {
	h.t.Helper()
	e, err := h.issuedKV().Get(context.Background(), pub)
	if err != nil {
		h.t.Fatal(err)
	}
	return e.Revision()
}

// outIat is the issue time of the credential in the output file.
func outIat(t *testing.T, path string, a sap.Address, join bool) int64 {
	t.Helper()
	_, iat, err := epOutUser(path, a, join)
	if err != nil {
		t.Fatal(err)
	}
	return iat
}

func passSecond(sec int64) {
	for time.Now().Unix() <= sec {
		time.Sleep(10 * time.Millisecond)
	}
}

// With this machine's clock behind the revocation of a live key, nothing is signed for it: no issue record, no output,
// and the staged key or the marker stays. The same command finishes once the revocation is in the past.
func TestEndpointClockBehindTheRevocation(t *testing.T) {
	h := newFleetEnv(t)
	fakeRevoke(t, nil)
	for _, verb := range []string{"create", "reissue"} {
		for _, mode := range []string{"creds", "join", "join-written", "public-key"} {
			if verb == "reissue" && mode == "creds" {
				mode = "creds-staged"
			}
			t.Run(verb+" "+mode, func(t *testing.T) {
				ahead := time.Now().Add(time.Hour).Truncate(time.Second)
				a := ad("cb-" + verb + "-" + mode)
				pub := h.seedNoRecord(a)
				h.recordTaggedAt(a, pub, renewTag, ahead.Add(time.Second))
				fakeKeyRevokedAt(t, pub, ahead)
				dir := t.TempDir()
				out, pending, join := h.creds(a), h.creds(a)+".pending", false
				args := []string{"endpoint", verb, a.String()}
				if mode == "join" || mode == "join-written" || mode == "public-key" {
					out, join = filepath.Join(dir, "x.join"), true
					pending = out + ".pending"
					args = append(args, "--out", out)
				}
				staged := credsSeed(t, h.creds(a))
				switch mode {
				case "public-key":
					args = append(args, "--public-key", pubFile(t, pub))
					if verb == "reissue" { // the marker of a stopped run
						staged = epMarker(pub, a)
					} else {
						staged = nil
					}
				case "join-written":
					raw, err := os.ReadFile(h.creds(a))
					if err != nil {
						t.Fatal(err)
					}
					base := joinBase{servers: []string{"nats://127.0.0.1:1"}}
					if err := writeJoinFile(out, base.withCreds(a.String(), raw)); err != nil {
						t.Fatal(err)
					}
				}
				if staged != nil {
					if err := os.WriteFile(pending, staged, 0o600); err != nil {
						t.Fatal(err)
					}
				}
				rev := h.issueRevision(pub)
				before := epSnapshot(t, h, h.dir, dir)
				for _, extra := range [][]string{nil, {"--json"}} {
					so, se, code := h.run(append(args, extra...)...)
					t.Logf("%v exit %d\nstdout: %s\nstderr: %s", extra, code, so, se)
					all := flat(so + se)
					if code != 1 || !strings.Contains(all, "this machine's clock is behind the revocation of the key "+pub[:8]+"...") ||
						!strings.Contains(all, "mashctl endpoint "+verb+" "+a.String()) || strings.Contains(all, "nothing was changed") {
						t.Fatalf("%v: %d %q %q", extra, code, so, se)
					}
				}
				if got := h.issueRevision(pub); got != rev {
					t.Errorf("an issue record was written: %d, was %d", got, rev)
				}
				if got := epSnapshot(t, h, h.dir, dir); got != before {
					t.Errorf("state changed:\n%s\nwas:\n%s", got, before)
				}

				past := time.Now().Add(-time.Hour)
				fakeKeyRevokedAt(t, pub, past)
				if so, se, code := h.run(args...); code != 0 {
					t.Fatalf("after: %d %q %q", code, so, se)
				}
				if staged != nil && !gone(t, pending) {
					t.Error("the pending file was left")
				}
				if join {
					if _, err := os.Lstat(out); err != nil {
						t.Error(err)
					}
				}
			})
		}
	}
}

// renewedFake is fakeRenew for an endpoint that takes its new credential at once, so that a renewal cancels the old
// one; its revocations are also the ones create and reissue read.
func renewedFake(t *testing.T, h *fleetEnv, on *sap.Address) *renewFake {
	t.Helper()
	fakeRevoke(t, nil)
	f := fakeRenew(t, func(int) []apply.ConnzConn {
		msgs := h.inboxMessages(*on)
		if len(msgs) == 0 {
			return nil
		}
		uc, err := jwt.DecodeUserClaims(string(msgs[len(msgs)-1].Data))
		if err != nil {
			t.Error(err)
			return nil
		}
		return []apply.ConnzConn{connOf(uc)}
	})
	fakeKeyRevoked(t, func(p string) (bool, error) {
		f.mu.Lock()
		defer f.mu.Unlock()
		_, ok := f.revoked[p]
		return ok, nil
	})
	return f
}

// stoppedRun leaves what a run that was stopped after it wrote its output leaves: the output and the staged key.
func stoppedRun(t *testing.T, h *fleetEnv, verb string, a sap.Address, join bool) (args []string, out string) {
	t.Helper()
	args, out = []string{"endpoint", verb, a.String()}, h.creds(a)
	if join {
		out = filepath.Join(t.TempDir(), "x.join")
		args = append(args, "--out", out)
	}
	if verb == "reissue" {
		h.seed(a)
		if code := killAt(h, &epBeforeVerify, args...); code != -1 {
			t.Fatalf("not stopped: %d", code)
		}
		if gone(t, out+".pending") {
			t.Fatal("no staged key")
		}
		return args, out
	}
	if so, se, code := h.run(args...); code != 0 {
		t.Fatalf("create: %d %q %q", code, so, se)
	}
	var creds []byte
	var err error
	if join {
		creds, err = readJoinCreds(out)
	} else {
		creds, err = os.ReadFile(out)
	}
	if err != nil {
		t.Fatal(err)
	}
	kp, err := jwt.ParseDecoratedUserNKey(creds)
	if err != nil {
		t.Fatal(err)
	}
	seed, _ := kp.Seed()
	if err := os.WriteFile(out+".pending", seed, 0o600); err != nil {
		t.Fatal(err)
	}
	return args, out
}

// A renewal between a stopped run and its rerun cancels the credential in the output: the rerun replaces it. With no
// renewal the rerun leaves the output as it is.
func TestEndpointStagedRerunAfterARenewal(t *testing.T) {
	h := newFleetEnv(t)
	var on sap.Address
	f := renewedFake(t, h, &on)
	for _, c := range []struct {
		name, verb   string
		join, renews bool
	}{
		{"create-join", "create", true, true},
		{"create-creds", "create", false, true},
		{"reissue-join", "reissue", true, true},
		{"create-join-kept", "create", true, false},
		{"create-creds-kept", "create", false, false},
		{"reissue-join-kept", "reissue", true, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			a := ad("rn-" + c.name)
			on = a
			args, out := stoppedRun(t, h, c.verb, a, c.join)
			was, err := os.ReadFile(out)
			if err != nil {
				t.Fatal(err)
			}
			old := outIat(t, out, a, c.join)
			var cutoff time.Time
			if c.renews {
				if so, se, code := h.run("endpoint", "renew", a.String(), "--wait", "5s"); code != 0 {
					t.Fatalf("renew: %d %q %q", code, so, se)
				}
				f.mu.Lock()
				cutoff = f.revoked[userOf(t, h, a)]
				f.mu.Unlock()
				if cutoff.IsZero() || cutoff.Unix() < old {
					t.Fatalf("the renewal did not cancel the file: cutoff %v, iat %d", cutoff, old)
				}
			}
			so, se, code := h.run(args...)
			if code != 0 || !gone(t, out+".pending") {
				t.Fatalf("%d %q %q", code, so, se)
			}
			got, err := os.ReadFile(out)
			if err != nil {
				t.Fatal(err)
			}
			if !c.renews {
				if !bytes.Equal(got, was) {
					t.Error("the output changed")
				}
				return
			}
			if iat := outIat(t, out, a, c.join); iat <= cutoff.Unix() {
				t.Errorf("iat %d is not later than the revocation %d", iat, cutoff.Unix())
			}
			if fi, err := os.Stat(out); err != nil || fi.Mode().Perm() != 0o600 {
				t.Errorf("mode: %v %v", fi.Mode(), err)
			}
		})
	}
}

// The boundary of the rerun: a credential issued at the revocation time is cancelled and replaced, one issued a second
// later is kept.
func TestEndpointStagedRerunAtTheRevocationTime(t *testing.T) {
	h := newFleetEnv(t)
	fakeRevoke(t, nil)
	for _, verb := range []string{"create", "reissue"} {
		for _, before := range []time.Duration{0, time.Second} {
			name := verb + "-at"
			if before != 0 {
				name = verb + "-after"
			}
			t.Run(name, func(t *testing.T) {
				fakeKeyRevoked(t, func(string) (bool, error) { return false, nil })
				a := ad("eq-" + name)
				args, out := stoppedRun(t, h, verb, a, true)
				was, err := os.ReadFile(out)
				if err != nil {
					t.Fatal(err)
				}
				iat := outIat(t, out, a, true)
				cutoff := time.Unix(iat, 0).Add(-before)
				pub := userOf(t, h, a)
				h.recordTaggedAt(a, pub, renewTag, time.Unix(iat+1, 0))
				fakeKeyRevokedAt(t, pub, cutoff)
				passSecond(iat)
				if so, se, code := h.run(args...); code != 0 || !gone(t, out+".pending") {
					t.Fatalf("%d %q %q", code, so, se)
				}
				got, err := os.ReadFile(out)
				if err != nil {
					t.Fatal(err)
				}
				if replaced := !bytes.Equal(got, was); replaced != (before == 0) {
					t.Errorf("replaced: %v", replaced)
				}
				if now := outIat(t, out, a, true); now <= cutoff.Unix() {
					t.Errorf("iat %d is not later than the revocation %d", now, cutoff.Unix())
				}
			})
		}
	}
}
