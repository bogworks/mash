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
	"github.com/nats-io/nkeys"

	"github.com/bogworks/mash/internal/admin"
	"github.com/bogworks/mash/internal/apply"
	"github.com/bogworks/mash/internal/config"
	"github.com/bogworks/mash/internal/enroll"
	"github.com/bogworks/mash/internal/joinfile"
	"github.com/bogworks/mash/internal/mint"
	"github.com/bogworks/mash/internal/sap"
	"github.com/bogworks/mash/internal/store"
)

// noRoomKey records pub for a until its history has no room for another entry, in a bucket with no history marker:
// with old one of the first version, which mashctl init raises, else one that already keeps the most entries.
func (h *fleetEnv) noRoomKey(a sap.Address, pub string, old bool) {
	h.t.Helper()
	at := time.Now().Add(-time.Hour)
	for i := range store.IssuedMinHistory - 1 {
		h.recordAt(a, pub, at.Add(time.Duration(i)*time.Second))
	}
	if old {
		h.oldIssuedStream()
	} else {
		h.unmarkIssuedStream()
	}
}

// create and reissue, run again for a key that no server revokes, refuse it before anything is written when one more
// issue record would leave the key's history not provably complete (#2723). The text says what to do, and doing it works.
func TestEndpointUnrevokedKeyWithNoRoomInItsRecord(t *testing.T) {
	for _, old := range []bool{true, false} {
		for _, c := range []struct {
			verb, mode string
			staged     bool // the key waits in the .pending file
			named      bool // the directory names the key
		}{
			{"create", "creds", true, true},
			{"create", "join", true, true},
			{"create", "join", true, false},
			{"create", "public-key", false, false},
			{"create", "public-key", false, true},
			{"reissue", "creds", true, true},
			{"reissue", "join", true, true},
			{"reissue", "public-key", false, true},
			{"reissue", "public-key", false, false},
		} {
			name := c.verb + " " + c.mode
			if c.named {
				name += " named"
			}
			if !old {
				name += " raised"
			}
			t.Run(name, func(t *testing.T) {
				h := newFleetEnv(t)
				calls := fakeRevoke(t, nil)
				a, dir := ad("full"), t.TempDir()
				var pub string
				var seed []byte
				if c.named {
					pub = h.seedNoRecord(a)
					seed = credsSeed(t, h.creds(a))
				} else {
					pub, _, seed = epKey(t, t.TempDir(), "k")
					if c.verb == "reissue" { // the endpoint has another key: this one replaces it
						h.seed(a)
					}
				}
				h.noRoomKey(a, pub, old)
				if c.verb == "create" && c.named { // the run was stopped before it wrote the output
					mustMove(t, h.creds(a), filepath.Join(t.TempDir(), "moved.creds"))
				}
				out, args := h.creds(a), []string{"endpoint", c.verb, a.String()}
				if c.mode != "creds" {
					out = filepath.Join(dir, "x.join")
					args = append(args, "--out", out)
				}
				pending := out + ".pending"
				what, hint, more := "the staged key "+pending, "mv -n "+pending+" "+pending+".old", "; move that file aside, then run the same command again for a new key"
				if c.staged {
					mustWrite(t, pending, seed)
				} else {
					args = append(args, "--public-key", pubFile(t, pub))
					what, hint, more = "the public key "+pub[:8]+"...", "mash key create --out NAME.seed", ""
					if c.verb == "create" || c.named { // the marker of a stopped run
						mustWrite(t, pending, epMarker(pub, a, false))
					}
				}
				// a create of an endpoint that has the key already: only a reissue gives it another one
				reissue := "mashctl endpoint reissue " + a.String()
				if c.verb == "create" && c.named {
					if c.staged { // the file is moved aside, and the reissue writes where it was
						if c.mode != "creds" {
							reissue += " --out " + out
						}
						hint, more = "mv -n "+pending+" "+pending+".old && "+reissue, "; move that file aside, then get a new key with "+reissue
					} else {
						hint = reissue
					}
				}
				// the marker is this key's: it is moved aside, by create and by reissue
				if !c.staged && (c.verb == "create" || c.named) {
					hint = "mv -n " + pending + " " + pending + ".old && " + hint
				}
				if old {
					hint, more = setupFix, ""
				}
				want := "error: the issue record of " + what + " has no room for another entry: its bucket has no history marker, so with one more entry mashctl could not show that the history is complete, and endpoint reissue and endpoint delete would then refuse the key; nothing was changed" + more + " hint: " + hint

				rev := h.issueRevision(pub)
				before := epSnapshot(t, h, h.dir, dir)
				runs := [][]string{args, append(slices.Clone(args), "--dry-run")}
				for _, args := range runs {
					so, se, code := h.run(args...)
					squeeze := func(s string) string { return strings.Join(strings.Fields(s), "") }
					// a dry run names the same reissue: one with --dry-run makes no new key
					if code != 1 || so != "" || squeeze(unkept(se)) != squeeze(want) {
						t.Fatalf("%v: %d %q %q", args, code, so, se)
					}
				}
				if got := h.issueRevision(pub); got != rev {
					t.Errorf("an issue record was written: %d, was %d", got, rev)
				}
				if _, found := h.record(a); c.verb == "create" && !c.named && found {
					t.Error("a directory record was written")
				}
				if got := epSnapshot(t, h, h.dir, dir); got != before {
					t.Errorf("state changed:\n%s\nwas:\n%s", got, before)
				}
				if len(*calls) != 0 {
					t.Errorf("a key was revoked: %+v", *calls)
				}

				// what the hint says
				switch {
				case old:
					if err := h.adminOf().Init(context.Background()); err != nil {
						t.Fatal(err)
					}
				case c.verb == "create" && c.named:
					if so, se, code := followHint(t, h, hint); code != 0 || c.staged && !gone(t, pending) {
						t.Fatalf("after the hint: %d %q %q", code, so, se)
					}
					return
				case c.staged:
					mustMove(t, pending, filepath.Join(t.TempDir(), "moved.pending"))
				default:
					dir := t.TempDir()
					t.Chdir(dir)
					if so, se, code := followHint(t, h, hint); code != 0 {
						t.Fatalf("the hint: %d %q %q", code, so, se)
					}
					args[len(args)-1] = filepath.Join(dir, "NAME.seed.pub")
				}
				so, se, code := h.run(args...)
				if code != 0 || !gone(t, pending) || gone(t, out) {
					t.Fatalf("after the hint: %d %q %q", code, so, se)
				}
			})
		}
	}
}

// When create cannot read the endpoint's record for its "no room" refusal, the staged key may be the endpoint's only
// copy of its key: the refusal gives no advice to put the file away (#3158).
func TestEndpointNoRoomWithTheRecordUnread(t *testing.T) {
	h := newFleetEnv(t)
	fakeRevoke(t, nil)
	prev := epNoRoomUserOf
	t.Cleanup(func() { epNoRoomUserOf = prev })
	epNoRoomUserOf = func(*admin.Admin, context.Context, sap.Address) (string, string, error) {
		return "", "", errors.New("mash: directory full: read failed")
	}
	a := ad("full")
	pub, _, seed := epKey(t, t.TempDir(), "k")
	h.noRoomKey(a, pub, false)
	pending := h.creds(a) + ".pending"
	mustWrite(t, pending, seed)
	for _, more := range [][]string{nil, {"--dry-run"}} {
		args := append([]string{"endpoint", "create", a.String()}, more...)
		so, se, code := h.run(args...)
		if code != 1 || so != "" || !strings.Contains(flat(se), "has no room for another entry") ||
			!strings.Contains(flat(se), "could not be read (directory full: read failed), so run the same command again") ||
			!hinted(se, "mashctl "+strings.Join(args, " ")) ||
			strings.Contains(flat(se), "mv ") || strings.Contains(flat(se), "move that file") {
			t.Errorf("%v: %d %q %q", args, code, so, se)
		}
		if gone(t, pending) {
			t.Fatalf("%v: the pending file is gone", args)
		}
	}
}

// Another run takes the last room between this run's look and its own write: the write itself refuses, before the
// directory changes, and the rotation marker of a run that never started goes.
func TestEndpointLastRoomTakenMeanwhile(t *testing.T) {
	h := newFleetEnv(t)
	calls := fakeRevoke(t, nil)
	prevCreate, prevReissue := enrollCreate, enrollReissue
	t.Cleanup(func() { enrollCreate, enrollReissue = prevCreate, prevReissue })
	enrollCreate = func(ctx context.Context, d enroll.Deps, r enroll.Request) (enroll.Result, error) {
		h.recordAt(r.Addr, r.PublicKey, time.Now())
		return prevCreate(ctx, d, r)
	}
	enrollReissue = func(ctx context.Context, d enroll.Deps, a sap.Address, pub string) (enroll.Result, error) {
		h.recordAt(a, pub, time.Now())
		return prevReissue(ctx, d, a, pub)
	}
	h.unmarkIssuedStream()
	for _, verb := range []string{"create", "reissue"} {
		t.Run(verb, func(t *testing.T) {
			a := ad("race-" + verb)
			old := ""
			if verb == "reissue" {
				h.seed(a)
				old = userOf(t, h, a)
			}
			pub, file, _ := epKey(t, t.TempDir(), "k")
			for range store.IssuedMinHistory - 2 {
				h.recordAt(a, pub, time.Now().Add(-time.Hour))
			}
			out := filepath.Join(t.TempDir(), "x.join")
			so, se, code := h.run("endpoint", verb, a.String(), "--out", out, "--public-key", file)
			if code != 1 || so != "" || !strings.Contains(flat(se), "has no room for another entry") || !hinted(se, "mash key create --out NAME.seed") {
				t.Fatalf("%d %q %q", code, so, se)
			}
			if n := h.issuedHistory0(pub); n != store.IssuedMinHistory-1 {
				t.Errorf("%d issue records", n)
			}
			if !gone(t, out) || !gone(t, out+".pending") {
				t.Error("a file was left")
			}
			if _, found := h.record(a); verb == "create" && found {
				t.Error("a directory record was written")
			}
			if verb == "reissue" && userOf(t, h, a) != old || len(*calls) != 0 {
				t.Errorf("the endpoint's key changed: %+v", *calls)
			}
		})
	}
}

// A key with no room in its record is still replaced and cancelled: that write is never refused.
func TestEndpointReissueReplacesAKeyWithNoRoom(t *testing.T) {
	h := newFleetEnv(t)
	calls := fakeRevoke(t, nil)
	a := ad("full")
	pub := h.seedNoRecord(a)
	h.noRoomKey(a, pub, false)
	if so, se, code := h.run("endpoint", "reissue", a.String()); code != 0 || strings.Contains(se, "warning") {
		t.Fatalf("%d %q %q", code, so, se)
	}
	if len(*calls) != 1 || !slices.Equal((*calls)[0].users, []string{pub}) || h.issued()[pub].RevokedAt == "" {
		t.Errorf("calls %+v, record %+v", *calls, h.issued()[pub])
	}
}

// A run that has only its .pending file left to remove signs nothing, so it writes no issue record, and a history with
// no room does not stop it.
func TestEndpointFinishedRerunWritesNoIssueRecord(t *testing.T) {
	for _, c := range []struct{ verb, mode string }{
		{"create", "creds"}, {"create", "join"}, {"reissue", "join"}, {"reissue", "public-key"},
	} {
		t.Run(c.verb+" "+c.mode, func(t *testing.T) {
			h := newFleetEnv(t)
			fakeRevoke(t, nil)
			a := ad("done")
			var args []string
			var out string
			if c.mode == "public-key" {
				args, out, _ = stoppedPublicKeyReissue(t, h, a)
			} else {
				args, out = stoppedRun(t, h, c.verb, a, c.mode == "join")
			}
			pub := userOf(t, h, a)
			for h.issuedHistory0(pub) < store.IssuedMinHistory-1 {
				h.recordAt(a, pub, time.Now().Add(-time.Hour))
			}
			h.unmarkIssuedStream()
			was, err := os.ReadFile(out)
			if err != nil {
				t.Fatal(err)
			}
			if so, se, code := h.run(args...); code != 0 || !gone(t, out+".pending") {
				t.Fatalf("%d %q %q", code, so, se)
			}
			if n := h.issuedHistory0(pub); n != store.IssuedMinHistory-1 {
				t.Errorf("%d issue records", n)
			}
			if got, err := os.ReadFile(out); err != nil || !bytes.Equal(got, was) {
				t.Errorf("the output changed (%v)", err)
			}
		})
	}
}

// stoppedPublicKeyReissue leaves what a reissue --public-key that was stopped after it wrote the join file leaves: the
// join file and the marker.
func stoppedPublicKeyReissue(t *testing.T, h *fleetEnv, a sap.Address) (args []string, out, pub string) {
	t.Helper()
	h.seed(a)
	pub, file, _ := epKey(t, t.TempDir(), "k")
	out = filepath.Join(t.TempDir(), "x.join")
	args = []string{"endpoint", "reissue", a.String(), "--out", out, "--public-key", file}
	if so, se, code := h.run(args...); code != 0 {
		t.Fatalf("reissue: %d %q %q", code, so, se)
	}
	mustWrite(t, out+".pending", epMarker(pub, a, false))
	return args, out, pub
}

// userJWTOf is the claims of the user JWT in the join file at path.
func userJWTOf(t *testing.T, path string) *jwt.UserClaims {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	j, err := joinfile.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	uc, err := jwt.DecodeUserClaims(j.UserJWT)
	if err != nil {
		t.Fatal(err)
	}
	return uc
}

// A reissue --public-key that was stopped after it wrote its join file is finished by the same command (#2738). The
// join file stays as it is when its credential is good, and is replaced when a renewal has cancelled it since.
func TestEndpointReissuePublicKeyStoppedAfterTheJoinFile(t *testing.T) {
	h := newFleetEnv(t)
	var on sap.Address
	f := renewedFake(t, h, &on)
	for _, renews := range []bool{false, true} {
		name := "kept"
		if renews {
			name = "replaced"
		}
		t.Run(name, func(t *testing.T) {
			a := ad("pk-" + name)
			on = a
			args, out, pub := stoppedPublicKeyReissue(t, h, a)
			was, err := os.ReadFile(out)
			if err != nil {
				t.Fatal(err)
			}
			var cutoff time.Time
			if renews {
				if so, se, code := h.run("endpoint", "renew", a.String(), "--wait", "5s"); code != 0 {
					t.Fatalf("renew: %d %q %q", code, so, se)
				}
				f.mu.Lock()
				cutoff = f.revoked[pub]
				f.mu.Unlock()
				if cutoff.IsZero() || cutoff.Unix() < userJWTOf(t, out).IssuedAt {
					t.Fatalf("the renewal did not cancel the join file: %v", cutoff)
				}
			}
			before := epSnapshot(t, h, h.dir, filepath.Dir(out))
			rev := h.issueRevision(pub)
			if so, se, code := h.run(append(slices.Clone(args), "--dry-run")...); code != 0 {
				t.Fatalf("dry run: %d %q %q", code, so, se)
			}
			if got := epSnapshot(t, h, h.dir, filepath.Dir(out)); got != before {
				t.Errorf("the dry run changed state:\n%s\nwas:\n%s", got, before)
			}
			so, se, code := h.run(args...)
			if code != 0 || !strings.HasPrefix(so, "Reissued credentials for "+a.String()+"\n") || !gone(t, out+".pending") {
				t.Fatalf("%d %q %q", code, so, se)
			}
			got, err := os.ReadFile(out)
			if err != nil {
				t.Fatal(err)
			}
			// a new signature in the same second has the same bytes: the issue record tells that nothing was signed
			if signed := h.issueRevision(pub) != rev; bytes.Equal(got, was) == renews || signed != renews {
				t.Errorf("replaced: %v, signed: %v, want %v", !bytes.Equal(got, was), signed, renews)
			}
			uc := userJWTOf(t, out)
			if uc.Subject != pub || uc.Name != a.String() || (renews && uc.IssuedAt <= cutoff.Unix()) {
				t.Errorf("the credential is for %s, %s, issued at %d; the revocation is at %d", uc.Subject, uc.Name, uc.IssuedAt, cutoff.Unix())
			}
			if fileMode(t, out) != 0o600 {
				t.Error("mode")
			}
		})
	}
}

// A join file that is to be replaced is not written over when another file is there by the time of the write.
func TestEndpointReissuePublicKeyReplacesOnlyTheFileItSaw(t *testing.T) {
	h := newFleetEnv(t)
	var on sap.Address
	renewedFake(t, h, &on)
	a := ad("pk-changed")
	on = a
	args, out, _ := stoppedPublicKeyReissue(t, h, a)
	if so, se, code := h.run("endpoint", "renew", a.String(), "--wait", "5s"); code != 0 {
		t.Fatalf("renew: %d %q %q", code, so, se)
	}
	const other = "somebody's notes\n"
	epAfterEnroll = func() { mustWrite(t, out, []byte(other)) }
	t.Cleanup(func() { epAfterEnroll = nil })
	so, se, code := h.run(args...)
	if code != 1 || so != "" || !strings.Contains(flat(se), "appeared while the command ran") {
		t.Errorf("%d %q %q", code, so, se)
	}
	if got := string(mustRead(t, out)); got != other {
		t.Errorf("the other file was written over: %q", got)
	}
}

// Beside the marker, a file at --out is only ever replaced when the marker names the key and the address, the file holds
// a credential of both, and the key is still the endpoint's. Any other file is refused, and nothing changes. With no
// .pending file the file there is not refused: it is backed up and replaced (ADR 0296).
func TestEndpointReissuePublicKeyNeverOverwritesAnotherFile(t *testing.T) {
	h := newFleetEnv(t)
	fakeRevoke(t, nil)
	base := joinBase{servers: []string{"nats://127.0.0.1:1"}}
	encode := func(j joinFile) []byte {
		b, err := j.Encode()
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	sign := func(a sap.Address, pub string) string {
		tok, _, err := mint.SignUser(h.keys(), a, pub)
		if err != nil {
			t.Fatal(err)
		}
		return tok
	}
	other, _, _ := epKey(t, t.TempDir(), "other")
	for _, c := range []struct {
		name   string
		change func(t *testing.T, a sap.Address, out, pub string)
	}{
		{"not-a-join-file", func(t *testing.T, a sap.Address, out, pub string) { mustWrite(t, out, []byte("a note\n")) }},
		{"another-key", func(t *testing.T, a sap.Address, out, pub string) {
			mustWrite(t, out, encode(base.withJWT(a.String(), sign(a, other))))
		}},
		{"another-address", func(t *testing.T, a sap.Address, out, pub string) {
			mustWrite(t, out, encode(base.withJWT(a.String(), sign(ad("elsewhere"), pub))))
		}},
		{"another-outer-address", func(t *testing.T, a sap.Address, out, pub string) {
			raw, err := os.ReadFile(out)
			if err != nil {
				t.Fatal(err)
			}
			j, err := joinfile.Parse(raw)
			if err != nil {
				t.Fatal(err)
			}
			j.Address = ad("elsewhere").String()
			mustWrite(t, out, encode(j))
		}},
		{"with-a-seed", func(t *testing.T, a sap.Address, out, pub string) {
			mustWrite(t, out, encode(base.withCreds(a.String(), []byte("creds"))))
		}},
		{"no-marker", func(t *testing.T, a sap.Address, out, pub string) {
			mustMove(t, out+".pending", filepath.Join(t.TempDir(), "moved"))
		}},
		{"marker-of-another-key", func(t *testing.T, a sap.Address, out, pub string) {
			mustWrite(t, out+".pending", epMarker(other, a, false))
		}},
		{"marker-of-another-address", func(t *testing.T, a sap.Address, out, pub string) {
			mustWrite(t, out+".pending", epMarker(pub, ad("elsewhere"), false))
		}},
		{"key-replaced-since", func(t *testing.T, a sap.Address, out, pub string) {
			mustMove(t, h.creds(a), filepath.Join(t.TempDir(), "moved")) // the creds file of the first key
			if so, se, code := h.run("endpoint", "reissue", a.String()); code != 0 {
				t.Fatalf("%d %q %q", code, so, se)
			}
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			a := ad("no-" + c.name)
			args, out, pub := stoppedPublicKeyReissue(t, h, a)
			c.change(t, a, out, pub)
			want := existsErr(out)
			if c.name == "no-marker" {
				// With no .pending file the file there is not refused; the run stops because the key is the endpoint's.
				want = "error: the public key is already this endpoint's key, so nothing would be rotated\nhint: mash key create --out NAME.seed\n"
			}
			before := epSnapshot(t, h, h.dir, filepath.Dir(out))
			for _, extra := range [][]string{nil, {"--dry-run"}} {
				so, se, code := h.run(append(slices.Clone(args), extra...)...)
				if code != 1 || so != "" || unhinted(se) != want {
					t.Fatalf("%v: %d %q %q", extra, code, so, se)
				}
			}
			if got := epSnapshot(t, h, h.dir, filepath.Dir(out)); got != before {
				t.Errorf("state changed:\n%s\nwas:\n%s", got, before)
			}
		})
	}
}

// A run that has only its .pending file left to remove still cancels an earlier key that is accepted again.
func TestEndpointFinishedRerunCancelsALostKey(t *testing.T) {
	for _, ownKey := range []bool{true, false} {
		t.Run(map[bool]string{true: "own key", false: "public key"}[ownKey], func(t *testing.T) {
			w := newAgainWorld(t)
			var args []string
			var out, old, creds string
			if ownKey {
				w.do("endpoint", "create", againAlice)
				old, creds = w.key(againAlice), w.keepCreds(againAlice)
				out = filepath.Join(t.TempDir(), "alice.join")
				args = []string{"endpoint", "reissue", againAlice, "--out", out}
				w.do(args...)
				raw, err := readJoinCreds(out)
				if err != nil {
					t.Fatal(err)
				}
				plain := filepath.Join(t.TempDir(), "alice.creds")
				mustWrite(t, plain, raw)
				mustWrite(t, out+".pending", credsSeed(t, plain))
			} else {
				args, out, old, creds = stoppedReissue(t, w, false)
				mustMove(t, out+".done", out) // stopped later: the join file is there
			}
			was, err := os.ReadFile(out)
			if err != nil {
				t.Fatal(err)
			}
			cur := w.key(againAlice)
			w.setRevocation(old, 0)
			if !w.accepts(creds) {
				t.Fatal("the lost revocation did not bring the credential back")
			}
			kv, err := w.signed(store.IssuedBucket)
			if err != nil {
				t.Fatal(err)
			}
			revision := func() uint64 {
				e, err := kv.Get(w.ctx, cur)
				if err != nil {
					t.Fatal(err)
				}
				return e.Revision()
			}
			rev := revision()
			if r := w.run(args...); r.code != 0 || !strings.Contains(r.out, reissueAgainLine) {
				t.Errorf("%d %q %q", r.code, r.out, r.errs)
			}
			if got := revision(); got != rev {
				t.Errorf("the key was signed again: revision %d, was %d", got, rev)
			}
			got, err := os.ReadFile(out)
			if err != nil || !bytes.Equal(got, was) || w.accepts(creds) || w.key(againAlice) != cur || !gone(t, out+".pending") {
				t.Errorf("%v; the earlier key must be cancelled, the join file and the key stay, the pending file go", err)
			}
		})
	}
}

// The refusal for want of room says that nothing was changed, so it comes before an earlier key is cancelled.
func TestEndpointReissueNoRoomCancelsNoEarlierKey(t *testing.T) {
	w := newAgainWorld(t)
	args, _, old, creds := stoppedReissue(t, w, true)
	cur := w.key(againAlice)
	for range store.IssuedMinHistory - 2 { // the reissue wrote the first
		if err := w.adm.RecordIssued(w.ctx, store.Issued{PublicKey: cur, Address: againAddr(t, againAlice).Flat(), Owner: "acme", Kind: store.IssuedEndpoint,
			Tags: []string{}, Purpose: store.PurposeRotation, IssuedAt: time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)}); err != nil {
			t.Fatal(err)
		}
	}
	unmarkIssued(t, w.js)
	w.setRevocation(old, 0)
	r := w.run(args...)
	if r.code != 1 || !strings.Contains(flat(r.errs), "has no room for another entry") || !strings.Contains(flat(r.errs), "nothing was changed") {
		t.Fatalf("%d %q %q", r.code, r.out, r.errs)
	}
	if !w.accepts(creds) || w.key(againAlice) != cur {
		t.Error("something was changed")
	}
}

// keptRun is a stopped reissue that left its join file, with a supplied key or a staged one.
func keptRun(t *testing.T, h *fleetEnv, a sap.Address, staged bool) (args []string, out, pub string) {
	t.Helper()
	if !staged {
		return stoppedPublicKeyReissue(t, h, a)
	}
	args, out = stoppedRun(t, h, "reissue", a, true)
	return args, out, userOf(t, h, a)
}

// freeLockWait is the wait of nameLockTaken for a lock that is expected to be free.
const freeLockWait = 10 * time.Second

// nameLockFree reports whether the name's lock of a can be taken now. It is for a caller that expects the lock to be
// held: a free lock that is slower than the wait counts as held too.
func nameLockFree(h *fleetEnv, a sap.Address) bool { return nameLockTaken(h, a, 300*time.Millisecond) }

// nameLockTaken takes the name's lock of a, waiting up to wait for it, releases it and reports whether it got it. A
// caller that expects the lock to be free gives a wait that a busy machine does not use up (a take is several round
// trips), and one that is below the lock's own time: a lock that the command holds is not then taken over as expired.
func nameLockTaken(h *fleetEnv, a sap.Address, wait time.Duration) bool {
	adm := h.adminOf() // connected first: the time is for the lock alone
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	return adm.WithNameLock(ctx, a, func(context.Context, admin.NameLock) error { return nil }) == nil
}

// A renewal that ends after the rerun first read the revocations, and before it decides to keep the join file, has
// cancelled that file: it is written again. The renewal takes the lock of the output, which the rerun holds here, so
// its record and its revocation are made directly.
func TestEndpointReissueCancelledBeforeTheJoinFileIsKept(t *testing.T) {
	for _, staged := range []bool{false, true} {
		t.Run(map[bool]string{false: "public-key", true: "staged"}[staged], func(t *testing.T) {
			h := newFleetEnv(t)
			fakeRevoke(t, nil)
			a := ad("kept")
			args, out, pub := keptRun(t, h, a, staged)
			iatOf := func() int64 {
				if staged {
					return outIat(t, out, a, true)
				}
				return userJWTOf(t, out).IssuedAt
			}
			iat := iatOf()
			prevWait := epLockWait
			epLockWait = 100 * time.Millisecond
			t.Cleanup(func() { epLockWait = prevWait })
			ran := 0
			epBeforeKeepCheck = func() {
				ran++
				if _, err := epLock(h.creds(a) + ".lock"); !errors.Is(err, errEpBusy) {
					t.Errorf("the output lock is not held: %v", err)
				}
				if !nameLockTaken(h, a, freeLockWait) {
					t.Error("the name lock is held already")
				}
				h.recordTaggedAt(a, pub, renewTag, time.Unix(iat+1, 0))
				fakeKeyRevokedAt(t, pub, time.Unix(iat, 0))
				read, first := keyRevokedAt, true
				keyRevokedAt = func(ctx context.Context, cfg config.Config, env func(string) string, servers int, p string, rr revRead) (apply.KeyRevocationTimes, error) {
					if first && nameLockFree(h, a) {
						t.Error("the revocation was read without the name lock")
					}
					first = false
					return read(ctx, cfg, env, servers, p, rr)
				}
				passSecond(iat)
			}
			t.Cleanup(func() { epBeforeKeepCheck = nil })
			so, se, code := h.run(args...)
			if code != 0 || ran != 1 || !gone(t, out+".pending") {
				t.Fatalf("%d (seam ran %d times) %q %q", code, ran, so, se)
			}
			if now := iatOf(); now <= iat {
				t.Errorf("iat %d is not later than the revocation %d", now, iat)
			}
			if fileMode(t, out) != 0o600 {
				t.Error("mode")
			}
		})
	}
}

// When the read under the name lock fails, the rerun refuses: the join file and the .pending file stay.
func TestEndpointReissueKeptJoinFileUnknown(t *testing.T) {
	for _, staged := range []bool{false, true} {
		t.Run(map[bool]string{false: "public-key", true: "staged"}[staged], func(t *testing.T) {
			h := newFleetEnv(t)
			fakeRevoke(t, nil)
			a := ad("unread")
			args, out, _ := keptRun(t, h, a, staged)
			epBeforeKeepCheck = func() {
				fakeKeyRevoked(t, func(string) (bool, error) { return false, errors.New("no answer") })
			}
			t.Cleanup(func() { epBeforeKeepCheck = nil })
			before := epSnapshot(t, h, h.dir, filepath.Dir(out))
			so, se, code := h.run(args...)
			want := "cannot tell whether the public key"
			if staged {
				want = "cannot tell whether the staged key"
			}
			if code != 1 || so != "" || !strings.Contains(flat(se), want) || !strings.Contains(flat(se), "nothing was changed") {
				t.Fatalf("%d %q %q", code, so, se)
			}
			if got := epSnapshot(t, h, h.dir, filepath.Dir(out)); got != before {
				t.Errorf("state changed:\n%s\nwas:\n%s", got, before)
			}
			if gone(t, out) || gone(t, out+".pending") {
				t.Error("a file is gone")
			}
		})
	}
}

// A name lock that another admin takes while the revocations are read under it: the answer does not count, and the
// rerun refuses. The join file and the .pending file stay.
func TestEndpointReissueKeptJoinFileLockLost(t *testing.T) {
	// revoked: the judgment made under the lost lock is a refusal, and does not count either.
	for _, c := range []struct {
		mode    string
		revoked bool
	}{{"public-key", false}, {"public-key", true}, {"staged", false}, {"staged", true}, {"create", false}, {"create", true}} {
		t.Run(fmt.Sprintf("%s revoked-%v", c.mode, c.revoked), func(t *testing.T) {
			h := newFleetEnv(t)
			fakeRevoke(t, nil)
			a := ad("lost")
			var args []string
			var out string
			if c.mode == "create" {
				args, out = stoppedRun(t, h, "create", a, true)
			} else {
				args, out, _ = keptRun(t, h, a, c.mode == "staged")
			}
			epBeforeKeepCheck = func() {
				fakeKeyRevoked(t, func(string) (bool, error) {
					h.holdNameLock(a)
					return c.revoked, nil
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

// The second look of a create has a time limit of its own: the time the run used before it does not count.
func TestEndpointCreateSecondLookHasItsOwnTime(t *testing.T) {
	h := newFleetEnv(t)
	fakeRevoke(t, nil)
	a := ad("slow")
	args, out := stoppedRun(t, h, "create", a, true)
	h.env["MASH_ADMIN_TIMEOUT"] = "3s"
	epBeforeKeepCheck = func() { time.Sleep(3500 * time.Millisecond) }
	t.Cleanup(func() { epBeforeKeepCheck = nil })
	if so, se, code := h.run(args...); code != 0 || !gone(t, out+".pending") {
		t.Fatalf("%d %q %q", code, so, se)
	}
}

// The second look of a create refuses a revoked key with a hint that moves the .pending file aside. With another file
// there by then, that hint would be for a file the run did not read: the same command reads it.
func TestEndpointCreateSecondLookAtAChangedPendingFile(t *testing.T) {
	h := newFleetEnv(t)
	fakeRevoke(t, nil)
	a := ad("changed")
	args, out := stoppedRun(t, h, "create", a, true)
	other := []byte(seedOf(nkeys.CreateUser))
	epBeforeKeepCheck = func() {
		mustWrite(t, out+".pending", other)
		fakeKeyRevoked(t, func(string) (bool, error) { return true, nil })
	}
	t.Cleanup(func() { epBeforeKeepCheck = nil })
	so, se, code := h.run(args...)
	if code != 1 || so != "" || !strings.Contains(flat(se), "another run changed") || strings.Contains(se, "mv ") ||
		!hinted(se, "mashctl "+strings.Join(args, " ")) {
		t.Fatalf("%d %q %q", code, so, se)
	}
	if !bytes.Equal(mustRead(t, out+".pending"), other) {
		t.Error("the other file was changed")
	}
}

// The marker of a --public-key run goes only once the directory record is confirmed: a run stopped before that, or one
// that could not confirm, is finished by the same command, which leaves the join file as it is.
func TestEndpointReissuePublicKeyKeepsTheMarkerUntilConfirmed(t *testing.T) {
	for _, rerun := range []bool{false, true} {
		for _, stop := range []string{"killed", "unconfirmed"} {
			t.Run(map[bool]string{false: "first run ", true: "rerun "}[rerun]+stop, func(t *testing.T) {
				h := newFleetEnv(t)
				fakeRevoke(t, nil)
				a := ad("marker")
				var args []string
				var out string
				if rerun {
					args, out, _ = stoppedPublicKeyReissue(t, h, a)
				} else {
					h.seed(a)
					_, file, _ := epKey(t, t.TempDir(), "k")
					out = filepath.Join(t.TempDir(), "x.join")
					args = []string{"endpoint", "reissue", a.String(), "--out", out, "--public-key", file}
				}
				if stop == "killed" {
					if code := killAt(h, &epBeforeVerify, args...); code != -1 {
						t.Fatalf("not stopped: %d", code)
					}
				} else {
					epVerifyFail = func() error { epVerifyFail = nil; return errors.New("timeout") }
					t.Cleanup(func() { epVerifyFail = nil })
					if so, se, code := h.run(args...); code != 1 || !strings.Contains(flat(se), "could not be confirmed") {
						t.Fatalf("%d %q %q", code, so, se)
					}
				}
				if gone(t, out+".pending") {
					t.Fatal("the marker is gone")
				}
				was, err := os.ReadFile(out)
				if err != nil {
					t.Fatal(err)
				}
				pub := userJWTOf(t, out).Subject
				rev := h.issueRevision(pub)
				if so, se, code := h.run(args...); code != 0 || !gone(t, out+".pending") {
					t.Fatalf("%d %q %q", code, so, se)
				}
				if got := h.issueRevision(pub); got != rev {
					t.Errorf("the key was signed again: revision %d, was %d", got, rev)
				}
				if got, err := os.ReadFile(out); err != nil || !bytes.Equal(got, was) {
					t.Errorf("the join file changed (%v)", err)
				}
			})
		}
	}
}

// otherKeyNow gives a another key in the directory, as a reissue on another host would.
func otherKeyNow(h *fleetEnv, a sap.Address) {
	rec, _ := h.record(a)
	_, other := h.e.Mint(h.t, ad("other"))
	if _, err := h.adminOf().SetUser(context.Background(), a, h.e.Account, rec.User, other); err != nil {
		h.t.Error(err)
	}
}

// A --public-key run that finishes a stopped one and is then overtaken removes its own join file and marker.
func TestEndpointSupersededPublicKeyRerunRemovesItsFiles(t *testing.T) {
	h := newFleetEnv(t)
	fakeRevoke(t, nil)
	a := ad("overtaken-public")
	args, out, _ := stoppedPublicKeyReissue(t, h, a)
	epBeforeVerify = func() { otherKeyNow(h, a) }
	t.Cleanup(func() { epBeforeVerify = nil })
	so, se, code := h.run(append(args, "--json")...)
	if code != 1 || se != "" || !strings.Contains(so, "another reissue changed") || !strings.Contains(so, "they were removed") {
		t.Fatalf("%d %q %q", code, so, se)
	}
	if !gone(t, out) {
		t.Error("the join file stayed")
	}
	if !gone(t, out+".pending") {
		t.Error("the marker stayed")
	}
}

// Once the key is confirmed, a --public-key run removes its own marker only: another file there by then stays.
func TestEndpointPublicKeyConfirmedLeavesAnotherPendingFile(t *testing.T) {
	for name, held := range map[string]func(t *testing.T) []byte{
		"marker of another address": func(t *testing.T) []byte {
			pub, _, _ := epKey(t, t.TempDir(), "theirs")
			return epMarker(pub, ad("elsewhere"), false)
		},
		"staged seed": func(*testing.T) []byte { return []byte(seedOf(nkeys.CreateUser)) },
	} {
		t.Run(name, func(t *testing.T) {
			h := newFleetEnv(t)
			fakeRevoke(t, nil)
			a := ad("late-file")
			h.seed(a)
			_, file, _ := epKey(t, t.TempDir(), "k")
			out := filepath.Join(t.TempDir(), "x.join")
			theirs := held(t)
			epBeforeVerify = func() { mustWrite(t, out+".pending", theirs) }
			t.Cleanup(func() { epBeforeVerify = nil })
			if so, se, code := h.run("endpoint", "reissue", a.String(), "--out", out, "--public-key", file); code != 0 {
				t.Fatalf("%d %q %q", code, so, se)
			}
			if got, err := os.ReadFile(out + ".pending"); err != nil || !bytes.Equal(got, theirs) {
				t.Errorf("the file was removed or changed: %v", err)
			}
		})
	}
}

// A --public-key run over an old join file, stopped before the key is confirmed, has backed the file up. The same
// command finishes it: the new join file stays as it is and no second backup is made.
func TestEndpointReissuePublicKeyStoppedOverAnOldJoinFile(t *testing.T) {
	h := newFleetEnv(t)
	fakeRevoke(t, nil)
	a := ad("over-old")
	h.seed(a)
	out := filepath.Join(t.TempDir(), "x.join")
	reissue := func() []string {
		_, file, _ := epKey(t, t.TempDir(), "k")
		return []string{"endpoint", "reissue", a.String(), "--out", out, "--public-key", file}
	}
	if so, se, code := h.run(reissue()...); code != 0 {
		t.Fatalf("first: %d %q %q", code, so, se)
	}
	old := mustRead(t, out)
	args := reissue()
	if code := killAt(h, &epBeforeVerify, args...); code != -1 {
		t.Fatalf("not stopped: %d", code)
	}
	baks := bakFiles(t, out)
	if len(baks) != 1 || !bytes.Equal(mustRead(t, baks[0]), old) {
		t.Fatalf("backups: %v", baks)
	}
	if gone(t, out+".pending") {
		t.Fatal("the marker is gone")
	}
	was := mustRead(t, out)
	pub := userJWTOf(t, out).Subject
	rev := h.issueRevision(pub)
	if so, se, code := h.run(args...); code != 0 || !gone(t, out+".pending") {
		t.Fatalf("%d %q %q", code, so, se)
	}
	if !bytes.Equal(mustRead(t, out), was) || h.issueRevision(pub) != rev {
		t.Error("the join file changed, or the key was signed again")
	}
	if got := bakFiles(t, out); len(got) != 1 {
		t.Errorf("backups: %v", got)
	}
}

// A rerun of a stopped restore tells its own join file from the one that was there before (#3158): the older one is
// backed up and a new one is signed, the stopped run's own is kept and nothing more is recorded.
func TestEndpointReissueStoppedRestoreRecordsTheKey(t *testing.T) {
	const (
		beforeRecord = iota // nothing is written yet
		afterRecord         // the issue record is written, the file is the older one
		afterFile           // the run got as far as the file
	)
	for _, c := range []struct {
		name                  string
		stopped               int
		damaged, noFile, bare bool // the old record is malformed; no file at --out; the marker is as 0.6.6 wrote it
	}{
		{name: "no record", stopped: beforeRecord},
		{name: "malformed", stopped: beforeRecord, damaged: true},
		{name: "after the record", stopped: afterRecord},
		{name: "after the file", stopped: afterFile},
		{name: "malformed, after the file", stopped: afterFile, damaged: true},
		{name: "no file before, after the file", stopped: afterFile, noFile: true},
		{name: "bare marker, after the record", stopped: afterRecord, bare: true},
		{name: "bare marker, after the file", stopped: afterFile, bare: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newFleetEnv(t)
			calls := fakeRevoke(t, nil)
			a, out := ad("sr"), filepath.Join(t.TempDir(), "x.join")
			pub, file, _ := epKey(t, t.TempDir(), "k")
			if so, se, code := h.run("endpoint", "create", a.String(), "--out", out, "--public-key", file); code != 0 {
				t.Fatalf("create: %d %q %q", code, so, se)
			}
			if c.damaged {
				h.putIssued(pub, damagedEntry(a, pub))
			} else {
				h.deleteIssued(pub)
			}
			old := userJWTOf(t, out).IssuedAt
			if c.noFile {
				mustMove(t, out, filepath.Join(t.TempDir(), "moved.join"))
			}
			time.Sleep(1100 * time.Millisecond) // a credential signed now has a later issue time
			args := []string{"endpoint", "reissue", a.String(), "--out", out, "--public-key", file}
			var stop func()
			hook := &epBeforeVerify
			if c.stopped != afterFile {
				prev := enrollReissue
				t.Cleanup(func() { enrollReissue = prev })
				enrollReissue = func(ctx context.Context, d enroll.Deps, a sap.Address, pub string) (enroll.Result, error) {
					if stop != nil && c.stopped == beforeRecord {
						stop()
					}
					res, err := prev(ctx, d, a, pub)
					if stop != nil {
						stop()
					}
					return res, err
				}
				hook = &stop
			}
			if code := killAt(h, hook, args...); code != -1 {
				t.Fatalf("not stopped: %d", code)
			}
			if _, restore := epMarkerMatches(out, pub, a); !restore {
				t.Fatal("no restore marker")
			}
			if c.bare {
				mustWrite(t, out+".pending", epMarker(pub, a, true))
			}
			if c.noFile && !strings.HasSuffix(string(mustRead(t, out+".pending")), "\nrestore none\n") {
				t.Errorf("marker %q", mustRead(t, out+".pending"))
			}
			was := mustRead(t, out)
			var rev uint64
			if c.stopped != beforeRecord {
				rev = h.issueRevision(pub)
			}
			baks := bakFiles(t, out)
			before := epSnapshot(t, h, h.dir, filepath.Dir(out))
			if so, se, code := h.run(append(slices.Clone(args), "--dry-run")...); code != 0 {
				t.Fatalf("dry run: %d %q %q", code, so, se)
			}
			if got := epSnapshot(t, h, h.dir, filepath.Dir(out)); got != before {
				t.Errorf("the dry run changed:\n%s\nwas:\n%s", got, before)
			}
			so, se, code := h.run(args...)
			if code != 0 || strings.Contains(so, "no longer work") || !gone(t, out+".pending") {
				t.Fatalf("rerun: %d %q %q", code, so, se)
			}
			got := mustRead(t, out)
			if c.stopped == afterFile && !c.bare { // the file is the stopped run's own
				if r := h.issueRevision(pub); r != rev || !bytes.Equal(got, was) {
					t.Errorf("signed again: record %d, was %d", r, rev)
				}
				if got := bakFiles(t, out); !slices.Equal(got, baks) || strings.Contains(se, "backed up") {
					t.Errorf("the rerun made a backup: %v, was %v, %q", got, baks, se)
				}
				return
			}
			// The file from before is kept beside the new one, and said (ADR 0304, ADR 0307). A run stopped after it wrote the
			// file had made a backup of its own.
			want := 0
			if c.stopped == afterFile {
				want = 1
			}
			made := slices.DeleteFunc(bakFiles(t, out), func(p string) bool { return slices.Contains(baks, p) })
			if len(baks) != want || len(made) != 1 || !bytes.Equal(mustRead(t, made[0]), was) {
				t.Errorf("new backups: %v, before the rerun %v", made, baks)
			} else if !strings.Contains(flat(se), flat("backed up "+out+" to "+made[0])) {
				t.Errorf("the backup is not said: %q", se)
			}
			if c.stopped != beforeRecord && h.issueRevision(pub) <= rev {
				t.Error("nothing more was recorded")
			}
			uc := userJWTOf(t, out)
			rec, ok := h.issued()[pub]
			if at, err := time.Parse(time.RFC3339, rec.IssuedAt); !ok || err != nil || at.Unix() < uc.IssuedAt {
				t.Errorf("the issue record is not there: %v %+v", ok, rec)
			}
			if uc.Subject != pub || uc.IssuedAt <= old {
				t.Errorf("the file holds the credential from before: issued at %d, was %d", uc.IssuedAt, old)
			}
			if len(*calls) != 0 {
				t.Errorf("revoked %+v", *calls)
			}
		})
	}
}

// A restore that cannot read the file at --out to name it in its marker changes nothing.
func TestEndpointReissueRestoreUnreadableFile(t *testing.T) {
	h := newFleetEnv(t)
	fakeRevoke(t, nil)
	a, out := ad("sr-unread"), filepath.Join(t.TempDir(), "x.join")
	pub, file, _ := epKey(t, t.TempDir(), "k")
	if so, se, code := h.run("endpoint", "create", a.String(), "--out", out, "--public-key", file); code != 0 {
		t.Fatalf("create: %d %q %q", code, so, se)
	}
	h.deleteIssued(pub)
	epBeforeMarkerWrite = func() { // a directory cannot be read as a file, also not by root
		mustMove(t, out, out+".moved")
		if err := os.Mkdir(out, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { epBeforeMarkerWrite = nil })
	so, se, code := h.run("endpoint", "reissue", a.String(), "--out", out, "--public-key", file)
	said := flat(se)
	if code != 1 || so != "" || !strings.Contains(said, "cannot record the rotation in") ||
		!strings.Contains(said, "nothing was changed") {
		t.Fatalf("%d %q %q", code, so, se)
	}
	if _, found := h.issued()[pub]; found || !gone(t, out+".pending") {
		t.Error("something was written")
	}
}

// What is a rotation marker, and which of them marks a restore.
func TestEndpointMarkerForms(t *testing.T) {
	a := ad("marker")
	pub, _, _ := epKey(t, t.TempDir(), "k")
	out := filepath.Join(t.TempDir(), "x.join")
	base, sum := string(epMarker(pub, a, false)), strings.Repeat("0a", 32)
	for _, c := range []struct {
		third       string
		ok, restore bool
		saw         string
	}{
		{third: "", ok: true},
		{third: "restore\n", ok: true, restore: true},
		{third: "restore none\n", ok: true, restore: true, saw: "none"},
		{third: "restore " + sum + "\n", ok: true, restore: true, saw: sum},
		{third: "restore"},
		{third: "restore \n"},
		{third: "restore none"},
		{third: "restore  none\n"},
		{third: "restore " + sum[1:] + "\n"},
		{third: "restore " + sum + "0\n"},
		{third: "restore " + strings.ToUpper(sum) + "\n"},
		{third: "restore none\nrestore\n"},
		{third: "restored\n"},
		{third: "\n"},
	} {
		mustWrite(t, out+".pending", []byte(base+c.third))
		ok, restore, saw := epMarkerFor(out, pub, a)
		if ok != c.ok || restore != c.restore || saw != c.saw {
			t.Errorf("%q: ok %v, restore %v, saw %q", c.third, ok, restore, saw)
		}
		// Who reads the key and the address from it takes the same files for markers.
		if p, at, is := epReadMarker(out + ".pending"); is != c.ok || is && (p != pub || at != a) {
			t.Errorf("%q: read as %q %v %v", c.third, p, at, is)
		}
	}
}

// Another run takes the last room after this run has cancelled an earlier key: the refusal says what was cancelled,
// not that nothing was changed (#3158).
func TestEndpointReissueNoRoomAfterACancelledKey(t *testing.T) {
	w := newAgainWorld(t)
	args, _, old, creds := stoppedReissue(t, w, true)
	cur, a := w.key(againAlice), againAddr(t, againAlice)
	record := func() {
		t.Helper()
		hourAgo := time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)
		if err := w.adm.RecordIssued(w.ctx, store.Issued{PublicKey: cur, Address: a.Flat(), Owner: "acme",
			Kind: store.IssuedEndpoint, Tags: []string{}, Purpose: store.PurposeRotation, IssuedAt: hourAgo}); err != nil {
			t.Fatal(err)
		}
	}
	for range store.IssuedMinHistory - 3 { // the reissue wrote the first; room for one more
		record()
	}
	unmarkIssued(t, w.js)
	w.setRevocation(old, 0)
	prev := enrollReissue
	t.Cleanup(func() { enrollReissue = prev })
	enrollReissue = func(ctx context.Context, d enroll.Deps, a sap.Address, pub string) (enroll.Result, error) {
		record()
		return prev(ctx, d, a, pub)
	}
	r := w.run(args...)
	did := "; this run cancelled an earlier key of " + againAlice + " again: a server still accepted it"
	said := flat(r.errs)
	if r.code != 1 || !strings.Contains(said, "has no room for another entry") || !strings.Contains(said, flat(did)) ||
		strings.Contains(said, "nothing was changed") {
		t.Fatalf("%d %q %q", r.code, r.out, r.errs)
	}
	if w.accepts(creds) || w.key(againAlice) != cur {
		t.Error("the earlier key must be cancelled and the endpoint keep its key")
	}
}

// A renewed key whose record has no room is refused only by a run that must sign: a rerun that finds its join file
// written and good is finished. With the file gone, or its credential cancelled, the refusal is the one as before.
func TestEndpointFinishedRerunOfARenewedKeyWithNoRoom(t *testing.T) {
	for _, mode := range []string{"public-key", "staged", "create"} {
		for _, file := range []string{"good", "gone", "cancelled", "cancelled meanwhile"} {
			t.Run(mode+" "+file, func(t *testing.T) {
				h := newFleetEnv(t)
				fakeRevoke(t, nil)
				a := ad("fnr")
				var args []string
				var out string
				staged := mode != "public-key"
				if staged {
					verb := "reissue"
					if mode == "create" {
						verb = "create"
					}
					args, out = stoppedRun(t, h, verb, a, true)
				} else {
					args, out, _ = stoppedPublicKeyReissue(t, h, a)
				}
				pub := userOf(t, h, a)
				what := fmt.Sprintf("the public key %.8s...", pub)
				if staged {
					what = "the staged key " + out + ".pending"
				}
				var at int64 // the issue time of the credential in the file
				if staged {
					var err error
					if _, at, err = epOutUser(out, a, true); err != nil {
						t.Fatal(err)
					}
				} else {
					at = userJWTOf(t, out).IssuedAt
				}
				iat := time.Unix(at, 0)
				renewed, revoked := iat.Add(-time.Minute), iat.Add(-time.Minute-time.Second)
				if strings.HasPrefix(file, "cancelled") {
					renewed, revoked = iat.Add(time.Second), iat
				}
				h.recordTaggedAt(a, pub, renewTag, renewed)
				for h.issuedHistory0(pub) < store.IssuedMinHistory-1 {
					h.recordAt(a, pub, iat.Add(-time.Hour))
				}
				h.oldIssuedStream()
				fakeKeyRevokedAt(t, pub, revoked)
				switch file {
				case "gone":
					mustMove(t, out, filepath.Join(t.TempDir(), "moved.join"))
				case "cancelled meanwhile": // renewed after the first look at the file
					fakeKeyRevokedAt(t, pub, iat.Add(-time.Minute-time.Second))
					epBeforeKeepCheck = func() { fakeKeyRevokedAt(t, pub, revoked) }
					t.Cleanup(func() { epBeforeKeepCheck = nil })
				}
				was, _ := os.ReadFile(out)
				rev := h.issueRevision(pub)
				before := epSnapshot(t, h, h.dir, filepath.Dir(out))
				for _, extra := range [][]string{{"--dry-run", "--json"}, {"--json"}} {
					so, se, code := h.run(append(slices.Clone(args), extra...)...)
					// a dry run does not reach the second look
					if file == "good" || (file == "cancelled meanwhile" && extra[0] == "--dry-run") {
						if code != 0 {
							t.Fatalf("%v: %d %q %q", extra, code, so, se)
						}
						continue
					}
					var got struct{ Error, Hint string }
					want := "the issue record of " + what + " has no room for another entry"
					if err := json.Unmarshal([]byte(so), &got); err != nil || code != 1 || !strings.HasPrefix(got.Error, want) || got.Hint != setupFix {
						t.Fatalf("%v: %d %v %q %q", extra, code, err, so, se)
					}
				}
				if got := h.issueRevision(pub); got != rev {
					t.Errorf("an issue record was written: %d, was %d", got, rev)
				}
				if file != "good" {
					if got := epSnapshot(t, h, h.dir, filepath.Dir(out)); got != before {
						t.Errorf("state changed:\n%s\nwas:\n%s", got, before)
					}
					return
				}
				if got, err := os.ReadFile(out); err != nil || !bytes.Equal(got, was) || !gone(t, out+".pending") {
					t.Errorf("the output changed or the pending file was left (%v)", err)
				}
			})
		}
	}
}

// A deleted address cannot be used again: the refusal of a staged key whose state is not known says so and names no
// new key, also after a delete that stopped and left the directory record (#3191 point 28).
func TestEndpointDeletedAddressStagedKeyOfUnknownState(t *testing.T) {
	h := newFleetEnv(t)
	a := ad("gone")
	pub, _, seed := epKey(t, t.TempDir(), "k")
	if _, err := h.adminOf().Provision(context.Background(), a, pub, h.accountPub(), "", admin.Meta{}); err != nil {
		t.Fatal(err)
	}
	h.markRetired(a, store.RetiredPending)
	fakeKeyRevoked(t, func(p string) (bool, error) { return p == pub, nil })
	pending := h.creds(a) + ".pending"
	mustWrite(t, pending, seed)
	so, se, code := h.run("endpoint", "create", a.String())
	if code != 1 || so != "" || !strings.Contains(flat(se), "the key has no issue record") ||
		!strings.Contains(flat(se), "the address was deleted and cannot be used again") ||
		strings.Contains(flat(se), "new key") || !hinted(se, epAsideHint(pending, "")) {
		t.Errorf("%d %q %q", code, so, se)
	}
	if gone(t, pending) {
		t.Error("the pending file is gone")
	}
}

// What a create does after its second look (the policy, the issue record, the signing) has a step of its own: the time
// the look took is not taken from it.
func TestEndpointCreateSignsInAStepAfterTheSecondLook(t *testing.T) {
	h := newFleetEnv(t)
	fakeRevoke(t, nil)
	a := ad("after-look")
	args, out := stoppedRun(t, h, "create", a, true)
	pub, iat := epStagedPub(out+".pending"), outIat(t, out, a, true)
	const limit, look = 20 * time.Second, 3 * time.Second
	h.env["MASH_ADMIN_TIMEOUT"] = limit.String()
	// The credential in the join file is cancelled meanwhile, so the run signs a new one.
	epBeforeKeepCheck = func() {
		h.recordTaggedAt(a, pub, renewTag, time.Unix(iat+1, 0))
		fakeKeyRevokedAt(t, pub, time.Unix(iat, 0))
		passSecond(iat)
		read := keyRevokedAt
		keyRevokedAt = func(ctx context.Context, cfg config.Config, env func(string) string, servers int, p string, rr revRead) (apply.KeyRevocationTimes, error) {
			time.Sleep(look)
			return read(ctx, cfg, env, servers, p, rr)
		}
	}
	var left time.Duration
	prev := enrollCreate
	enrollCreate = func(ctx context.Context, d enroll.Deps, r enroll.Request) (enroll.Result, error) {
		if dl, ok := ctx.Deadline(); ok {
			left = time.Until(dl)
		}
		return prev(ctx, d, r)
	}
	t.Cleanup(func() { epBeforeKeepCheck, enrollCreate = nil, prev })
	if so, se, code := h.run(args...); code != 0 || !gone(t, out+".pending") {
		t.Fatalf("%d %q %q", code, so, se)
	}
	if left <= limit-look/2 {
		t.Errorf("%v of %v left for the signing, after a look of %v", left, limit, look)
	}
}
