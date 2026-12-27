package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/jwt/v2"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/nats-io/nkeys"

	"github.com/bogworks/mash/internal/apply"
	"github.com/bogworks/mash/internal/config"
	"github.com/bogworks/mash/internal/sap"
	"github.com/bogworks/mash/internal/store"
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
						staged = epMarker(pub, a, false)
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
				real := map[bool]string{} // the answer of the real run, by --json
				for _, extra := range [][]string{nil, {"--json"}, {"--dry-run"}, {"--json", "--dry-run"}} {
					so, se, code := h.run(append(args, extra...)...)
					asJSON := slices.Contains(extra, "--json")
					if !slices.Contains(extra, "--dry-run") {
						real[asJSON] = so + se
					} else if !sameButDryRun(unkept(so+se), unkept(real[asJSON])) {
						t.Errorf("%v: %q, want the answer of the real run %q", extra, so+se, real[asJSON])
					}
					t.Logf("%v exit %d\nstdout: %s\nstderr: %s", extra, code, so, se)
					all := flat(so + se)
					if code != 1 || !strings.Contains(all, "this machine's clock is behind the revocation of the key "+pub[:8]+"...") ||
						!strings.Contains(all, "mashctl endpoint "+verb+" "+a.String()) || strings.Contains(unkept(all), "nothing was changed") {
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

// replacingRun leaves a create that was stopped after it wrote the creds file, and a renewal of its key since: the
// rerun has to replace the file. cutoff is the revocation.
func replacingRun(t *testing.T, h *fleetEnv, name string) (a sap.Address, args []string, pub string, cutoff time.Time) {
	t.Helper()
	fakeKeyRevoked(t, func(string) (bool, error) { return false, nil })
	a = ad(name)
	args, out := stoppedRun(t, h, "create", a, false)
	iat := outIat(t, out, a, false)
	cutoff = time.Unix(iat, 0)
	pub = userOf(t, h, a)
	h.recordTaggedAt(a, pub, renewTag, time.Unix(iat+1, 0))
	fakeKeyRevokedAt(t, pub, cutoff)
	passSecond(iat)
	return a, args, pub, cutoff
}

func mustWrite(t *testing.T, p string, b []byte) {
	t.Helper()
	if err := os.WriteFile(p, b, 0o600); err != nil {
		t.Fatal(err)
	}
}

func mustMove(t *testing.T, from, to string) {
	t.Helper()
	if err := os.Rename(from, to); err != nil {
		t.Fatal(err)
	}
}

// A create was stopped after it wrote the creds file and before the directory had the endpoint, and every credential of
// the account was revoked since. The rerun finishes with a later credential.
func TestEndpointCreateFinishesAfterARevocationWithNoRecord(t *testing.T) {
	h := newFleetEnv(t)
	fakeRevoke(t, nil)
	a := ad("norec")
	out, pending := h.creds(a), h.creds(a)+".pending"
	if err := epPrepDir(filepath.Dir(out)); err != nil {
		t.Fatal(err)
	}
	pub, seed, _, err := epStageKey(pending)
	if err != nil {
		t.Fatal(err)
	}
	uc := jwt.NewUserClaims(pub)
	uc.Name = a.String()
	kp, _, err := h.keys().Account()
	if err != nil {
		t.Fatal(err)
	}
	tok, err := uc.Encode(kp)
	if err != nil {
		t.Fatal(err)
	}
	creds, err := jwt.FormatUserConfig(tok, seed)
	if err != nil {
		t.Fatal(err)
	}
	mustWrite(t, out, creds)
	iat := outIat(t, out, a, false)
	prev := keyRevokedAt
	t.Cleanup(func() { keyRevokedAt = prev })
	keyRevokedAt = func(context.Context, config.Config, func(string) string, int, string, revRead) (apply.KeyRevocationTimes, error) {
		at := time.Unix(iat, 0) // the entry for every key: the key has none of its own
		return apply.KeyRevocationTimes{Latest: at, Earliest: at, Any: true, All: true}, nil
	}
	passSecond(iat)
	so, se, code := h.run("endpoint", "create", a.String())
	if code != 0 || !gone(t, pending) || userOf(t, h, a) != pub || outIat(t, out, a, false) <= iat {
		t.Errorf("%d %q %q", code, so, se)
	}
}

// A lost signing key refuses a create that would replace the creds file, with nothing changed.
func TestEndpointCreateReplaceSigningKeyLost(t *testing.T) {
	h := newFleetEnv(t)
	fakeRevoke(t, nil)
	_, args, _, _ := replacingRun(t, h, "lk-signing")
	kp, err := nkeys.CreateAccount()
	if err != nil {
		t.Fatal(err)
	}
	rec, err := kp.PublicKey()
	if err != nil {
		t.Fatal(err)
	}
	// the record of a signing key, with no signing.nk
	mustWrite(t, filepath.Join(h.env["MASH_KEYS_DIR"], "signing.pub"), []byte(rec+"\n"))
	before := epSnapshot(t, h, h.dir)
	so, se, code := h.run(args...)
	if code != 1 || so != "" || !strings.Contains(unfold(se), "error: signing.nk is missing from ") || !hinted(se, setupFix) {
		t.Fatalf("%d %q %q", code, so, se)
	}
	if got := epSnapshot(t, h, h.dir); got != before {
		t.Errorf("state changed:\n%s\nwas:\n%s", got, before)
	}
}

// While another run holds the lock of the creds file, a create that would replace it is refused; it finishes when run
// again.
func TestEndpointCreateLockBusy(t *testing.T) {
	h := newFleetEnv(t)
	fakeRevoke(t, nil)
	keepFolds(t)
	prev := epLockWait
	epLockWait = 20 * time.Millisecond
	t.Cleanup(func() { epLockWait = prev })
	a, args, _, cutoff := replacingRun(t, h, "lk-busy")
	unlock, err := epLock(h.creds(a) + ".lock")
	if err != nil {
		t.Fatal(err)
	}
	before := epSnapshot(t, h, h.dir)
	for _, extra := range [][]string{nil, {"--json"}} {
		so, se, code := h.run(append(args, extra...)...)
		t.Logf("%v exit %d\nstdout: %s\nstderr: %s", extra, code, so, se)
		if code != 1 || !strings.Contains(flat(so+se), "another run is writing ") {
			t.Fatalf("%d %q %q", code, so, se)
		}
		for _, l := range strings.Split(se, "\n") {
			if len(l) > 80 && !strings.Contains(l, "/") {
				t.Errorf("a line of %d columns: %q", len(l), l)
			}
		}
	}
	if got := epSnapshot(t, h, h.dir); got != before {
		t.Errorf("state changed:\n%s\nwas:\n%s", got, before)
	}
	unlock()
	if so, se, code := h.run(args...); code != 0 || !gone(t, h.creds(a)+".pending") {
		t.Fatalf("after: %d %q %q", code, so, se)
	}
	if outIat(t, h.creds(a), a, false) <= cutoff.Unix() {
		t.Error("the credential was not replaced")
	}
}

// keepFolds keeps the line breaks of what a run writes to stderr, for a test that reads the width of the lines.
func keepFolds(t *testing.T) {
	prev := rawStderr
	rawStderr = true
	t.Cleanup(func() { rawStderr = prev })
}

// oldIssuedStream makes the issue record bucket one of the first version: 8 entries of a key, and no history marker.
func (h *fleetEnv) oldIssuedStream() {
	h.t.Helper()
	h.unmarkIssuedStream()
	ctx := context.Background()
	js, err := jetstream.New(h.e.Conn(h.t, h.e.AdminCreds))
	if err != nil {
		h.t.Fatal(err)
	}
	s, err := js.Stream(ctx, store.IssuedStreamName)
	if err != nil {
		h.t.Fatal(err)
	}
	info, err := s.Info(ctx)
	if err != nil {
		h.t.Fatal(err)
	}
	sc := info.Config
	sc.MaxMsgsPerSubject = store.IssuedMinHistory
	if _, err := js.UpdateStream(ctx, sc); err != nil {
		h.t.Fatal(err)
	}
}

// A renewed key whose record could not take one more entry and still be provably complete is not signed again: after
// that no command could revoke it. In a bucket of the first version the hint is mashctl init, and after what init does
// to the bucket the same command succeeds. In a bucket that already keeps the most entries init changes nothing, and
// there is no hint.
func TestEndpointRenewedKeyWithNoRoomInItsRecord(t *testing.T) {
	keepFolds(t)
	for _, old := range []bool{true, false} {
		for _, verb := range []string{"create", "reissue"} {
			for _, mode := range []string{"creds-staged", "join-staged", "public-key"} {
				t.Run(fmt.Sprintf("old-%v %s %s", old, verb, mode), func(t *testing.T) {
					h := newFleetEnv(t)
					fakeRevoke(t, nil)
					a := ad("nr-" + verb + "-" + mode)
					pub := h.seedNoRecord(a)
					at := time.Now().Add(-time.Minute).Truncate(time.Second)
					for i := range store.IssuedMinHistory - 2 {
						h.recordAt(a, pub, at.Add(time.Duration(i-10)*time.Second))
					}
					h.recordTaggedAt(a, pub, renewTag, at.Add(time.Second))
					if old {
						h.oldIssuedStream()
					} else {
						h.unmarkIssuedStream()
					}
					fakeKeyRevokedAt(t, pub, at)
					dir := t.TempDir()
					out, pending := h.creds(a), h.creds(a)+".pending"
					args := []string{"endpoint", verb, a.String()}
					staged := credsSeed(t, h.creds(a))
					if mode != "creds-staged" {
						out = filepath.Join(dir, "x.join")
						pending = out + ".pending"
						args = append(args, "--out", out)
					}
					what := "the staged key " + pending
					if mode == "public-key" {
						args = append(args, "--public-key", pubFile(t, pub))
						what = fmt.Sprintf("the public key %.8s...", pub)
						if verb == "reissue" { // the marker of a stopped run
							staged = epMarker(pub, a, false)
						} else {
							staged = nil
						}
					}
					if staged != nil {
						mustWrite(t, pending, staged)
					}
					// A create with a good credential in its creds file signs nothing and is not refused (#3156): without
					// that file the run has to sign.
					if verb == "create" && mode == "creds-staged" {
						mustMove(t, out, out+".kept")
					}
					rev := h.issueRevision(pub)
					before := epSnapshot(t, h, h.dir, dir)
					want := "the issue record of " + what + " has no room for another entry: its bucket has no history marker, so with one more entry mashctl could not show that the history is complete, and endpoint reissue and endpoint delete would then refuse the key; nothing was changed"
					hint := ""
					if old {
						hint = setupFix
					} else if mode == "public-key" && verb == "reissue" {
						// no remedy of its own, but the marker goes: another key would be sent back to this one
						hint = "mv -n " + pending + " " + pending + ".old && mash key create --out NAME.seed"
					}
					for _, extra := range [][]string{nil, {"--json"}} {
						so, se, code := h.run(append(args, extra...)...)
						t.Logf("%v exit %d\nstdout: %s\nstderr: %s", extra, code, so, se)
						if extra == nil {
							// a line may be broken at a path, so compare with all space taken out
							squeeze := func(s string) string { return strings.Join(strings.Fields(s), "") }
							if code != 1 || so != "" || !strings.Contains(squeeze(se), squeeze(want)) || !hinted(se, hint) {
								t.Fatalf("%d %q %q", code, so, se)
							}
							for _, l := range strings.Split(se, "\n") {
								if len(l) > 80 && !strings.Contains(l, "/") {
									t.Errorf("a line of %d columns: %q", len(l), l)
								}
							}
							continue
						}
						var got struct{ Error, Hint string }
						if err := json.Unmarshal([]byte(so), &got); err != nil || code != 1 || unkept(got.Error) != want || got.Hint != hint {
							t.Fatalf("%d %v %q %q", code, err, so, se)
						}
					}
					if got := h.issueRevision(pub); got != rev {
						t.Errorf("an issue record was written: %d, was %d", got, rev)
					}
					if got := epSnapshot(t, h, h.dir, dir); got != before {
						t.Errorf("state changed:\n%s\nwas:\n%s", got, before)
					}
					// what mashctl init does to the buckets
					if err := h.adminOf().Init(context.Background()); err != nil {
						t.Fatal(err)
					}
					so, se, code := h.run(args...)
					if !old {
						if code != 1 || !strings.Contains(flat(se), "has no room for another entry") {
							t.Fatalf("after init: %d %q %q", code, so, se)
						}
						return
					}
					if code != 0 {
						t.Fatalf("after init: %d %q %q", code, so, se)
					}
					if staged != nil && !gone(t, pending) {
						t.Error("the pending file was left")
					}
					if _, err := os.Lstat(out); err != nil {
						t.Error(err)
					}
				})
			}
		}
	}
}

// A renewal that ends after a create's rerun first read the revocations, and before it decides to keep the output, has
// cancelled that output: it is written again.
func TestEndpointCreateCancelledBeforeTheOutputIsKept(t *testing.T) {
	for _, join := range []bool{false, true} {
		t.Run(map[bool]string{false: "creds", true: "join"}[join], func(t *testing.T) {
			h := newFleetEnv(t)
			fakeRevoke(t, nil)
			fakeKeyRevoked(t, func(string) (bool, error) { return false, nil })
			a := ad("kept")
			args, out := stoppedRun(t, h, "create", a, join)
			pub, old := userOf(t, h, a), outIat(t, out, a, join)
			var cutoff time.Time
			ran := 0
			epBeforeKeepCheck = func() {
				ran++
				if !nameLockTaken(h, a, freeLockWait) {
					t.Error("the name lock is held already")
				}
				// This create holds the lock renew takes here, so the renewal is made as on another host.
				h.recordTaggedAt(a, pub, renewTag, time.Unix(old+1, 0))
				cutoff = time.Unix(old, 0)
				fakeKeyRevokedAt(t, pub, cutoff)
				passSecond(old)
			}
			t.Cleanup(func() { epBeforeKeepCheck = nil })
			so, se, code := h.run(args...)
			if code != 0 || ran != 1 || !gone(t, out+".pending") {
				t.Fatalf("%d (seam ran %d times) %q %q", code, ran, so, se)
			}
			if cutoff.IsZero() || cutoff.Unix() < old {
				t.Fatalf("the renewal did not cancel the file: cutoff %v, iat %d", cutoff, old)
			}
			if iat := outIat(t, out, a, join); iat <= cutoff.Unix() {
				t.Errorf("iat %d is not later than the revocation %d", iat, cutoff.Unix())
			}
			if got := outSubject(t, out, join); got != pub || userOf(t, h, a) != pub {
				t.Errorf("another key: %s, was %s", got, pub)
			}
			if fileMode(t, out) != 0o600 {
				t.Error("mode")
			}
		})
	}
}

func outSubject(t *testing.T, out string, join bool) string {
	t.Helper()
	creds, err := os.ReadFile(out)
	if join {
		creds, err = readJoinCreds(out)
	}
	if err != nil {
		t.Fatal(err)
	}
	tok, err := jwt.ParseDecoratedJWT(creds)
	if err != nil {
		t.Fatal(err)
	}
	uc, err := jwt.DecodeUserClaims(tok)
	if err != nil {
		t.Fatal(err)
	}
	return uc.Subject
}

// The same for a newer credential of the staged key that is at the output when the create takes its locks. A renewal
// takes the lock of the creds file, which the create holds here, so its record and its revocation are made directly. A
// .pending file that is gone by then leaves no key to sign again, and the create refuses.
func TestEndpointCreateCancelledBeforeTheCredsAreKeptUnderTheLock(t *testing.T) {
	for _, pendingLeft := range []bool{true, false} {
		t.Run(fmt.Sprintf("pending-%v", pendingLeft), func(t *testing.T) {
			h := newFleetEnv(t)
			fakeRevoke(t, nil)
			a, args, pub, _ := replacingRun(t, h, "lk-kept")
			out, pending := h.creds(a), h.creds(a)+".pending"
			seed := credsSeed(t, out)
			prevWait := epLockWait
			epLockWait = 100 * time.Millisecond
			t.Cleanup(func() { epLockWait = prevWait })
			uc := jwt.NewUserClaims(pub)
			uc.Name = a.String()
			kp, _, err := h.keys().Account()
			if err != nil {
				t.Fatal(err)
			}
			tok, err := uc.Encode(kp)
			if err != nil {
				t.Fatal(err)
			}
			newer, err := jwt.FormatUserConfig(tok, seed)
			if err != nil {
				t.Fatal(err)
			}
			mustWrite(t, out, newer)
			iat := outIat(t, out, a, false)
			ran := 0
			epBeforeKeepCheck = func() {
				ran++
				if _, err := epLock(out + ".lock"); !errors.Is(err, errEpBusy) {
					t.Errorf("the output lock is not held: %v", err)
				}
				if !nameLockTaken(h, a, freeLockWait) {
					t.Error("the name lock is held already")
				}
				h.recordTaggedAt(a, pub, renewTag, time.Unix(iat+1, 0))
				fakeKeyRevokedAt(t, pub, time.Unix(iat, 0))
				passSecond(iat)
				if !pendingLeft {
					mustMove(t, pending, filepath.Join(t.TempDir(), "kept"))
				}
			}
			t.Cleanup(func() { epBeforeKeepCheck = nil })
			so, se, code := h.run(args...)
			if ran != 1 {
				t.Fatalf("seam ran %d times: %d %q %q", ran, code, so, se)
			}
			if !pendingLeft {
				if code != 1 || !strings.Contains(flat(se), "another run changed") || !gone(t, pending) || !bytes.Equal(mustRead(t, out), newer) {
					t.Errorf("%d %q %q", code, so, se)
				}
				return
			}
			if code != 0 || !gone(t, pending) {
				t.Fatalf("%d %q %q", code, so, se)
			}
			if now := outIat(t, out, a, false); now <= iat || outSubject(t, out, false) != pub {
				t.Errorf("iat %d is not later than the revocation %d", now, iat)
			}
		})
	}
}

// When the read under the name lock fails, the create refuses: the output and the .pending file stay.
func TestEndpointCreateKeptOutputUnknown(t *testing.T) {
	for _, join := range []bool{false, true} {
		t.Run(map[bool]string{false: "creds", true: "join"}[join], func(t *testing.T) {
			h := newFleetEnv(t)
			fakeRevoke(t, nil)
			fakeKeyRevoked(t, func(string) (bool, error) { return false, nil })
			a := ad("unread")
			args, out := stoppedRun(t, h, "create", a, join)
			epBeforeKeepCheck = func() {
				fakeKeyRevoked(t, func(string) (bool, error) { return false, errors.New("no answer") })
			}
			t.Cleanup(func() { epBeforeKeepCheck = nil })
			was := mustRead(t, out)
			so, se, code := h.run(args...)
			if code != 1 || so != "" || !strings.Contains(flat(se), "cannot tell whether the staged key") || !strings.Contains(flat(se), "nothing was changed") {
				t.Fatalf("%d %q %q", code, so, se)
			}
			if gone(t, out+".pending") || !bytes.Equal(mustRead(t, out), was) {
				t.Error("a file changed")
			}
		})
	}
}

// A name lock that another admin takes while the revocations are read under it: the answer does not count, and the
// create refuses. The output and the .pending file stay.
func TestEndpointCreateKeptOutputLockLost(t *testing.T) {
	for _, join := range []bool{false, true} {
		t.Run(map[bool]string{false: "creds", true: "join"}[join], func(t *testing.T) {
			h := newFleetEnv(t)
			fakeRevoke(t, nil)
			fakeKeyRevoked(t, func(string) (bool, error) { return false, nil })
			a := ad("lost")
			args, out := stoppedRun(t, h, "create", a, join)
			epBeforeKeepCheck = func() {
				fakeKeyRevoked(t, func(string) (bool, error) {
					h.holdNameLock(a)
					return false, nil
				})
			}
			t.Cleanup(func() { epBeforeKeepCheck = nil })
			was := mustRead(t, out)
			so, se, code := h.run(args...)
			if code != 1 || so != "" || !strings.Contains(flat(se), "was lost") || !strings.Contains(flat(se), "nothing was changed") {
				t.Fatalf("%d %q %q", code, so, se)
			}
			if gone(t, out+".pending") || !bytes.Equal(mustRead(t, out), was) {
				t.Error("a file changed")
			}
		})
	}
}

// A key that another run staged at PATH.pending while the server was read is not the finished run's to remove.
func TestEndpointCreateLeavesAnotherPendingFile(t *testing.T) {
	for _, join := range []bool{false, true} {
		t.Run(map[bool]string{false: "creds", true: "join"}[join], func(t *testing.T) {
			h := newFleetEnv(t)
			fakeRevoke(t, nil)
			fakeKeyRevoked(t, func(string) (bool, error) { return false, nil })
			a := ad("staged")
			args, out := stoppedRun(t, h, "create", a, join)
			_, _, other := epKey(t, t.TempDir(), "other")
			ran := 0
			epBeforeKeepCheck = func() {
				ran++
				mustWrite(t, out+".pending", other)
			}
			t.Cleanup(func() { epBeforeKeepCheck = nil })
			was := mustRead(t, out)
			so, se, code := h.run(args...)
			if code != 0 || ran != 1 {
				t.Fatalf("%d (seam ran %d times) %q %q", code, ran, so, se)
			}
			if gone(t, out+".pending") || !bytes.Equal(mustRead(t, out+".pending"), other) {
				t.Error("the other key is not at the pending path")
			}
			if !bytes.Equal(mustRead(t, out), was) {
				t.Error("the output changed")
			}
		})
	}
}

// A renewal cancels the join file between the reads, and meanwhile the staged key is replaced or removed: the run
// refuses. It neither uses nor removes another run's key, and leaves none of its own.
func TestEndpointCreateCancelledAndAnotherPendingFile(t *testing.T) {
	for _, join := range []bool{false, true} {
		for _, swap := range []string{"replaced", "removed"} {
			t.Run(map[bool]string{false: "creds", true: "join"}[join]+"/"+swap, func(t *testing.T) {
				h := newFleetEnv(t)
				fakeRevoke(t, nil)
				a := ad("swapped")
				args, out := stoppedRun(t, h, "create", a, join)
				_, _, other := epKey(t, t.TempDir(), "other")
				var before string
				var was []byte
				ran := 0
				epBeforeKeepCheck = func() {
					ran++
					// This create holds the lock renew takes here, so the renewal is made as on another host.
					iat, pub := outIat(t, out, a, join), userOf(t, h, a)
					h.recordTaggedAt(a, pub, renewTag, time.Unix(iat+1, 0))
					fakeKeyRevokedAt(t, pub, time.Unix(iat, 0))
					passSecond(iat)
					if swap == "replaced" {
						mustWrite(t, out+".pending", other)
					} else if err := os.Remove(out + ".pending"); err != nil {
						t.Fatal(err)
					}
					before, was = epSnapshot(t, h, h.dir, filepath.Dir(out)), mustRead(t, out)
				}
				t.Cleanup(func() { epBeforeKeepCheck = nil })
				so, se, code := h.run(args...)
				if code == 0 || ran != 1 || so != "" || !strings.Contains(flat(se), "another run changed") ||
					!strings.Contains(flat(se), "nothing was changed") {
					t.Fatalf("%d (seam ran %d times) %q %q", code, ran, so, se)
				}
				if swap == "removed" && !gone(t, out+".pending") {
					t.Error("a staged key was left")
				}
				if swap == "replaced" && (gone(t, out+".pending") || !bytes.Equal(mustRead(t, out+".pending"), other)) {
					t.Error("the other key is not at the pending path")
				}
				if !bytes.Equal(mustRead(t, out), was) {
					t.Error("the output changed")
				}
				if got := epSnapshot(t, h, h.dir, filepath.Dir(out)); got != before {
					t.Errorf("state changed:\n%s\nwas:\n%s", got, before)
				}
			})
		}
	}
}

// A refusal that removes the staged key leaves a key that another run put there since it was staged.
func TestEndpointCreateRefusedLeavesAnotherPendingFile(t *testing.T) {
	for _, join := range []bool{false, true} {
		t.Run(map[bool]string{false: "creds", true: "join"}[join], func(t *testing.T) {
			h := newFleetEnv(t)
			fakeRevoke(t, nil)
			fakeKeyRevoked(t, func(string) (bool, error) { return false, nil })
			a := ad("taken")
			args, out := []string{"endpoint", "create", a.String()}, h.creds(a)
			if join {
				out = filepath.Join(t.TempDir(), "x.join")
				args = append(args, "--out", out)
			}
			if code := killAt(h, &epAfterStage, args...); code != -1 {
				t.Fatalf("not stopped: %d", code)
			}
			_, _, other := epKey(t, t.TempDir(), "other")
			ran := 0
			epAfterStage = func() {
				ran++
				h.seed(a) // the address is now another key's
				mustWrite(t, out+".pending", other)
			}
			t.Cleanup(func() { epAfterStage = nil })
			so, se, code := h.run(args...)
			if code == 0 || ran != 1 || !strings.Contains(flat(se), "taken") {
				t.Fatalf("%d (seam ran %d times) %q %q", code, ran, so, se)
			}
			if gone(t, out+".pending") || !bytes.Equal(mustRead(t, out+".pending"), other) {
				t.Error("the other key is not at the pending path")
			}
		})
	}
}
