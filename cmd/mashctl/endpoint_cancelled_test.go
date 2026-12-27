package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/jwt/v2"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/nats-io/nkeys"

	"github.com/bogworks/mash/internal/admin"
	"github.com/bogworks/mash/internal/apply"
	"github.com/bogworks/mash/internal/cliframe"
	"github.com/bogworks/mash/internal/config"
	"github.com/bogworks/mash/internal/ctlkeys"
	"github.com/bogworks/mash/internal/sap"
	"github.com/bogworks/mash/internal/store"
	"github.com/bogworks/mash/internal/testenv"
)

const (
	againAlice = "acme.demo.alice"
	againBob   = "acme.demo.bob"
)

// againWorld is a real server set up by mashctl init, whose revocations are real.
type againWorld struct {
	*confWorld
	cfg config.Config
	env func(string) string
}

func newAgainWorld(t *testing.T) againWorld {
	t.Helper()
	w := newConfWorld(t, true)
	env := func(k string) string { return w.a.env[k] }
	cfg, err := loadCtlConfig(env, config.LookupFromFunc(env), true)
	if err != nil {
		t.Fatal(err)
	}
	prev := revokeUsers
	revokeUsers = revokeUserKeys
	t.Cleanup(func() { revokeUsers = prev })
	return againWorld{confWorld: w, cfg: cfg, env: env}
}

// signed is a bucket whose entries mashctl signs, for writing one as mashctl does.
func (w *confWorld) signed(bucket string) (jetstream.KeyValue, error) {
	return testenv.SignedBy(w.ctx, w.js, bucket, keysAccountKey(w.t, w.a.src.ks))
}

func againAddr(t *testing.T, s string) sap.Address {
	t.Helper()
	a, err := sap.ParseAddress(s)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func (w againWorld) credsPath(addr string) string {
	return filepath.Join(w.a.env["MASH_CONFIG_DIR"], addr+".creds")
}

func (w againWorld) key(addr string) string {
	w.t.Helper()
	u, _, err := w.adm.UserOf(w.ctx, againAddr(w.t, addr))
	if err != nil {
		w.t.Fatal(err)
	}
	return u
}

// keepCreds copies the endpoint's creds file aside and returns the copy.
func (w againWorld) keepCreds(addr string) string {
	w.t.Helper()
	raw, err := os.ReadFile(w.credsPath(addr))
	if err != nil {
		w.t.Fatal(err)
	}
	p := filepath.Join(w.t.TempDir(), "kept.creds")
	if err := os.WriteFile(p, raw, 0o600); err != nil {
		w.t.Fatal(err)
	}
	return p
}

// accepts says whether the server takes the credential in the file.
func (w againWorld) accepts(creds string) bool {
	w.t.Helper()
	nc, err := nats.Connect(w.url, nats.UserCredentials(creds), nats.Timeout(15*time.Second), nats.MaxReconnects(0))
	if err != nil {
		if !strings.Contains(strings.ToLower(err.Error()), "authorization") && !strings.Contains(strings.ToLower(err.Error()), "revoked") {
			w.t.Fatalf("connect: %v", err)
		}
		return false
	}
	nc.Close()
	return true
}

// setRevocation changes the revocation of key in the account JWT, as another administrator's push of the whole
// account can: at 0 the entry is gone, else it is at that unix second.
func (w againWorld) setRevocation(key string, at int64) {
	w.t.Helper()
	dir, err := ctlkeys.DirFor(w.cfg, w.env)
	if err != nil {
		w.t.Fatal(err)
	}
	ks, err := ctlkeys.Open(dir, w.cfg.SigningKeyPub)
	if err != nil {
		w.t.Fatal(err)
	}
	akp, acct, err := ks.Account()
	if err != nil {
		w.t.Fatal(err)
	}
	akp.Wipe()
	okp, _, err := ks.Operator()
	if err != nil {
		w.t.Fatal(err)
	}
	defer okp.Wipe()
	nc, err := connectSys(w.cfg, "", w.env)
	if err != nil {
		w.t.Fatal(err)
	}
	defer nc.Close()
	m, err := nc.Request("$SYS.REQ.ACCOUNT."+acct+".CLAIMS.LOOKUP", nil, 5*time.Second)
	if err != nil {
		w.t.Fatal(err)
	}
	c, err := jwt.DecodeAccountClaims(string(m.Data))
	if err != nil {
		w.t.Fatal(err)
	}
	if at == 0 {
		delete(c.Revocations, key)
	} else {
		if c.Revocations == nil {
			c.Revocations = jwt.RevocationList{}
		}
		c.Revocations[key] = at
	}
	tok, err := c.Encode(okp)
	if err != nil {
		w.t.Fatal(err)
	}
	if _, err := nc.Request("$SYS.REQ.CLAIMS.UPDATE", []byte(tok), 5*time.Second); err != nil {
		w.t.Fatal(err)
	}
}

// fakeRevocations answers the account revocation reads, of one key and of several: f says how each key is revoked.
func fakeRevocations(t *testing.T, f func(pub string) (apply.KeyRevocationTimes, error)) {
	t.Helper()
	fakeSigningRead(t)
	prev, prevAll := keyRevokedAt, keysRevokedAt
	keyRevokedAt = func(_ context.Context, _ config.Config, _ func(string) string, _ int, p string, _ revRead) (apply.KeyRevocationTimes, error) {
		return f(p)
	}
	keysRevokedAt = func(_ context.Context, _ config.Config, _ func(string) string, _ int, pubs []string) (map[string]apply.KeyRevocationTimes, error) {
		out := map[string]apply.KeyRevocationTimes{}
		for _, p := range pubs {
			rev, err := f(p)
			if err != nil {
				return nil, err
			}
			out[p] = rev
		}
		return out, nil
	}
	t.Cleanup(func() { keyRevokedAt, keysRevokedAt = prev, prevAll })
}

// onOneServerOnly is a revocation one of two servers lost.
func onOneServerOnly(string) (apply.KeyRevocationTimes, error) {
	return apply.KeyRevocationTimes{Latest: time.Now(), Any: true}, nil
}

func revokedEverywhereAt(at time.Time) (apply.KeyRevocationTimes, error) {
	return apply.KeyRevocationTimes{Latest: at, Earliest: at, Any: true, All: true, Own: true}, nil
}

// deletedAlice is a world in which alice was created and deleted with a fake revocation; key is her key and creds a
// copy of her creds file.
func deletedAlice(t *testing.T) (w againWorld, key, creds string, calls *[]revokeCall) {
	t.Helper()
	w = newAgainWorld(t)
	calls = fakeRevoke(t, nil)
	w.do("endpoint", "create", againAlice)
	key, creds = w.key(againAlice), w.keepCreds(againAlice)
	w.do("endpoint", "delete", againAlice, "--yes")
	*calls = nil
	return w, key, creds, calls
}

func (w againWorld) restoreCreds(from string) {
	w.t.Helper()
	raw, err := os.ReadFile(from)
	if err != nil {
		w.t.Fatal(err)
	}
	if err := os.WriteFile(w.credsPath(againAlice), raw, 0o600); err != nil {
		w.t.Fatal(err)
	}
}

const (
	againLine        = "Cancelled the key of acme.demo.alice again: a server still accepted it\n"
	againEarlierLine = "Cancelled an earlier key of acme.demo.alice again: a server still accepted it\n" // the endpoint had its record
)

// A real server that lost the revocation of a deleted endpoint's key refuses it again after delete is run again, with
// the creds file still on this machine and without it.
func TestEndpointDeleteAgainCancelsALostKey(t *testing.T) {
	for _, withCreds := range []bool{true, false} {
		t.Run(map[bool]string{true: "with creds file", false: "without creds file"}[withCreds], func(t *testing.T) {
			w := newAgainWorld(t)
			w.do("endpoint", "create", againAlice)
			key, creds := w.key(againAlice), w.keepCreds(againAlice)
			w.do("endpoint", "delete", againAlice, "--yes")
			if w.accepts(creds) {
				t.Fatal("the delete did not cancel the key")
			}
			w.setRevocation(key, 0)
			if !w.accepts(creds) {
				t.Fatal("the lost revocation did not bring the credential back")
			}
			args := []string{"endpoint", "delete", againAlice}
			if withCreds {
				w.restoreCreds(creds)
				args = append(args, "--yes")
			}
			r := w.run(args...)
			if r.code != 0 || !strings.HasPrefix(r.out, againLine) || strings.Contains(r.out, "Deleted endpoint") != withCreds {
				t.Fatalf("%d %q %q", r.code, r.out, r.errs)
			}
			if w.accepts(creds) {
				t.Fatal("the credential is still accepted")
			}
			if _, err := os.Stat(w.credsPath(againAlice)); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("creds file left: %v", err)
			}
			if !withCreds {
				if r := w.run(append(args, "--yes")...); r.code != 1 || !strings.Contains(r.errs, "no endpoint acme.demo.alice") {
					t.Fatalf("third run: %d %q %q", r.code, r.out, r.errs)
				}
			}
		})
	}
}

// The revocation a renewal left, one second before the newest credential, does not cancel the key.
func TestEndpointDeleteAgainAfterOnlyARenewalsRevocationIsLeft(t *testing.T) {
	w := newAgainWorld(t)
	w.do("endpoint", "create", againAlice)
	key, creds := w.key(againAlice), w.keepCreds(againAlice)
	w.do("endpoint", "delete", againAlice, "--yes")
	_, uc := againClaims(t, creds)
	w.setRevocation(key, uc.IssuedAt-1)
	if !w.accepts(creds) {
		t.Fatal("an older entry refuses the credential")
	}
	if r := w.run("endpoint", "delete", againAlice); r.code != 0 || r.out != againLine {
		t.Fatalf("%d %q %q", r.code, r.out, r.errs)
	}
	if w.accepts(creds) {
		t.Fatal("still accepted")
	}
}

func againClaims(t *testing.T, path string) (string, *jwt.UserClaims) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	tok, err := jwt.ParseDecoratedJWT(raw)
	if err != nil {
		t.Fatal("no JWT")
	}
	uc, err := jwt.DecodeUserClaims(tok)
	if err != nil {
		t.Fatal(err)
	}
	return tok, uc
}

// Two servers of which one lost the revocation, and the comparison of times.
func TestEndpointDeleteAgainWhenOneServerLostIt(t *testing.T) {
	w, key, _, calls := deletedAlice(t)
	rec, found, err := w.adm.IssuedByKey(w.ctx, key)
	if err != nil || !found {
		t.Fatal(found, err)
	}
	issued, err := time.Parse(time.RFC3339, rec.IssuedAt)
	if err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		rev  func(string) (apply.KeyRevocationTimes, error)
		lost bool
	}{
		"one server lacks it":     {onOneServerOnly, true},
		"older than the newest":   {func(string) (apply.KeyRevocationTimes, error) { return revokedEverywhereAt(issued.Add(-time.Second)) }, true},
		"at the newest issuance":  {func(string) (apply.KeyRevocationTimes, error) { return revokedEverywhereAt(issued) }, false},
		"no server has it at all": {func(string) (apply.KeyRevocationTimes, error) { return apply.KeyRevocationTimes{}, nil }, true},
	} {
		t.Run(name, func(t *testing.T) {
			fakeRevocations(t, tc.rev)
			*calls = nil
			args := []string{"endpoint", "delete", againAlice}
			if !tc.lost {
				args = append(args, "--yes") // as before, delete asks first when no key is cancelled
			}
			r := w.run(args...)
			if tc.lost {
				if r.code != 0 || r.out != againLine || len(*calls) != 1 || !slices.Equal((*calls)[0].users, []string{key}) {
					t.Fatalf("%d %q %q %v", r.code, r.out, r.errs, *calls)
				}
				return
			}
			if r.code != 1 || !strings.Contains(r.errs, "no endpoint "+againAlice) || len(*calls) != 0 {
				t.Fatalf("%d %q %q %v", r.code, r.out, r.errs, *calls)
			}
		})
	}
}

// With every key cancelled nothing is pushed, and the output is what it was: with a creds file and without.
func TestEndpointDeleteAgainNothingLost(t *testing.T) {
	w, _, creds, calls := deletedAlice(t)
	w.restoreCreds(creds)
	r := w.run("endpoint", "delete", againAlice, "--yes")
	if r.code != 0 || !strings.HasPrefix(r.out, "Deleted endpoint acme.demo.alice\n") || strings.Contains(r.out, "again") || len(*calls) != 0 {
		t.Fatalf("%d %q %q %v", r.code, r.out, r.errs, *calls)
	}
	// with nothing left to do there is nothing to ask either
	prevTerm := stdinIsTerminal
	stdinIsTerminal = func() bool { return false }
	t.Cleanup(func() { stdinIsTerminal = prevTerm })
	for _, flags := range [][]string{{"--yes"}, nil, {"--dry-run"}} {
		r = w.run(append([]string{"endpoint", "delete", againAlice}, flags...)...)
		if r.code != 1 || r.out != "" || !strings.Contains(r.errs, "no endpoint "+againAlice) || len(*calls) != 0 {
			t.Fatalf("%v: %d %q %q %v", flags, r.code, r.out, r.errs, *calls)
		}
	}
}

// A server that does not answer, at the read or at the push, is an error: nothing says Deleted and the creds file
// stays. The text says what is known of an endpoint that is deleted already.
func TestEndpointDeleteAgainServerDoesNotAnswer(t *testing.T) {
	silent := "refusing: server s2 did not answer the account record request, and only 1 of 2 servers answered the account lookup"
	short := &apply.ConfirmError{Confirmed: 1, Listed: 2, Msg: "revoke: not confirmed"}
	unread := &apply.ConfirmError{Confirmed: 2, Listed: 2, Msg: "revoke: not confirmed"}
	lostSigning := &ctlkeys.SigningNkMissingError{Dir: "/keys"}
	var frame *cliframe.Error
	if !errors.As(lostSigning, &frame) {
		t.Fatal("no frame")
	}
	const hint = " hint: mashctl endpoint delete " + againAlice
	for name, tc := range map[string]struct {
		read, push error
		keys       int
		want       string // stderr, all space run together
	}{
		"at the read": {read: errors.New(silent), keys: 1, want: "error: " + silent + ": nothing was changed" + hint},
		"one server short": {push: short, keys: 1,
			want: "error: the key of acme.demo.alice is not cancelled yet: 1 of 2 servers did not confirm it" + hint},
		"one server short, two keys": {push: short, keys: 2,
			want: "error: the keys of acme.demo.alice are not cancelled yet: 1 of 2 servers did not confirm them" + hint},
		"not read back": {push: unread, keys: 1,
			want: "error: the key of acme.demo.alice may not be cancelled: 2 servers took the cancellation but it could not be read back" + hint},
		"not read back, two keys": {push: unread, keys: 2,
			want: "error: the keys of acme.demo.alice may not be cancelled: 2 servers took the cancellation but it could not be read back" + hint},
		"push fails":       {push: errors.New(silent), keys: 1, want: "error: " + silent + "; nothing was revoked" + hint},
		"signing key lost": {push: lostSigning, keys: 1, want: flat("error: " + frame.Msg + " hint: " + frame.Hint)},
	} {
		t.Run(name, func(t *testing.T) {
			var w againWorld
			var creds string
			if tc.keys == 2 { // a replaced key and the one the endpoint was deleted with
				w = newAgainWorld(t)
				fakeRevoke(t, nil)
				w.do("endpoint", "create", againAlice)
				w.do("endpoint", "reissue", againAlice)
				creds = w.keepCreds(againAlice)
				w.do("endpoint", "delete", againAlice, "--yes")
			} else {
				w, _, creds, _ = deletedAlice(t)
			}
			w.restoreCreds(creds)
			calls := fakeRevoke(t, tc.push)
			fakeRevocations(t, onOneServerOnly)
			if tc.read != nil {
				fakeRevocations(t, func(string) (apply.KeyRevocationTimes, error) { return apply.KeyRevocationTimes{}, tc.read })
			}
			r := w.run("endpoint", "delete", againAlice, "--yes")
			if r.code != 1 || r.out != "" || flat(r.errs) != tc.want {
				t.Fatalf("%d %q %q, want %q", r.code, r.out, r.errs, tc.want)
			}
			if n, l := maxLine(r.errs); n > 80 {
				t.Errorf("%d columns: %q", n, l)
			}
			t.Logf("\n%s", r.errs)
			if tc.read != nil && len(*calls) != 0 {
				t.Fatalf("pushed %v", *calls)
			}
			if tc.read == nil && (len(*calls) != 1 || len((*calls)[0].users) != tc.keys) {
				t.Fatalf("calls %v", *calls)
			}
			if _, err := os.Stat(w.credsPath(againAlice)); err != nil {
				t.Fatalf("creds file moved: %v", err)
			}
		})
	}
}

// Dry run, --json and the confirmation.
func TestEndpointDeleteAgainDryRunJSONAndConfirm(t *testing.T) {
	w, _, creds, calls := deletedAlice(t)
	fakeRevocations(t, onOneServerOnly)
	const would = "Would cancel the key of acme.demo.alice again: a server still accepts it\n"
	if r := w.run("endpoint", "delete", againAlice, "--dry-run"); r.code != 0 || r.out != would || len(*calls) != 0 {
		t.Fatalf("%d %q %q %v", r.code, r.out, r.errs, *calls)
	}
	var j map[string]any
	r := w.run("endpoint", "delete", againAlice, "--dry-run", "--json")
	if r.code != 0 || json.Unmarshal([]byte(r.out), &j) != nil || j["cancelled_again"] != 1.0 || j["dry_run"] != true || len(*calls) != 0 {
		t.Fatalf("%d %q %q", r.code, r.out, r.errs)
	}
	// re-cancelling alone asks nothing, with no terminal and no --yes
	prevTerm := stdinIsTerminal
	stdinIsTerminal = func() bool { return false }
	t.Cleanup(func() { stdinIsTerminal = prevTerm })
	r = w.run("endpoint", "delete", againAlice, "--json")
	j = nil
	if r.code != 0 || json.Unmarshal([]byte(r.out), &j) != nil || j["cancelled_again"] != 1.0 || j["deleted"] != true || len(*calls) != 1 {
		t.Fatalf("%d %q %q %v", r.code, r.out, r.errs, *calls)
	}
	// with a creds file to move it asks as before, and cancels nothing before the answer
	w.restoreCreds(creds)
	*calls = nil
	if r := w.run("endpoint", "delete", againAlice); r.code == 0 || len(*calls) != 0 {
		t.Fatalf("%d %q %q %v", r.code, r.out, r.errs, *calls)
	}
	r = w.run("endpoint", "delete", againAlice, "--dry-run")
	if r.code != 0 || !strings.HasPrefix(r.out, would+"Would delete endpoint acme.demo.alice") || len(*calls) != 0 {
		t.Fatalf("%d %q %q", r.code, r.out, r.errs)
	}
	fakeRevocations(t, func(string) (apply.KeyRevocationTimes, error) { return revokedEverywhereAt(time.Now().Add(time.Hour)) })
	j = nil
	r = w.run("endpoint", "delete", againAlice, "--yes", "--json")
	if r.code != 0 || json.Unmarshal([]byte(r.out), &j) != nil {
		t.Fatalf("%d %q %q", r.code, r.out, r.errs)
	}
	if _, ok := j["cancelled_again"]; ok {
		t.Fatalf("cancelled_again must be omitted: %q", r.out)
	}
}

func TestEndpointDeleteNeverExisted(t *testing.T) {
	w := newAgainWorld(t)
	calls := fakeRevoke(t, nil)
	fakeRevocations(t, onOneServerOnly)
	r := w.run("endpoint", "delete", "acme.demo.carol", "--yes")
	if r.code != 1 || !strings.Contains(r.errs, "no endpoint acme.demo.carol") || len(*calls) != 0 {
		t.Fatalf("%d %q %q %v", r.code, r.out, r.errs, *calls)
	}
}

// lostOnly is a lost revocation of exactly the given keys; every other key is cancelled everywhere.
func lostOnly(keys ...string) func(string) (apply.KeyRevocationTimes, error) {
	return func(p string) (apply.KeyRevocationTimes, error) {
		if slices.Contains(keys, p) {
			return onOneServerOnly(p)
		}
		return revokedEverywhereAt(time.Now().Add(time.Hour))
	}
}

// reissuedAlice is a world with alice reissued once; old is the replaced key.
func reissuedAlice(t *testing.T) (w againWorld, old string, calls *[]revokeCall) {
	t.Helper()
	w = newAgainWorld(t)
	calls = fakeRevoke(t, nil)
	w.do("endpoint", "create", againAlice)
	old = w.key(againAlice)
	w.do("endpoint", "reissue", againAlice)
	*calls = nil
	return w, old, calls
}

const reissueAgainLine = "Cancelled an earlier key of acme.demo.alice again"

// A real server that lost the revocation of a replaced key refuses it again after the next reissue; the new key works.
func TestEndpointReissueCancelsALostEarlierKey(t *testing.T) {
	w := newAgainWorld(t)
	w.do("endpoint", "create", againAlice)
	k1, creds1 := w.key(againAlice), w.keepCreds(againAlice)
	w.do("endpoint", "reissue", againAlice)
	creds2 := w.keepCreds(againAlice)
	w.setRevocation(k1, 0)
	if !w.accepts(creds1) {
		t.Fatal("the lost revocation did not bring the credential back")
	}
	r := w.run("endpoint", "reissue", againAlice, "--json")
	var j map[string]any
	if r.code != 0 || json.Unmarshal([]byte(r.out), &j) != nil || j["cancelled_again"] != 1.0 {
		t.Fatalf("%d %q %q", r.code, r.out, r.errs)
	}
	if w.accepts(creds1) || w.accepts(creds2) || !w.accepts(w.credsPath(againAlice)) {
		t.Fatal("only the newest credential must work")
	}
	r = w.run("endpoint", "reissue", againAlice)
	if r.code != 0 || strings.Contains(r.out, "again") {
		t.Fatalf("nothing lost: %d %q %q", r.code, r.out, r.errs)
	}
}

func TestEndpointReissueTextAndCallsForLostKeys(t *testing.T) {
	w, old, calls := reissuedAlice(t)
	cur := w.key(againAlice)
	fakeRevocations(t, lostOnly(old))
	r := w.run("endpoint", "reissue", againAlice)
	// what to do next stands directly after the success line; the line about the earlier key comes last
	want := "Reissued credentials for acme.demo.alice\n" + reissueNext(againAlice) + reissueAgainLine + ": a server still accepted it\n"
	if r.code != 0 || r.out != want {
		t.Fatalf("%d %q %q, want %q", r.code, r.out, r.errs, want)
	}
	newest := w.key(againAlice)
	if len(*calls) != 1 || !slices.Equal((*calls)[0].users, []string{cur, old}) || slices.Contains((*calls)[0].users, newest) {
		t.Fatalf("calls %v", *calls)
	}
}

// A server that does not answer the read of an earlier key's revocation stops the reissue before anything is pushed.
// The same command run again finishes it and cancels the lost earlier key.
func TestEndpointReissueServerDoesNotAnswerForAnEarlierKey(t *testing.T) {
	silent := "refusing: server s2 did not answer the account record request, and only 1 of 2 servers answered the account lookup"
	w, old, calls := reissuedAlice(t)
	cur, creds := w.key(againAlice), w.keepCreds(againAlice)
	fakeRevocations(t, func(p string) (apply.KeyRevocationTimes, error) {
		if p == old {
			return apply.KeyRevocationTimes{}, errors.New(silent)
		}
		return revokedEverywhereAt(time.Now().Add(time.Hour))
	})
	r := w.run("endpoint", "reissue", againAlice)
	pending := w.credsPath(againAlice) + ".pending"
	staged := epStagedPub(pending)
	t.Logf("exit %d\nstdout:\n%s\nstderr:\n%s\nold %s\ncur %s\nstaged %s\ndirectory %s", r.code, r.out, r.errs, old, cur, staged, w.key(againAlice))
	if r.code == 0 || !strings.Contains(flat(r.errs), "server s2 did not answer") || strings.Contains(strings.ToLower(r.out), "reissued") {
		t.Fatalf("%d %q %q", r.code, r.out, r.errs)
	}
	if len(*calls) != 0 || w.key(againAlice) != cur {
		t.Fatalf("changed: %v", *calls)
	}
	if was, err := os.ReadFile(creds); err != nil {
		t.Fatal(err)
	} else if is, err := os.ReadFile(w.credsPath(againAlice)); err != nil || string(is) != string(was) {
		t.Fatalf("creds file changed: %v", err)
	}
	if _, err := os.Stat(pending); !errors.Is(err, os.ErrNotExist) || staged != "" {
		t.Fatalf("a key was staged: %q %v", staged, err)
	}
	if e := flat(r.errs); !strings.Contains(e, "nothing was changed") || strings.Contains(e, "partly reissued") ||
		!strings.Contains(e, "hint: mashctl endpoint reissue "+againAlice) {
		t.Fatalf("%q", r.errs)
	}

	fakeRevocations(t, lostOnly(old))
	r = w.run("endpoint", "reissue", againAlice)
	t.Logf("rerun: exit %d\nstdout:\n%s\nstderr:\n%s", r.code, r.out, r.errs)
	if r.code != 0 || w.key(againAlice) == cur || len(*calls) != 1 || !slices.Equal((*calls)[0].users, []string{cur, old}) {
		t.Fatalf("rerun: %d %q %q %v", r.code, r.out, r.errs, *calls)
	}
	if _, err := os.Stat(pending); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("pending file left: %v", err)
	}
}

// Several earlier keys are read once, and before the name lock is taken: the read can take that lock itself.
func TestEndpointReissueReadsEarlierKeysOnceBeforeTheLock(t *testing.T) {
	w := newAgainWorld(t)
	calls := fakeRevoke(t, nil)
	allKeysCancelled(t)
	w.do("endpoint", "create", againAlice)
	var old []string
	for range 3 {
		old = append(old, w.key(againAlice))
		w.do("endpoint", "reissue", againAlice)
	}
	cur := w.key(againAlice)
	*calls = nil
	fakeRevocations(t, lostOnly(old...))
	single := 0
	one := keyRevokedAt
	keyRevokedAt = func(ctx context.Context, cfg config.Config, env func(string) string, n int, p string, read revRead) (apply.KeyRevocationTimes, error) {
		if slices.Contains(old, p) {
			single++
		}
		return one(ctx, cfg, env, n, p, read)
	}
	var reads [][]string
	var locked []error
	all := keysRevokedAt
	keysRevokedAt = func(ctx context.Context, cfg config.Config, env func(string) string, n int, pubs []string) (map[string]apply.KeyRevocationTimes, error) {
		reads = append(reads, slices.Clone(pubs))
		lctx, cancel := context.WithTimeout(w.ctx, 3*time.Second)
		defer cancel()
		locked = append(locked, w.adm.WithNameLock(lctx, againAddr(t, againAlice), func(context.Context, admin.NameLock) error { return nil }))
		return all(ctx, cfg, env, n, pubs)
	}
	w.do("endpoint", "reissue", againAlice)
	want := slices.Sorted(slices.Values(old))
	if single != 0 || len(reads) != 1 || !slices.Equal(reads[0], want) {
		t.Fatalf("%d single reads, reads %v, want one of %v", single, reads, want)
	}
	if locked[0] != nil {
		t.Fatalf("the name lock was held during the read: %v", locked[0])
	}
	if len(*calls) != 1 || !slices.Equal((*calls)[0].users, append([]string{cur}, want...)) {
		t.Fatalf("calls %v", *calls)
	}
}

// An earlier key that another run made current between the read and the lock is cancelled as the current key only.
func TestEndpointReissueEarlierKeyThatBecameCurrent(t *testing.T) {
	w, old, calls := reissuedAlice(t)
	cur := w.key(againAlice)
	addr := againAddr(t, againAlice)
	_, acct, err := w.adm.UserOf(w.ctx, addr)
	if err != nil {
		t.Fatal(err)
	}
	fakeRevocations(t, lostOnly(old))
	all := keysRevokedAt
	keysRevokedAt = func(ctx context.Context, cfg config.Config, env func(string) string, n int, pubs []string) (map[string]apply.KeyRevocationTimes, error) {
		if err := w.adm.WithNameLock(w.ctx, addr, func(ctx context.Context, l admin.NameLock) error {
			_, err := w.adm.SetUserLocked(ctx, l, addr, acct, cur, old)
			return err
		}); err != nil {
			t.Error(err)
		}
		return all(ctx, cfg, env, n, pubs)
	}
	r := w.run("endpoint", "reissue", againAlice)
	if r.code != 0 || strings.Contains(r.out, "again") || len(*calls) != 1 || !slices.Equal((*calls)[0].users, []string{old}) {
		t.Fatalf("%d %q %q %v", r.code, r.out, r.errs, *calls)
	}
}

// A staged key of a killed run is the new key: a reissue that uses it does not cancel it.
func TestEndpointReissueDoesNotCancelAStagedKey(t *testing.T) {
	w := newAgainWorld(t)
	calls := fakeRevoke(t, nil)
	w.do("endpoint", "create", againAlice)
	cur := w.key(againAlice)
	staged, seed, _, err := epStageKey(w.credsPath(againAlice) + ".pending")
	if err != nil {
		t.Fatal(err)
	}
	clear(seed)
	list := epEarlierKeys
	epEarlierKeys = func(ctx context.Context, adm *admin.Admin, addr sap.Address, m *store.Retired) (map[string]time.Time, []error, error) {
		keys, damaged, err := list(ctx, adm, addr, m)
		if err == nil {
			keys[staged] = time.Now()
		}
		return keys, damaged, err
	}
	t.Cleanup(func() { epEarlierKeys = list })
	fakeRevocations(t, func(p string) (apply.KeyRevocationTimes, error) {
		if p == staged {
			return apply.KeyRevocationTimes{}, nil
		}
		return onOneServerOnly(p)
	})
	*calls = nil
	// the real run leaves the new key out once more just before it cancels, so only the dry run shows a key counted here
	r := w.run("endpoint", "reissue", againAlice, "--dry-run")
	if r.code != 0 || r.out != "Would reissue credentials for acme.demo.alice\nMail acme.demo.alice sent that is not read yet would be refused.\nLet the receivers read it first.\n" || len(*calls) != 0 {
		t.Fatalf("dry run: %d %q %q %v", r.code, r.out, r.errs, *calls)
	}
	r = w.run("endpoint", "reissue", againAlice)
	if r.code != 0 || len(*calls) != 1 || !slices.Equal((*calls)[0].users, []string{cur}) || w.key(againAlice) != staged {
		t.Fatalf("%d %q %q %v", r.code, r.out, r.errs, *calls)
	}
}

// stoppedReissue leaves acme.demo.alice as a reissue does that was stopped after the directory moved to the new key and
// before the output was written. args is the command that finishes it, out the file it writes, and creds a copy of the
// credentials that were replaced.
func stoppedReissue(t *testing.T, w againWorld, ownKey bool) (args []string, out, old, creds string) {
	t.Helper()
	w.do("endpoint", "create", againAlice)
	old, creds = w.key(againAlice), w.keepCreds(againAlice)
	args = []string{"endpoint", "reissue", againAlice}
	if ownKey {
		w.do(args...)
		out = w.credsPath(againAlice)
		w.stageFrom(out)
		w.restoreCreds(creds)
		return args, out, old, creds
	}
	kp, err := nkeys.CreateUser()
	if err != nil {
		t.Fatal(err)
	}
	pub, err := kp.PublicKey()
	if err != nil {
		t.Fatal(err)
	}
	out = filepath.Join(t.TempDir(), "alice.join")
	args = append(args, "--out", out, "--public-key", pubFile(t, pub))
	w.do(args...)
	if err := os.Rename(out, out+".done"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(out+".pending", epMarker(pub, againAddr(t, againAlice), false), 0o600); err != nil {
		t.Fatal(err)
	}
	return args, out, old, creds
}

// stageFrom writes the seed of the creds file at path as the staged key of a stopped run.
func (w againWorld) stageFrom(path string) {
	w.t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		w.t.Fatal(err)
	}
	kp, err := jwt.ParseDecoratedUserNKey(raw)
	if err != nil {
		w.t.Fatal(err)
	}
	seed, err := kp.Seed()
	if err != nil {
		w.t.Fatal(err)
	}
	if err := os.WriteFile(path+".pending", append(seed, '\n'), 0o600); err != nil {
		w.t.Fatal(err)
	}
}

// A reissue that finishes a stopped one cancels the replaced key again when a server accepts it after all, and only then.
func TestEndpointReissueResumedCancelsALostKey(t *testing.T) {
	for name, ownKey := range map[string]bool{"own key": true, "public key": false} {
		t.Run(name, func(t *testing.T) {
			w := newAgainWorld(t)
			args, out, old, creds := stoppedReissue(t, w, ownKey)
			cur := w.key(againAlice)
			w.setRevocation(old, 0)
			if !w.accepts(creds) {
				t.Fatal("the lost revocation did not bring the credential back")
			}
			r := w.run(append(args, "--json")...)
			var j map[string]any
			if r.code != 0 || json.Unmarshal([]byte(r.out), &j) != nil || j["cancelled_again"] != 1.0 {
				t.Fatalf("%d %q %q", r.code, r.out, r.errs)
			}
			if _, err := os.Stat(out); err != nil || w.accepts(creds) || w.key(againAlice) != cur {
				t.Fatalf("%v; the replaced credential must not work, and the key must stay", err)
			}
			if ownKey && !w.accepts(out) {
				t.Fatal("the new credential must work")
			}
		})
		t.Run(name+", nothing lost", func(t *testing.T) {
			w := newAgainWorld(t)
			calls := fakeRevoke(t, nil)
			args, out, _, _ := stoppedReissue(t, w, ownKey)
			*calls = nil
			r := w.run(args...)
			if _, err := os.Stat(out); err != nil || r.code != 0 || strings.Contains(r.out, "again") || len(*calls) != 0 {
				t.Fatalf("%v %d %q %q %v", err, r.code, r.out, r.errs, *calls)
			}
		})
		t.Run(name+", the cancellation fails", func(t *testing.T) {
			w := newAgainWorld(t)
			fakeRevoke(t, nil)
			args, out, old, _ := stoppedReissue(t, w, ownKey)
			onlyOld := func(p string) (apply.KeyRevocationTimes, error) { // the key to sign is not revoked at all
				if p == old {
					return onOneServerOnly(p)
				}
				return apply.KeyRevocationTimes{}, nil
			}
			calls := fakeRevoke(t, errors.New("no answer from s2"))
			fakeRevocations(t, onlyOld)
			before, _ := os.ReadFile(out)
			r := w.run(args...)
			after, _ := os.ReadFile(out)
			want := "error: an earlier key of acme.demo.alice may not be cancelled: no answer from s2 hint: mashctl " + strings.Join(args, " ")
			if r.code != 1 || r.out != "" || unkept(flat(r.errs)) != want || len(*calls) != 1 || !slices.Equal((*calls)[0].users, []string{old}) {
				t.Fatalf("%d %q %q %v, want %q", r.code, r.out, r.errs, *calls, want)
			}
			if !bytes.Equal(before, after) {
				t.Fatal("the output was written")
			}
			calls = fakeRevoke(t, nil) // the same command finishes it
			fakeRevocations(t, onlyOld)
			r = w.run(args...)
			if r.code != 0 || !strings.Contains(r.out, reissueAgainLine) || len(*calls) != 1 || !slices.Equal((*calls)[0].users, []string{old}) {
				t.Fatalf("%d %q %q %v", r.code, r.out, r.errs, *calls)
			}
		})
	}
}

// A reissue that finishes a stopped create cancels nothing, also when the earlier keys cannot be listed.
func TestEndpointReissueFinishesAStoppedCreate(t *testing.T) {
	for name, listErr := range map[string]error{"listed": nil, "not listed": errors.New("no list")} {
		t.Run(name, func(t *testing.T) {
			w := newAgainWorld(t)
			calls := fakeRevoke(t, nil)
			w.do("endpoint", "create", againAlice)
			cur, path := w.key(againAlice), w.credsPath(againAlice)
			w.stageFrom(path)
			if err := os.Rename(path, filepath.Join(t.TempDir(), "gone")); err != nil {
				t.Fatal(err)
			}
			if listErr != nil {
				prev := epEarlierKeys
				epEarlierKeys = func(context.Context, *admin.Admin, sap.Address, *store.Retired) (map[string]time.Time, []error, error) {
					return nil, nil, listErr
				}
				t.Cleanup(func() { epEarlierKeys = prev })
			}
			r := w.run("endpoint", "reissue", againAlice)
			if r.code != 0 || r.out != "Reissued credentials for acme.demo.alice\n" || len(*calls) != 0 || w.key(againAlice) != cur || !w.accepts(path) {
				t.Fatalf("%d %q %q %v", r.code, r.out, r.errs, *calls)
			}
		})
	}
}

// The future-issued check covers every key: one refusal refuses all.
func TestEndpointFutureIssuedEarlierKeyRefuses(t *testing.T) {
	addr := againAddr(t, againAlice)
	future := func(w againWorld, key string) {
		t.Helper()
		rec, found, err := w.adm.IssuedByKey(w.ctx, key)
		if err != nil || !found {
			t.Fatal(found, err)
		}
		rec.IssuedAt = time.Now().Add(48 * time.Hour).UTC().Format(time.RFC3339)
		raw, err := json.Marshal(rec) // the store does not re-record a revoked key, so the entry is written as it is
		if err != nil {
			t.Fatal(err)
		}
		w.put(key, raw)
	}
	t.Run("reissue", func(t *testing.T) {
		w, old, calls := reissuedAlice(t)
		cur := w.key(againAlice)
		future(w, old)
		before := w.issuedRevisions()
		r := w.run("endpoint", "reissue", againAlice)
		if r.code != 1 || !strings.Contains(strings.Join(strings.Fields(r.errs), " "), "dated in the future") && !strings.Contains(strings.Join(strings.Fields(r.errs), " "), "issued in the future") {
			t.Fatalf("%d %q %q", r.code, r.out, r.errs)
		}
		if len(*calls) != 0 || w.key(againAlice) != cur {
			t.Fatalf("changed: %v", *calls)
		}
		if after := w.issuedRevisions(); !maps.Equal(before, after) {
			t.Fatalf("the issue record changed: %v, was %v", after, before)
		}
		// the staged key and the rotation marker have this name
		if _, err := os.Lstat(w.credsPath(againAlice) + ".pending"); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("a staged key or marker was left: %v", err)
		}
	})
	t.Run("delete again", func(t *testing.T) {
		w, key, _, calls := deletedAlice(t)
		if _, _, err := w.adm.UserOf(w.ctx, addr); err == nil {
			t.Fatal("not deleted")
		}
		future(w, key)
		fakeRevocations(t, onOneServerOnly)
		r := w.run("endpoint", "delete", againAlice)
		if r.code != 1 || !strings.Contains(strings.Join(strings.Fields(r.errs), " "), "in the future") || len(*calls) != 0 {
			t.Fatalf("%d %q %q %v", r.code, r.out, r.errs, *calls)
		}
	})
}

func (w againWorld) damage(key string) {
	w.t.Helper()
	w.put(key, []byte("not json"))
}

// put writes the issue record entry of key as it is.
func (w againWorld) put(key string, raw []byte) {
	w.t.Helper()
	kv, err := w.signed(store.IssuedBucket)
	if err != nil {
		w.t.Fatal(err)
	}
	if _, err := kv.Put(w.ctx, key, raw); err != nil {
		w.t.Fatal(err)
	}
}

// issuedRevisions is the latest revision of every entry of the issue record.
func (w againWorld) issuedRevisions() map[string]uint64 {
	w.t.Helper()
	kv, err := w.signed(store.IssuedBucket)
	if err != nil {
		w.t.Fatal(err)
	}
	keys, err := kv.Keys(w.ctx)
	if err != nil {
		w.t.Fatal(err)
	}
	out := map[string]uint64{}
	for _, k := range keys {
		e, err := kv.Get(w.ctx, k)
		if err != nil {
			w.t.Fatal(err)
		}
		out[k] = e.Revision()
	}
	return out
}

// A damaged record, of another endpoint or of an earlier key that is still cancelled, does not block a reissue: one
// warning line, and only the current key is cancelled.
func TestEndpointReissueWithADamagedRecord(t *testing.T) {
	for _, which := range []string{"another endpoint", "an earlier key"} {
		t.Run(which, func(t *testing.T) {
			w, old, calls := reissuedAlice(t)
			w.do("endpoint", "create", againBob)
			bad := w.key(againBob)
			if which == "an earlier key" {
				bad = old
			}
			cur := w.key(againAlice)
			w.damage(bad)
			*calls = nil
			r := w.run("endpoint", "reissue", againAlice)
			if r.code != 0 || strings.Contains(r.out, "again") || strings.Count(r.errs, damagedLine) != 1 {
				t.Fatalf("%d %q %q", r.code, r.out, r.errs)
			}
			if len(*calls) != 1 || !slices.Equal((*calls)[0].users, []string{cur}) {
				t.Fatalf("calls %v", *calls)
			}
		})
	}
}

// A replaced key with a full, covered history, and still cancelled, does not block later reissues.
func TestEndpointReissueAfterAReplacedKeyWithFullHistory(t *testing.T) {
	w := newAgainWorld(t)
	calls := fakeRevoke(t, nil)
	w.do("endpoint", "create", againAlice)
	old := w.key(againAlice)
	rec, found, err := w.adm.IssuedByKey(w.ctx, old)
	if err != nil || !found {
		t.Fatal(found, err)
	}
	base := time.Now().Add(-time.Hour)
	for i := 1; i < store.IssuedHistory; i++ {
		rec.IssuedAt = base.Add(time.Duration(i) * time.Second).UTC().Format(time.RFC3339)
		if err := w.adm.RecordIssuedChecked(w.ctx, rec); err != nil {
			t.Fatal(err)
		}
	}
	w.do("endpoint", "reissue", againAlice)
	for range 2 {
		cur := w.key(againAlice)
		*calls = nil
		w.do("endpoint", "reissue", againAlice)
		if len(*calls) != 1 || !slices.Equal((*calls)[0].users, []string{cur}) {
			t.Fatalf("calls %v", *calls)
		}
	}
}

// doctor names the address of a revoked key that is still connected and says which command cancels it.
func TestDoctorRevokedKeyNamesTheAddressAndHint(t *testing.T) {
	w := newAgainWorld(t)
	fakeRevoke(t, nil)
	w.do("endpoint", "create", againAlice)
	w.do("endpoint", "create", againBob)
	alice, bob := w.key(againAlice), w.key(againBob)
	w.do("endpoint", "reissue", againAlice)
	w.do("endpoint", "delete", againBob, "--yes")
	kp, err := nkeys.CreateUser()
	if err != nil {
		t.Fatal(err)
	}
	admKey, err := kp.PublicKey()
	if err != nil {
		t.Fatal(err)
	}
	if err := w.adm.RecordIssuedChecked(w.ctx, store.Issued{PublicKey: admKey, Kind: store.IssuedAdmin, Tags: []string{},
		IssuedAt: time.Now().UTC().Format(time.RFC3339)}); err != nil {
		t.Fatal(err)
	}
	if err := w.adm.MarkRevoked(w.ctx, admKey, time.Now()); err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) (string, string, int) { return w.a.run(args...) }
	for _, tc := range []struct {
		name         string
		keys         []string
		detail, hint string
	}{
		{"directory", []string{alice}, "1 revoked key is still connected: acme.demo.alice", "mashctl endpoint reissue acme.demo.alice"},
		{"deleted", []string{bob}, "1 revoked key is still connected: acme.demo.bob", "mashctl endpoint delete acme.demo.bob"},
		{"neither", []string{admKey}, "1 revoked key is still connected", ""},
		{"several", []string{alice, bob, admKey}, "3 revoked keys are still connected: acme.demo.alice, acme.demo.bob", "mashctl endpoint reissue acme.demo.alice"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scriptScans(t, keyScan(false, tc.keys...))
			_, by, code := doctorJSON(t, run)
			c := by["keys"]
			got := ""
			if c.Fix != nil {
				got = *c.Fix
			}
			if code != 1 || c.State != "fail" || !strings.HasPrefix(c.Detail, tc.detail) || got != tc.hint ||
				(tc.hint == "" && strings.Contains(c.Detail, ":")) {
				t.Fatalf("%d %q %q", code, c.Detail, got)
			}
			out, errb, _ := run("doctor")
			if n, l := maxLine(out + errb); n > 80 && !strings.Contains(l, w.url) {
				t.Fatalf("%d columns: %q", n, l)
			}
			if tc.hint != "" && !strings.Contains(errb, "hint: "+tc.hint+"\n") {
				t.Fatalf("%q", errb)
			}
		})
	}
	// a delete that was stopped may leave the directory entry: reissue would refuse, delete finishes it
	t.Run("delete stopped", func(t *testing.T) {
		w.stopDelete()
		scriptScans(t, keyScan(false, alice))
		_, by, code := doctorJSON(t, run)
		if c := by["keys"]; code != 1 || c.Fix == nil || *c.Fix != "mashctl endpoint delete acme.demo.alice" {
			t.Fatalf("%d %+v", code, c)
		}
	})
}

// stopDelete leaves alice as a delete does that was stopped after it wrote the retirement marker.
func (w againWorld) stopDelete() {
	w.t.Helper()
	kv, err := w.signed(store.RetiredBucket)
	if err != nil {
		w.t.Fatal(err)
	}
	v, err := json.Marshal(store.Retired{Owner: "acme", Group: "demo", Instance: "alice", User: w.key(againAlice),
		RetiredAt: time.Now().UTC().Format(time.RFC3339), State: store.RetiredPending})
	if err != nil {
		w.t.Fatal(err)
	}
	if _, err := kv.Put(w.ctx, "acme_demo_alice", v); err != nil {
		w.t.Fatal(err)
	}
}

// A replaced key lost its cancellation and a delete was stopped after it wrote the marker. The command doctor hints
// cancels that key and deletes the endpoint, also with no creds file on this machine.
func TestEndpointDeleteStoppedCancelsALostEarlierKey(t *testing.T) {
	w := newAgainWorld(t)
	w.do("endpoint", "create", againAlice)
	old, creds1 := w.key(againAlice), w.keepCreds(againAlice)
	w.do("endpoint", "reissue", againAlice)
	cur, creds2 := w.key(againAlice), w.keepCreds(againAlice)
	if err := os.Rename(w.credsPath(againAlice), creds2+".moved"); err != nil {
		t.Fatal(err)
	}
	w.stopDelete()
	w.setRevocation(old, 0)
	if !w.accepts(creds1) || !w.accepts(creds2) {
		t.Fatal("both credentials must work before")
	}
	scriptScans(t, keyScan(false, old))
	_, by, _ := doctorJSON(t, func(args ...string) (string, string, int) { return w.a.run(args...) })
	c := by["keys"]
	if c.Fix == nil || *c.Fix != "mashctl endpoint delete "+againAlice {
		t.Fatalf("%+v", c)
	}
	args := strings.Fields(*c.Fix)[1:]

	r := w.run(append(args, "--dry-run")...)
	if r.code != 0 || !strings.HasPrefix(r.out, "Would cancel an earlier key of "+againAlice+" again") || !strings.Contains(r.out, "Would delete endpoint "+againAlice) {
		t.Fatalf("dry run: %d %q %q", r.code, r.out, r.errs)
	}
	calls := countRevokes(t)
	r = w.run(append(args, "--yes")...)
	if r.code != 0 || r.out != againEarlierLine+"Deleted endpoint "+againAlice+"\n" {
		t.Fatalf("%d %q %q", r.code, r.out, r.errs)
	}
	if len(*calls) != 2 || !slices.Equal((*calls)[0], []string{old}) || !slices.Equal((*calls)[1], []string{cur}) {
		t.Fatalf("calls %v, want %s, then %s", *calls, old, cur)
	}
	if w.accepts(creds1) || w.accepts(creds2) {
		t.Fatal("a credential is still accepted")
	}
	if _, _, err := w.adm.UserOf(w.ctx, againAddr(t, againAlice)); !errors.Is(err, admin.ErrNoRecord) {
		t.Fatalf("the endpoint is still there: %v", err)
	}
	if st, err := w.adm.RetireState(w.ctx, againAddr(t, againAlice)); err != nil || st != store.RetiredFinal {
		t.Fatalf("marker %q %v", st, err)
	}
}

// countRevokes records the keys of each revocation, which is made as before.
func countRevokes(t *testing.T) *[][]string {
	t.Helper()
	calls := new([][]string)
	revoke := revokeUsers
	revokeUsers = func(ctx context.Context, cfg config.Config, env func(string) string, n int, users []string, out io.Writer, at func(string) time.Time, check func(context.Context) error) (int, error) {
		*calls = append(*calls, slices.Clone(users))
		return revoke(ctx, cfg, env, n, users, out, at, check)
	}
	t.Cleanup(func() { revokeUsers = revoke })
	return calls
}

// The first delete of an endpoint that was reissued, whose replaced key lost its cancellation on a real server: that
// key is cancelled again, then the current one, and the endpoint is deleted.
func TestEndpointDeleteFirstCancelsALostEarlierKey(t *testing.T) {
	w := newAgainWorld(t)
	w.do("endpoint", "create", againAlice)
	old, creds1 := w.key(againAlice), w.keepCreds(againAlice)
	w.do("endpoint", "reissue", againAlice)
	cur, creds2 := w.key(againAlice), w.keepCreds(againAlice)
	w.setRevocation(old, 0)
	if !w.accepts(creds1) || !w.accepts(creds2) {
		t.Fatal("both credentials must work before")
	}
	calls := countRevokes(t)
	r := w.run("endpoint", "delete", againAlice, "--dry-run")
	if r.code != 0 || !strings.HasPrefix(r.out, "Would cancel an earlier key of "+againAlice+" again: a server still accepts it\nWould delete endpoint "+againAlice) {
		t.Fatalf("dry run: %d %q %q", r.code, r.out, r.errs)
	}
	var j map[string]any
	r = w.run("endpoint", "delete", againAlice, "--dry-run", "--json")
	if r.code != 0 || json.Unmarshal([]byte(r.out), &j) != nil || j["cancelled_again"] != 1.0 || j["dry_run"] != true {
		t.Fatalf("dry run: %d %q %q", r.code, r.out, r.errs)
	}
	if len(*calls) != 0 || !w.accepts(creds1) || !w.accepts(creds2) {
		t.Fatalf("the dry run changed something: %v", *calls)
	}
	r = w.run("endpoint", "delete", againAlice, "--yes")
	if r.code != 0 || !strings.HasPrefix(r.out, againEarlierLine+"Deleted endpoint "+againAlice+"\nKept ") {
		t.Fatalf("%d %q %q", r.code, r.out, r.errs)
	}
	if len(*calls) != 2 || !slices.Equal((*calls)[0], []string{old}) || !slices.Equal((*calls)[1], []string{cur}) {
		t.Fatalf("calls %v, want %s, then %s", *calls, old, cur)
	}
	if w.accepts(creds1) || w.accepts(creds2) {
		t.Fatal("a credential is still accepted")
	}
	if _, _, err := w.adm.UserOf(w.ctx, againAddr(t, againAlice)); !errors.Is(err, admin.ErrNoRecord) {
		t.Fatalf("the endpoint is still there: %v", err)
	}
}

// A first delete reads the servers' revocations only for an endpoint with earlier keys, and once. With all of them
// still cancelled it cancels the current key only and says nothing of the others.
func TestEndpointDeleteFirstNothingLost(t *testing.T) {
	for _, reissues := range []int{0, 1, 2} {
		t.Run(fmt.Sprintf("%d earlier keys", reissues), func(t *testing.T) {
			w := newAgainWorld(t)
			fakeRevoke(t, nil)
			w.do("endpoint", "create", againAlice)
			for range reissues {
				w.do("endpoint", "reissue", againAlice)
			}
			cur := w.key(againAlice)
			reads, calls := duringRead(t, func() {}), countRevokes(t)
			r := w.run("endpoint", "delete", againAlice, "--yes")
			if r.code != 0 || !strings.HasPrefix(r.out, "Deleted endpoint "+againAlice+"\nKept ") || strings.Contains(r.out, "again") || r.errs != "" {
				t.Fatalf("%d %q %q", r.code, r.out, r.errs)
			}
			if want := min(reissues, 1); *reads != want {
				t.Errorf("%d reads of the servers' revocations, want %d", *reads, want)
			}
			if len(*calls) != 1 || !slices.Equal((*calls)[0], []string{cur}) {
				t.Errorf("calls %v, want only %s", *calls, cur)
			}
		})
	}
}

// A server that does not answer the read stops a first delete before anything is changed.
func TestEndpointDeleteFirstServerDoesNotAnswer(t *testing.T) {
	silent := "refusing: server s2 did not answer the account record request, and only 1 of 2 servers answered the account lookup"
	w, _, calls := reissuedAlice(t)
	cur, before := w.key(againAlice), w.issuedRevisions()
	fakeRevocations(t, func(string) (apply.KeyRevocationTimes, error) { return apply.KeyRevocationTimes{}, errors.New(silent) })
	r := w.run("endpoint", "delete", againAlice, "--yes")
	want := "error: " + silent + ": nothing was changed hint: mashctl endpoint delete " + againAlice
	if r.code != 1 || r.out != "" || flat(r.errs) != want || len(*calls) != 0 {
		t.Fatalf("%d %q %q %v, want %q", r.code, r.out, r.errs, *calls, want)
	}
	if w.key(againAlice) != cur || !maps.Equal(before, w.issuedRevisions()) {
		t.Fatal("a record changed")
	}
	if st, err := w.adm.RetireState(w.ctx, againAddr(t, againAlice)); err != nil || st != "" {
		t.Fatalf("marker %q %v", st, err)
	}
	if _, err := os.Stat(w.credsPath(againAlice)); err != nil {
		t.Fatalf("creds file moved: %v", err)
	}
}

// What a refused first delete says once it has cancelled an earlier key again: that this is all it changed, and that
// the current key is still valid, unless a server may have cancelled it.
func TestEndpointDeleteFirstRefusals(t *testing.T) {
	short := &apply.ConfirmError{Confirmed: 1, Listed: 2, Msg: "revoke: not confirmed"}
	const hint = " hint: mashctl endpoint delete " + againAlice
	for name, tc := range map[string]struct {
		earlier, current, servers error // the answers to the two revocations and to the check between them
		want                      string
	}{
		"earlier key, one server short": {earlier: short,
			want: "error: an earlier key of acme.demo.alice is not cancelled yet: 1 of 2 servers did not confirm it" + hint},
		"server set short": {servers: errors.New("only 1 of 2 servers answered"),
			want: "error: only 1 of 2 servers answered; only an earlier key was cancelled; the current key is still valid"},
		"policy apply runs at the current key": {current: ctlkeys.ErrApplyRunning,
			want: "error: acme.demo.alice was not deleted: " + ctlkeys.ErrApplyRunning.Error() + "; only an earlier key was cancelled" + hint},
		"current key, one server short": {current: short,
			want: "error: acme.demo.alice was not deleted: 1 of 2 servers did not confirm its key was cancelled" + hint},
		"current key, no answer": {current: errors.New("revoke: no answer (nothing was changed)"),
			want: "; only an earlier key was cancelled; the current key is still valid"},
		"current key, nothing pushed": {current: errors.New("revoke: no answer (nothing was pushed)"),
			want: "; only an earlier key was cancelled; the current key is still valid"},
	} {
		t.Run(name, func(t *testing.T) {
			w, old, _ := reissuedAlice(t)
			cur := w.key(againAlice)
			fakeRevocations(t, lostOnly(old))
			prev, prevSet := revokeUsers, checkServerSet
			t.Cleanup(func() { revokeUsers, checkServerSet = prev, prevSet })
			revokeUsers = func(_ context.Context, _ config.Config, _ func(string) string, _ int, users []string, _ io.Writer, _ func(string) time.Time, _ func(context.Context) error) (int, error) {
				if slices.Equal(users, []string{old}) {
					return 1, tc.earlier
				}
				return 1, tc.current
			}
			checkServerSet = func(context.Context, config.Config, func(string) string, int) error { return tc.servers }
			r := w.run("endpoint", "delete", againAlice, "--yes")
			t.Logf("\n%s", r.errs)
			e := flat(r.errs)
			if r.code != 1 || r.out != "" || !strings.HasSuffix(e, tc.want) {
				t.Fatalf("%d %q %q, want %q", r.code, r.out, e, tc.want)
			}
			if tc.earlier == nil && (regexp.MustCompile("nothing was (changed|revoked|pushed)").MatchString(e) || strings.Contains(e, "the key is still valid")) {
				t.Errorf("not true: %q", e)
			}
			if w.key(againAlice) != cur {
				t.Error("the directory record changed")
			}
		})
	}
}

// A current key with a credential dated in the future refuses the delete before an earlier key is cancelled again.
func TestEndpointDeleteFutureCurrentKeyCancelsNothing(t *testing.T) {
	w, old, calls := reissuedAlice(t)
	cur := w.key(againAlice)
	fakeRevocations(t, lostOnly(old))
	rec, found, err := w.adm.IssuedByKey(w.ctx, cur)
	if err != nil || !found {
		t.Fatal(found, err)
	}
	rec.IssuedAt = time.Now().Add(48 * time.Hour).UTC().Format(time.RFC3339)
	raw, err := json.Marshal(rec)
	if err != nil {
		t.Fatal(err)
	}
	w.put(cur, raw)
	r := w.run("endpoint", "delete", againAlice, "--yes")
	if r.code != 1 || r.out != "" || !strings.Contains(flat(r.errs), "in the future") || strings.Contains(flat(r.errs), "was cancelled") {
		t.Errorf("%d %q %q", r.code, r.out, r.errs)
	}
	if len(*calls) != 0 || w.key(againAlice) != cur {
		t.Errorf("changed: %v", *calls)
	}
}

// What a refused delete says of an endpoint whose delete was stopped: which of its keys, and what this run did.
func TestEndpointDeleteStoppedRefusals(t *testing.T) {
	short := &apply.ConfirmError{Confirmed: 1, Listed: 2, Msg: "revoke: not confirmed"}
	other := errors.New("revoke: no answer (nothing was changed)")
	const hint = " hint: mashctl endpoint delete " + againAlice
	for name, tc := range map[string]struct {
		earlier, current error // the answers to the two revocations
		want             string
	}{
		"earlier key, one server short": {earlier: short,
			want: "error: an earlier key of acme.demo.alice is not cancelled yet: 1 of 2 servers did not confirm it" + hint},
		"policy apply runs at the current key": {current: ctlkeys.ErrApplyRunning,
			want: "error: acme.demo.alice was not deleted: " + ctlkeys.ErrApplyRunning.Error() + "; only an earlier key was cancelled" + hint},
		"current key, one server short": {current: short,
			want: "error: acme.demo.alice was not deleted: 1 of 2 servers did not confirm its key was cancelled" + hint},
		"current key, another failure": {current: other, want: "only an earlier key was cancelled"},
	} {
		t.Run(name, func(t *testing.T) {
			w, old, _ := reissuedAlice(t)
			cur := w.key(againAlice)
			w.stopDelete()
			fakeRevocations(t, lostOnly(old))
			prev := revokeUsers
			t.Cleanup(func() { revokeUsers = prev })
			revokeUsers = func(_ context.Context, _ config.Config, _ func(string) string, _ int, users []string, _ io.Writer, _ func(string) time.Time, _ func(context.Context) error) (int, error) {
				if slices.Equal(users, []string{old}) {
					return 1, tc.earlier
				}
				return 1, tc.current
			}
			r := w.run("endpoint", "delete", againAlice, "--yes")
			t.Logf("\n%s", r.errs)
			e := flat(r.errs)
			if r.code != 1 || r.out != "" || e != tc.want && (tc.current != other || !strings.Contains(e, tc.want)) {
				t.Fatalf("%d %q %q, want %q", r.code, r.out, e, tc.want)
			}
			if strings.Contains(e, "nothing was changed") || strings.Contains(e, "nothing was revoked") || strings.Contains(e, "still valid") {
				t.Errorf("not true: %q", e)
			}
			if w.key(againAlice) != cur {
				t.Error("the directory record changed")
			}
		})
	}
}

// giveToBob writes the issue record of key as bob's, as an endpoint that uses the key now has it.
func (w againWorld) giveToBob(key string) {
	w.t.Helper()
	bob := againAddr(w.t, againBob)
	raw, err := json.Marshal(store.Issued{PublicKey: key, Address: bob.Flat(), Owner: bob.Owner, Kind: store.IssuedEndpoint,
		Tags: []string{}, IssuedAt: time.Now().UTC().Format(time.RFC3339)})
	if err != nil {
		w.t.Fatal(err)
	}
	w.put(key, raw)
}

func (w againWorld) markedRevoked(key string) bool {
	w.t.Helper()
	rec, found, err := w.adm.IssuedByKey(w.ctx, key)
	if err != nil || !found {
		w.t.Fatal(found, err)
	}
	return rec.RevokedAt != ""
}

// duringRead runs f when delete reads the revocations: after it listed the earlier keys and before it takes the lock.
func duringRead(t *testing.T, f func()) (reads *int) {
	t.Helper()
	reads = new(int)
	read := keysRevokedAt
	keysRevokedAt = func(ctx context.Context, cfg config.Config, env func(string) string, n int, pubs []string) (map[string]apply.KeyRevocationTimes, error) {
		*reads++
		f()
		return read(ctx, cfg, env, n, pubs)
	}
	t.Cleanup(func() { keysRevokedAt = read })
	return reads
}

// A key given to another endpoint after delete listed the lost keys is neither revoked nor marked; the others are.
func TestEndpointDeleteAgainKeyGivenAwayBeforeTheLock(t *testing.T) {
	t.Run("one of two", func(t *testing.T) {
		w, old, calls := reissuedAlice(t)
		cur := w.key(againAlice)
		w.do("endpoint", "delete", againAlice, "--yes")
		// the marker names this key, so it is an earlier key without the mark too
		alice := againAddr(t, againAlice)
		raw, err := json.Marshal(store.Issued{PublicKey: cur, Address: alice.Flat(), Owner: alice.Owner, Kind: store.IssuedEndpoint,
			Tags: []string{}, IssuedAt: time.Now().UTC().Format(time.RFC3339)})
		if err != nil {
			t.Fatal(err)
		}
		w.put(cur, raw)
		fakeRevocations(t, lostOnly(old, cur))
		reads := duringRead(t, func() { w.giveToBob(old) })
		*calls = nil
		r := w.run("endpoint", "delete", againAlice)
		if r.code != 0 || r.out != againLine || len(*calls) != 1 || !slices.Equal((*calls)[0].users, []string{cur}) {
			t.Fatalf("%d %q %q %v, want only %s", r.code, r.out, r.errs, *calls, cur)
		}
		if w.markedRevoked(old) || !w.markedRevoked(cur) {
			t.Fatalf("marked: given away %v, own %v", w.markedRevoked(old), w.markedRevoked(cur))
		}
		if *reads != 1 {
			t.Fatalf("%d reads of the servers' revocations", *reads)
		}
	})
	for _, withCreds := range []bool{false, true} {
		t.Run(map[bool]string{false: "the only one", true: "the only one, with a creds file"}[withCreds], func(t *testing.T) {
			w, key, creds, calls := deletedAlice(t)
			args := []string{"endpoint", "delete", againAlice}
			if withCreds {
				w.restoreCreds(creds)
				args = append(args, "--yes")
			}
			fakeRevocations(t, lostOnly(key))
			duringRead(t, func() { w.giveToBob(key) })
			r := w.run(args...)
			if len(*calls) != 0 || w.markedRevoked(key) || strings.Contains(r.out, "again") {
				t.Fatalf("%d %q %q %v", r.code, r.out, r.errs, *calls)
			}
			if withCreds {
				if r.code != 0 || !strings.HasPrefix(r.out, "Deleted endpoint "+againAlice+"\n") {
					t.Fatalf("%d %q %q", r.code, r.out, r.errs)
				}
			} else if r.code != 1 || r.out != "" || !strings.Contains(r.errs, "no endpoint "+againAlice) {
				t.Fatalf("%d %q %q", r.code, r.out, r.errs)
			}
		})
	}
}

// When the earlier keys cannot be listed again under the lock, delete refuses and changes nothing.
func TestEndpointDeleteAgainSecondListFails(t *testing.T) {
	w, key, creds, calls := deletedAlice(t)
	w.restoreCreds(creds)
	fakeRevocations(t, lostOnly(key))
	lists := 0
	list := retireEarlierKeys
	retireEarlierKeys = func(ctx context.Context, adm *admin.Admin, addr sap.Address, m *store.Retired) (map[string]time.Time, []error, error) {
		if lists++; lists == 2 {
			return nil, nil, errors.New("issue record bucket: no answer")
		}
		return list(ctx, adm, addr, m)
	}
	t.Cleanup(func() { retireEarlierKeys = list })
	before := w.issuedRevisions()
	r := w.run("endpoint", "delete", againAlice, "--yes")
	want := "error: issue record bucket: no answer: nothing was changed hint: mashctl endpoint delete " + againAlice
	if r.code != 1 || r.out != "" || flat(r.errs) != want || len(*calls) != 0 {
		t.Fatalf("%d %q %q %v, want %q", r.code, r.out, r.errs, *calls, want)
	}
	if !maps.Equal(before, w.issuedRevisions()) {
		t.Fatal("the issue record changed")
	}
	if _, err := os.Stat(w.credsPath(againAlice)); err != nil {
		t.Fatalf("creds file moved: %v", err)
	}
}

// An endpoint that fills the issue record does not stop a delete: the keys that the list would have named are not looked
// at, so delete does not end as a success, and run again with more time it finds them. The key in the marker is still
// looked at by itself.
func TestEndpointDeleteWhenTheListTakesTooLong(t *testing.T) {
	const (
		line  = "not every earlier key of acme.demo.alice could be checked in time; an old credential may still work"
		again = " hint: MASH_ADMIN_TIMEOUT=5m0s mashctl endpoint delete acme.demo.alice"
	)
	slow := func(t *testing.T) {
		t.Cleanup(func() { issueShare = adminShare })
		issueShare = func(context.Context) time.Duration { return 0 }
	}
	t.Run("endpoint", func(t *testing.T) {
		w := newAgainWorld(t)
		w.do("endpoint", "create", againAlice)
		key := w.key(againAlice)
		slow(t)
		r := w.run("endpoint", "delete", againAlice, "--yes")
		if r.code != 1 || r.out != "" || flat(r.errs) != "error: acme.demo.alice is deleted, but "+line+again || !w.markedRevoked(key) {
			t.Fatalf("%d %q %q", r.code, r.out, r.errs)
		}
		r = w.run("endpoint", "delete", againAlice, "--yes") // it still cannot say that nothing is left
		if r.code != 1 || flat(r.errs) != "error: acme.demo.alice is deleted, but "+line+again && flat(r.errs) != "error: no endpoint acme.demo.alice, but "+line+again {
			t.Fatalf("again: %d %q %q", r.code, r.out, r.errs)
		}
	})
	t.Run("an earlier key", func(t *testing.T) {
		for _, json := range []bool{false, true} {
			w := newAgainWorld(t)
			w.do("endpoint", "create", againAlice)
			key, creds := w.key(againAlice), w.keepCreds(againAlice)
			w.do("endpoint", "reissue", againAlice)
			w.setRevocation(key, 0) // another administrator's change undid it
			slow(t)
			args := []string{"endpoint", "delete", againAlice, "--yes"}
			if json {
				args = append(args, "--json")
			}
			if r := w.run(args...); r.code != 1 || !strings.Contains(flat(r.out+r.errs), line) || strings.Contains(r.out, `"deleted":true`) || strings.Contains(r.out, `"deleted": true`) {
				t.Fatalf("%d %q %q", r.code, r.out, r.errs)
			}
			if !w.accepts(creds) {
				t.Fatal("the test needs an earlier key that still works")
			}
			issueShare = adminShare
			if r := w.run(args...); r.code != 0 || w.accepts(creds) {
				t.Fatalf("with more time: %d %q %q, accepted %v", r.code, r.out, r.errs, w.accepts(creds))
			}
		}
	})
	t.Run("reissue and dry run", func(t *testing.T) {
		w := newAgainWorld(t)
		w.do("endpoint", "create", againAlice)
		slow(t)
		for _, args := range [][]string{{"endpoint", "reissue", againAlice}, {"endpoint", "delete", againAlice, "--dry-run"}} {
			if r := w.run(args...); r.code != 0 || strings.Count(flat(r.errs), "warning: "+line) != 1 {
				t.Fatalf("%v: %d %q %q", args, r.code, r.out, r.errs)
			}
		}
	})
	t.Run("deleted", func(t *testing.T) {
		w, key, _, calls := deletedAlice(t)
		fakeRevocations(t, lostOnly(key))
		slow(t)
		r := w.run("endpoint", "delete", againAlice)
		if r.code != 1 || !strings.Contains(flat(r.errs), line) || len(*calls) != 1 || !slices.Equal((*calls)[0].users, []string{key}) {
			t.Fatalf("%d %q %q %v", r.code, r.out, r.errs, *calls)
		}
	})
	t.Run("key of another address", func(t *testing.T) {
		w, key, _, calls := deletedAlice(t)
		fakeRevocations(t, lostOnly(key))
		w.giveToBob(key)
		slow(t)
		if r := w.run("endpoint", "delete", againAlice); r.code != 1 || len(*calls) != 0 {
			t.Fatalf("%d %q %q %v", r.code, r.out, r.errs, *calls)
		}
	})
}

const damagedLine = "warning: not every earlier key of acme.demo.alice could be checked: issue record "

// A deleted endpoint's key that the issue record now gives to another address is that endpoint's, and delete run again
// leaves it alone.
func TestEndpointDeleteAgainLeavesAKeyOfAnotherAddress(t *testing.T) {
	w := newAgainWorld(t)
	w.do("endpoint", "create", againAlice)
	key, creds := w.key(againAlice), w.keepCreds(againAlice)
	w.do("endpoint", "delete", againAlice, "--yes")
	w.setRevocation(key, 0)
	w.do("endpoint", "create", againBob)
	w.giveToBob(key)
	r := w.run("endpoint", "delete", againAlice, "--yes")
	if r.code != 1 || r.out != "" || !strings.Contains(r.errs, "no endpoint "+againAlice) {
		t.Fatalf("%d %q %q", r.code, r.out, r.errs)
	}
	if !w.accepts(creds) {
		t.Fatal("the other endpoint's key was cancelled")
	}
}

// revokedKey puts a new key of alice into the issue record, one revision for each issue time, none with max_issued_at.
// A zero time stands for a revision that cannot be read.
func (w againWorld) revokedKey(revoked time.Time, issued ...time.Time) string {
	w.t.Helper()
	kp, err := nkeys.CreateUser()
	if err != nil {
		w.t.Fatal(err)
	}
	key, err := kp.PublicKey()
	if err != nil {
		w.t.Fatal(err)
	}
	addr := againAddr(w.t, againAlice)
	for _, at := range issued {
		if at.IsZero() {
			w.damage(key)
			continue
		}
		raw, err := json.Marshal(store.Issued{PublicKey: key, Address: addr.Flat(), Owner: addr.Owner, Kind: store.IssuedEndpoint,
			Tags: []string{}, IssuedAt: at.UTC().Format(time.RFC3339), RevokedAt: revoked.UTC().Format(time.RFC3339)})
		if err != nil {
			w.t.Fatal(err)
		}
		w.put(key, raw)
	}
	return key
}

// Without max_issued_at an older revision can hold the newest issue time, and a revocation before it does not count.
func TestEndpointReissueCancelsAKeyWhoseOlderRevisionIsNewerAndLost(t *testing.T) {
	w := newAgainWorld(t)
	calls := fakeRevoke(t, nil)
	w.do("endpoint", "create", againAlice)
	cur, now := w.key(againAlice), time.Now()
	old := w.revokedKey(now.Add(-30*time.Minute), now.Add(-time.Hour), now.Add(-3*time.Hour))
	fakeRevocations(t, func(p string) (apply.KeyRevocationTimes, error) {
		if p == old {
			return revokedEverywhereAt(now.Add(-2 * time.Hour))
		}
		return revokedEverywhereAt(now.Add(time.Hour))
	})
	*calls = nil
	r := w.run("endpoint", "reissue", againAlice)
	if r.code != 0 || !strings.Contains(r.out, reissueAgainLine) || len(*calls) != 1 || !slices.Equal((*calls)[0].users, []string{cur, old}) {
		t.Fatalf("%d %q %q %v", r.code, r.out, r.errs, *calls)
	}
}

// When the older revisions cannot be read, the revocation has to reach the time the key was revoked.
func TestEndpointCancelBoundWithAnUnreadableHistory(t *testing.T) {
	w := newAgainWorld(t)
	w.do("endpoint", "create", againAlice)
	now := time.Now().Truncate(time.Second)
	revoked := now.Add(-time.Hour)
	old := w.revokedKey(revoked, time.Time{}, now.Add(-3*time.Hour))
	keys, damaged, err := earlierKeys(w.ctx, w.adm, againAddr(t, againAlice), nil)
	if err != nil || len(damaged) != 0 || !keys[old].Equal(revoked) {
		t.Fatalf("%v %v %v, want %v", keys, damaged, err, revoked)
	}
}

// A damaged entry of another endpoint hides no earlier key: a lost one is cancelled again, with one warning.
func TestEndpointDamagedRecordAndALostEarlierKey(t *testing.T) {
	for _, verb := range []string{"reissue", "delete again"} {
		t.Run(verb, func(t *testing.T) {
			w, old, calls := reissuedAlice(t)
			w.do("endpoint", "create", againBob)
			cur := w.key(againAlice)
			args, users := []string{"endpoint", "reissue", againAlice}, []string{cur, old}
			if verb == "delete again" {
				w.do("endpoint", "delete", againAlice, "--yes")
				args, users = []string{"endpoint", "delete", againAlice}, []string{old}
			}
			w.damage(w.key(againBob))
			fakeRevocations(t, lostOnly(old))
			*calls = nil
			r := w.run(args...)
			if r.code != 0 || !strings.Contains(r.out, "again: a server still accepted it") || strings.Count(r.errs, "warning:") != 1 || !strings.Contains(r.errs, damagedLine) {
				t.Fatalf("%d %q %q", r.code, r.out, r.errs)
			}
			if len(*calls) != 1 || !slices.Equal((*calls)[0].users, users) {
				t.Fatalf("calls %v, want %v", *calls, users)
			}
		})
	}
}

// An interrupted removal is finished although an entry of another endpoint is damaged.
func TestEndpointDeleteFinishesWithADamagedRecord(t *testing.T) {
	w := newAgainWorld(t)
	calls := fakeRevoke(t, nil)
	w.do("endpoint", "create", againAlice)
	w.do("endpoint", "create", againBob)
	prev := deprovisionIfUser
	t.Cleanup(func() { deprovisionIfUser = prev })
	deprovisionIfUser = func(a *admin.Admin, ctx context.Context, addr sap.Address, user string) error {
		if err := prev(a, ctx, addr, user); err != nil {
			return err
		}
		return errors.New("stopped after the record was gone")
	}
	if r := w.run("endpoint", "delete", againAlice, "--yes"); r.code != 1 {
		t.Fatalf("%d %q %q", r.code, r.out, r.errs)
	}
	deprovisionIfUser = prev
	w.damage(w.key(againBob))
	*calls = nil
	r := w.run("endpoint", "delete", againAlice, "--yes")
	if r.code != 0 || !strings.HasPrefix(r.out, "Deleted endpoint "+againAlice+"\n") || !strings.Contains(r.errs, damagedLine) || len(*calls) != 0 {
		t.Fatalf("%d %q %q %v", r.code, r.out, r.errs, *calls)
	}
	if _, err := os.Stat(w.credsPath(againAlice)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("creds file left: %v", err)
	}
}

// The damaged entry is the deleted endpoint's own key and a server lost its cancellation: nothing can show that a new
// one would cover it, so delete refuses and revokes nothing.
func TestEndpointDeleteAgainDamagedOwnRecordRefuses(t *testing.T) {
	w, key, creds, calls := deletedAlice(t)
	w.restoreCreds(creds)
	w.damage(key)
	fakeRevocations(t, onOneServerOnly)
	r := w.run("endpoint", "delete", againAlice, "--yes")
	if r.code != 1 || r.out != "" || !strings.Contains(r.errs, damagedLine) || !strings.Contains(flat(r.errs), "its issue record could not be read") || len(*calls) != 0 {
		t.Fatalf("%d %q %q %v", r.code, r.out, r.errs, *calls)
	}
	if _, err := os.Stat(w.credsPath(againAlice)); err != nil {
		t.Fatalf("creds file moved: %v", err)
	}
}

// A run that only cancels keys asked for no confirmation: a creds file that appears meanwhile stays.
func TestEndpointDeleteAgainLeavesACredsFileThatAppeared(t *testing.T) {
	w, _, creds, calls := deletedAlice(t)
	fakeRevocations(t, onOneServerOnly)
	revoke := revokeUsers
	revokeUsers = func(ctx context.Context, cfg config.Config, env func(string) string, n int, users []string, out io.Writer, at func(string) time.Time, check func(context.Context) error) (int, error) {
		w.restoreCreds(creds)
		return revoke(ctx, cfg, env, n, users, out, at, check)
	}
	t.Cleanup(func() { revokeUsers = revoke })
	r := w.run("endpoint", "delete", againAlice)
	if r.code != 0 || r.out != againLine || len(*calls) != 1 {
		t.Fatalf("%d %q %q %v", r.code, r.out, r.errs, *calls)
	}
	if _, err := os.Stat(w.credsPath(againAlice)); err != nil {
		t.Fatalf("creds file moved: %v", err)
	}
}
