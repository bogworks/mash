package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/jwt/v2"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nkeys"

	"github.com/bogworks/mash/internal/admin"
	"github.com/bogworks/mash/internal/apply"
	"github.com/bogworks/mash/internal/cliframe"
	"github.com/bogworks/mash/internal/config"
	"github.com/bogworks/mash/internal/ctlkeys"
	"github.com/bogworks/mash/internal/sap"
	"github.com/bogworks/mash/internal/store"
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

const againLine = "Cancelled the key of acme.demo.alice again: a server still accepted it\n"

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
	r = w.run("endpoint", "delete", againAlice, "--yes")
	if r.code != 1 || r.out != "" || !strings.Contains(r.errs, "no endpoint "+againAlice) || len(*calls) != 0 {
		t.Fatalf("%d %q %q %v", r.code, r.out, r.errs, *calls)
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
	addr := againAddr(t, againAlice)
	if err := w.adm.RecordIssuedChecked(w.ctx, store.Issued{PublicKey: staged, Address: addr.Flat(), Owner: addr.Owner,
		Kind: store.IssuedEndpoint, Tags: []string{}, IssuedAt: time.Now().UTC().Format(time.RFC3339)}); err != nil {
		t.Fatal(err)
	}
	fakeRevocations(t, func(p string) (apply.KeyRevocationTimes, error) {
		if p == staged {
			return apply.KeyRevocationTimes{}, nil
		}
		return onOneServerOnly(p)
	})
	*calls = nil
	r := w.run("endpoint", "reissue", againAlice)
	if r.code != 0 || len(*calls) != 1 || !slices.Equal((*calls)[0].users, []string{cur}) || w.key(againAlice) != staged {
		t.Fatalf("%d %q %q %v", r.code, r.out, r.errs, *calls)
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
	kv, err := w.js.KeyValue(w.ctx, store.IssuedBucket)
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
	kv, err := w.js.KeyValue(w.ctx, store.IssuedBucket)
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
	bob := againAddr(t, againBob)
	raw, err := json.Marshal(store.Issued{PublicKey: key, Address: bob.Flat(), Owner: bob.Owner, Kind: store.IssuedEndpoint,
		Tags: []string{}, IssuedAt: time.Now().UTC().Format(time.RFC3339)})
	if err != nil {
		t.Fatal(err)
	}
	w.put(key, raw)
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
	revokeUsers = func(ctx context.Context, cfg config.Config, env func(string) string, n int, users []string, out io.Writer, now func() time.Time, check func(context.Context) error) (int, error) {
		w.restoreCreds(creds)
		return revoke(ctx, cfg, env, n, users, out, now, check)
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
