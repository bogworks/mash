//go:build policy

package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/nats-io/nkeys"

	"github.com/bogworks/mash/internal/admin"
	"github.com/bogworks/mash/internal/apply"
	"github.com/bogworks/mash/internal/config"
	"github.com/bogworks/mash/internal/ctlkeys"
	"github.com/bogworks/mash/internal/enroll"
	"github.com/bogworks/mash/internal/policy/engine"
	"github.com/bogworks/mash/internal/policyapply"
	"github.com/bogworks/mash/internal/sap"
	"github.com/bogworks/mash/internal/store"
)

// fakeReissueEngine stands in for the account write of a reissue: it calls the rotation the way the engine does, with
// the scoped key of the key store, records what the write was asked, and writes nothing to any server.
type fakeReissueEngine struct {
	ks       *ctlkeys.Authority
	pre      error // returned before the rotation runs (the engine's own refusals)
	writeErr error // returned by the write
	afterErr error // a failure of the write after the record, with nothing pushed
	done     bool  // the write finds the old key revoked already: nothing is pushed
	calls    []string
	gens     []uint64
	users    []string
	writes   [][]string // the keys of each write
	ats      []time.Time
	loaded   []nkeys.KeyPair
	closed   int
	putBack  int    // the revocations each write puts back
	reading  func() // the engine's reads, after which a write calls record
}

func (f *fakeReissueEngine) ReissueEndpoint(ctx context.Context, addr string, gen uint64,
	run func(context.Context, func(context.Context) (nkeys.KeyPair, error), engine.ReissueWriteFunc) error) (engine.ReissueEndpointResult, error) {
	f.calls, f.gens = append(f.calls, addr), append(f.gens, gen)
	if f.pre != nil {
		return engine.ReissueEndpointResult{}, f.pre
	}
	scoped := func(context.Context) (nkeys.KeyPair, error) {
		kp, err := f.ks.EndpointKey(addr, false)
		if err == nil {
			f.loaded = append(f.loaded, kp)
		}
		return kp, err
	}
	write := func(ctx context.Context, users []string, at time.Time, record func(context.Context) error) (engine.ReissueWritten, error) {
		f.users, f.ats, f.writes = append(f.users, users...), append(f.ats, at), append(f.writes, users)
		// A failure of the push or after it comes after the record; any other write error is a check before it.
		var partial *policyapply.PartialWriteError
		var ledger *engine.LedgerUpdateError
		var pushErr *engine.PushError
		if f.writeErr != nil && !errors.As(f.writeErr, &partial) && !errors.As(f.writeErr, &ledger) && !errors.As(f.writeErr, &pushErr) {
			return engine.ReissueWritten{}, f.writeErr
		}
		if !f.done { // as the engine does: the record is written last before a push
			if f.reading != nil {
				f.reading()
			}
			if err := record(ctx); err != nil {
				if errors.Is(err, admin.ErrLockLost) { // worded as the engine does
					err = fmt.Errorf("%w (nothing was pushed)", err)
				}
				return engine.ReissueWritten{}, err
			}
		}
		if f.writeErr != nil {
			return engine.ReissueWritten{}, f.writeErr
		}
		if f.afterErr != nil {
			return engine.ReissueWritten{}, f.afterErr
		}
		return engine.ReissueWritten{Proved: 2, Servers: 2, Done: f.done, ByApplied: []string{"nats-2"}, ByStored: []string{"nats-10"}, PutBack: f.putBack}, nil
	}
	return engine.ReissueEndpointResult{}, run(ctx, scoped, write)
}

func (f *fakeReissueEngine) Close() { f.closed++ }

// fakeReissue replaces the engine of a reissue; without withKey it removes the operator key newShowEnv put into the
// store. revokeUsers is faked too: under a policy it must not be called.
func fakeReissue(t *testing.T, s *showEnv, withKey bool) (*fakeReissueEngine, *[]revokeCall) {
	t.Helper()
	if !withKey {
		if err := os.Remove(filepath.Join(s.env["MASH_KEYS_DIR"], "operator.nk")); err != nil {
			t.Fatal(err)
		}
	}
	calls := fakeRevoke(t, nil)
	f := &fakeReissueEngine{ks: s.keys()}
	prev := policyReissueConnect
	policyReissueConnect = func(context.Context, config.Config) (reissueEngine, error) { return f, nil }
	t.Cleanup(func() { policyReissueConnect = prev })
	return f, calls
}

// createUnderPolicy creates name under generation 3 with a key of the test's own (a join file), and returns the
// directory dir for further files, the key pair of the endpoint and its address.
func createUnderPolicy(t *testing.T, s *showEnv, name string) (dir, oldPub string) {
	t.Helper()
	useFakeCreate(t, s)
	dir = t.TempDir()
	pub, file, _ := epKey(t, dir, "old")
	if _, se, code := s.run("endpoint", "create", ad(name).String(), "--out", filepath.Join(dir, "old.join"), "--public-key", file); code != 0 {
		t.Fatalf("create: %q", se)
	}
	return dir, pub
}

// errNoScoped is the engine's refusal of an endpoint that is not in the list set in force.
var errNoScoped error = &engine.NotUnderPolicyError{Sender: "o.g.ref"}

func absent(t *testing.T, paths ...string) {
	t.Helper()
	for _, p := range paths {
		if _, err := os.Lstat(p); err == nil {
			t.Errorf("%s exists", p)
		}
	}
}

func TestReissueUnderPolicyWithoutOperatorKeyStops(t *testing.T) {
	for _, mode := range []string{"installed here", "join file"} {
		t.Run(mode, func(t *testing.T) {
			s := newShowEnv(t, true)
			s.state(3, 0, policyapply.StateApplied)
			s.seed(ad("nokey"))
			fake, calls := fakeReissue(t, s, false)
			creds := s.creds(ad("nokey"))
			before, _ := os.ReadFile(creds)
			recs := s.records()
			args := []string{"endpoint", "reissue", "o.g.nokey"}
			join := filepath.Join(t.TempDir(), "n.join")
			target := creds
			if mode == "join file" {
				_, file, _ := epKey(t, t.TempDir(), "n")
				args = append(args, "--out", join, "--public-key", file)
				target = join
			}
			out, se, code := s.run(args...)
			dir := s.env["MASH_KEYS_DIR"]
			want := strings.Replace(operatorStop, "create needs", "reissue needs", 1)
			want = strings.Replace(want, "no operator key in %s", "no operator key in "+dir, 1)
			if len(dir) > 59 {
				want = strings.Replace(strings.Replace(operatorStop, "create needs", "reissue needs", 1), "no operator key in %s", "no operator key in\n  "+dir, 1)
			}
			if code != 1 || out != "" || se != want {
				t.Fatalf("exit %d, stdout %q, stderr:\n%q\nwant:\n%q", code, out, se, want)
			}
			if len(fake.calls) != 0 || len(*calls) != 0 {
				t.Errorf("something was called: engine %v, revoke %v", fake.calls, *calls)
			}
			absent(t, target+".pending", creds+".pending", join)
			if after, _ := os.ReadFile(creds); string(after) != string(before) {
				t.Error("the creds file changed")
			}
			if got := s.records(); strings.Join(got, ",") != strings.Join(recs, ",") {
				t.Errorf("records %v, were %v", got, recs)
			}
		})
	}
}

func TestReissueUnderPolicyDryRunNeedsNoKey(t *testing.T) {
	s := newShowEnv(t, true)
	s.state(3, 0, policyapply.StateApplied)
	s.seed(ad("dry"))
	fake, calls := fakeReissue(t, s, false)
	out, se, code := s.run("endpoint", "reissue", "o.g.dry", "--dry-run")
	if code != 0 || out != "Would reissue credentials for o.g.dry\nMail o.g.dry sent that is not read yet would be refused.\nLet the receivers read it first.\n" {
		t.Fatalf("exit %d, stdout %q, stderr %q", code, out, se)
	}
	if len(fake.calls) != 0 || len(*calls) != 0 {
		t.Errorf("something was called: engine %v, revoke %v", fake.calls, *calls)
	}
	absent(t, s.creds(ad("dry"))+".pending")
}

// noAccountRead makes every read of the account fail, as it does without the operator key.
func noAccountRead(t *testing.T) {
	t.Helper()
	prevKey, prevKeys, prevSign, prevSet := keyRevokedAt, keysRevokedAt, signingRevokedAt, checkServerSet
	t.Cleanup(func() {
		keyRevokedAt, keysRevokedAt, signingRevokedAt, checkServerSet = prevKey, prevKeys, prevSign, prevSet
	})
	keyRevokedAt = func(context.Context, config.Config, func(string) string, int, string, revRead) (apply.KeyRevocationTimes, error) {
		return apply.KeyRevocationTimes{}, ctlkeys.ErrNoOperatorKey
	}
	keysRevokedAt = func(context.Context, config.Config, func(string) string, int, []string) (map[string]apply.KeyRevocationTimes, error) {
		return nil, ctlkeys.ErrNoOperatorKey
	}
	signingRevokedAt = func(context.Context, config.Config, func(string) string, int, string, []string) (map[string]apply.KeyRevocationTimes, error) {
		return nil, ctlkeys.ErrNoOperatorKey
	}
	checkServerSet = func(context.Context, config.Config, func(string) string, int) error { return ctlkeys.ErrNoOperatorKey }
}

// Without the operator key a dry run cannot read the account: it says so, for a key made here, a staged key and a
// supplied one, and the real run stops with what the key is needed for.
func TestReissueUnderPolicyDryRunWithoutKeySaysWhatWasNotChecked(t *testing.T) {
	s := newShowEnv(t, true)
	s.state(3, 0, policyapply.StateApplied)
	s.seed(ad("unread"))
	fakeReissue(t, s, false)
	noAccountRead(t)
	a := ad("unread").String()
	dir := t.TempDir()
	_, file, _ := epKey(t, dir, "new")
	for _, mode := range []string{"new key", "staged key", "public key"} {
		args := []string{"endpoint", "reissue", a}
		switch mode {
		case "staged key":
			if _, seed, _, err := epStageKey(s.creds(ad("unread")) + ".pending"); err != nil {
				t.Fatal(err)
			} else {
				clear(seed)
			}
		case "public key":
			args = append(args, "--out", filepath.Join(dir, "new.join"), "--public-key", file)
		}
		out, se, code := s.run(append(args, "--dry-run")...)
		if code != 0 || !strings.HasPrefix(out, "Would reissue credentials for "+a) || !strings.Contains(flat(se), "warning: the servers and the keys of "+a+" were not checked") {
			t.Errorf("%s: exit %d, stdout %q, stderr %q", mode, code, out, se)
		}
		if out, se, code := s.run(args...); code != 1 || out != "" || !strings.Contains(flat(se), "reissue needs the operator key") {
			t.Errorf("%s, real: exit %d, stdout %q, stderr %q", mode, code, out, se)
		}
	}
}

// The checks that need no operator key are made without it, and an operator key that cannot be read is not a missing one.
func TestReissueUnderPolicyDryRunWithoutKeyStillChecks(t *testing.T) {
	t.Run("creds of another key", func(t *testing.T) {
		s := newShowEnv(t, true)
		s.state(3, 0, policyapply.StateApplied)
		s.seed(ad("mine"))
		s.seed(ad("other"))
		fakeReissue(t, s, false)
		noAccountRead(t)
		raw, err := os.ReadFile(s.creds(ad("other")))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(s.creds(ad("mine")), raw, 0o600); err != nil {
			t.Fatal(err)
		}
		out, se, code := s.run("endpoint", "reissue", "o.g.mine", "--dry-run")
		if code != 1 || out != "" || !strings.Contains(flat(se), "is not this endpoint's current creds") {
			t.Errorf("exit %d, stdout %q, stderr %q", code, out, se)
		}
	})
	t.Run("damaged operator key", func(t *testing.T) {
		s := newShowEnv(t, true)
		s.state(3, 0, policyapply.StateApplied)
		s.seed(ad("damaged"))
		fakeReissue(t, s, true)
		if err := os.WriteFile(filepath.Join(s.env["MASH_KEYS_DIR"], "operator.nk"), []byte("no key\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		_, real, _ := s.run("endpoint", "reissue", "o.g.damaged")
		out, se, code := s.run("endpoint", "reissue", "o.g.damaged", "--dry-run")
		if code != 1 || out != "" || se != real || !strings.Contains(flat(se), "cannot read the operator key") {
			t.Errorf("exit %d, stdout %q, stderr %q, real %q", code, out, se, real)
		}
	})
}

// A clock behind the revocation of the staged key stops create and reissue under a policy, and their dry runs, alike.
func TestClockBehindUnderPolicyDryRun(t *testing.T) {
	for _, verb := range []string{"create", "reissue"} {
		t.Run(verb, func(t *testing.T) {
			s := newShowEnv(t, true)
			s.state(3, 0, policyapply.StateApplied)
			useFakeCreate(t, s)
			fakeReissue(t, s, true)
			a := ad("clock-" + verb)
			if kp, err := s.keys().EndpointKey(a.String(), true); err != nil {
				t.Fatal(err)
			} else {
				kp.Wipe()
			}
			ahead := time.Now().Add(time.Hour).Truncate(time.Second)
			pub := s.seedNoRecord(a)
			s.recordTaggedAt(a, pub, renewTag, ahead.Add(time.Second))
			fakeKeyRevokedAt(t, pub, ahead)
			if err := os.WriteFile(s.creds(a)+".pending", credsSeed(t, s.creds(a)), 0o600); err != nil {
				t.Fatal(err)
			}
			for _, extra := range [][]string{{"--dry-run"}, nil} {
				so, se, code := s.run(append([]string{"endpoint", verb, a.String()}, extra...)...)
				if code != 1 || so != "" || !strings.Contains(flat(se), "this machine's clock is behind the revocation of the key "+pub[:8]) {
					t.Errorf("%v: exit %d, stdout %q, stderr %q", extra, code, so, se)
				}
			}
		})
	}
}

// The credential is signed with the endpoint's scoped key, the issue record carries the generation in force, and the
// old user key is revoked by the engine's one write, not by revokeUsers.
func TestReissueUnderPolicyRevokesWithOneWrite(t *testing.T) {
	s := newShowEnv(t, true)
	s.state(3, 0, policyapply.StateApplied)
	dir, oldPub := createUnderPolicy(t, s, "rei")
	fake, calls := fakeReissue(t, s, true)
	a := ad("rei")
	newPub, newFile, _ := epKey(t, dir, "new")
	newJoin := filepath.Join(dir, "new.join")
	base := time.Now().Add(time.Hour)
	reads := 0
	prev := epRevokeNow
	epRevokeNow = func() time.Time { reads++; return base }
	t.Cleanup(func() { epRevokeNow = prev })
	out, se, code := s.run("endpoint", "reissue", a.String(), "--out", newJoin, "--public-key", newFile)
	if code != 0 {
		t.Fatalf("exit %d, stdout %q, stderr %q", code, out, se)
	}
	if !strings.HasPrefix(out, "reissued "+a.String()+" on 2 of 2 servers; its old key no longer works\n") || strings.Contains(out, "Reissued credentials") {
		t.Errorf("stdout %q", out)
	}
	if !strings.Contains(out, "Join file") {
		t.Errorf("the join file row is gone: %q", out)
	}
	if len(fake.calls) != 1 || fake.calls[0] != a.String() || fake.gens[0] != 3 {
		t.Errorf("engine calls %v at %v", fake.calls, fake.gens)
	}
	if len(fake.users) != 1 || fake.users[0] != oldPub {
		t.Errorf("write users %v, want the old key %s", fake.users, oldPub)
	}
	if len(fake.ats) != 1 || !fake.ats[0].Equal(base) {
		t.Errorf("write at %v, want %v", fake.ats, base)
	}
	if len(*calls) != 0 {
		t.Errorf("revokeUsers was called under a policy: %+v", *calls)
	}
	ks := s.keys()
	scopedPub, ok := mustPublics(t, ks)[a.String()]
	if !ok {
		t.Fatal("no scoped key")
	}
	_, acct, err := ks.Account()
	if err != nil {
		t.Fatal(err)
	}
	uc := joinUserClaims(t, newJoin)
	if uc.Subject != newPub || uc.Issuer != scopedPub || uc.IssuerAccount != acct {
		t.Errorf("subject %s issuer %s issuer_account %s, want %s, %s, %s", uc.Subject, uc.Issuer, uc.IssuerAccount, newPub, scopedPub, acct)
	}
	if g := issuedGen(t, s, newPub); g != 3 {
		t.Errorf("generation on the new record = %d, want 3", g)
	}
	if rec, ok := s.record(a); !ok || rec.User != newPub {
		t.Errorf("the directory names %q, want the new key", rec.User)
	}
	absent(t, newJoin+".pending")
	if fake.closed != 1 {
		t.Errorf("engine closed %d times", fake.closed)
	}
}

func TestReissueUnderPolicyInstallsCredsSignedByTheScopedKey(t *testing.T) {
	s := newShowEnv(t, true)
	s.state(3, 0, policyapply.StateApplied)
	useFakeCreate(t, s)
	a := ad("inst")
	if _, se, code := s.run("endpoint", "create", a.String()); code != 0 {
		t.Fatalf("create: %q", se)
	}
	creds := s.creds(a)
	oldPub := credsClaims(t, creds).Subject
	fake, calls := fakeReissue(t, s, true)
	out, se, code := s.run("endpoint", "reissue", a.String())
	if code != 0 || !strings.HasPrefix(out, "reissued "+a.String()+" on 2 of 2 servers; its old key no longer works\n") {
		t.Fatalf("exit %d, stdout %q, stderr %q", code, out, se)
	}
	uc := credsClaims(t, creds)
	scopedPub := mustPublics(t, s.keys())[a.String()]
	_, acct, _ := s.keys().Account()
	if uc.Subject == oldPub || uc.Issuer != scopedPub || uc.IssuerAccount != acct {
		t.Errorf("subject %s (was %s) issuer %s issuer_account %s, want issuer %s account %s", uc.Subject, oldPub, uc.Issuer, uc.IssuerAccount, scopedPub, acct)
	}
	if g := issuedGen(t, s, uc.Subject); g != 3 {
		t.Errorf("generation on the new record = %d, want 3", g)
	}
	if len(fake.users) != 1 || fake.users[0] != oldPub || len(*calls) != 0 {
		t.Errorf("write users %v (want the old key %s), revokeUsers %+v", fake.users, oldPub, *calls)
	}
	absent(t, creds+".pending")
	if rec, _ := s.record(a); rec.User != uc.Subject {
		t.Errorf("the directory names %s", rec.User)
	}
}

// The engine's Done (the old key is already revoked at or after this run's time, so nothing is pushed) still lets the
// reissue finish and says so. A first run never finds Done for a key that was only just made; here the engine reports it
// for the rerun of a push that was proved earlier.
func TestReissueUnderPolicyRerunOfAProvedPushSaysSo(t *testing.T) {
	s := newShowEnv(t, true)
	s.state(3, 0, policyapply.StateApplied)
	dir, _ := createUnderPolicy(t, s, "again")
	fake, _ := fakeReissue(t, s, true)
	fake.done = true
	_, newFile, _ := epKey(t, dir, "new")
	out, se, code := s.run("endpoint", "reissue", ad("again").String(), "--out", filepath.Join(dir, "new.join"), "--public-key", newFile)
	if code != 0 || !strings.HasPrefix(out, "reissued "+ad("again").String()+"; its old key no longer works\n") {
		t.Fatalf("exit %d, stdout %q, stderr %q", code, out, se)
	}
}

func TestReissueUnderPolicyPartialWriteKeepsTheMarkerAndTheStagedKey(t *testing.T) {
	rawErr(t)
	s := newShowEnv(t, true)
	s.state(3, 0, policyapply.StateApplied)
	dir, oldPub := createUnderPolicy(t, s, "part")
	fake, calls := fakeReissue(t, s, true)
	a := ad("part")
	fake.writeErr = &policyapply.PartialWriteError{
		Took:    []string{"n1"},
		NotTook: map[string]string{"n2": "timed out", "n3": "refused"},
		URLs:    map[string]string{"n1": "tls://a:1", "n2": "tls://b:2"},
	}
	newPub, newFile, _ := epKey(t, dir, "new")
	newJoin := filepath.Join(dir, "new.join")
	out, se, code := s.run("endpoint", "reissue", a.String(), "--out", newJoin, "--public-key", newFile)
	again := "mashctl endpoint reissue " + a.String() + " --out " + newJoin + " --public-key " + newFile
	if code != 1 || out != "" {
		t.Fatalf("exit %d, stdout %q, stderr %q", code, out, se)
	}
	if !strings.HasPrefix(se, "error: "+a.String()+": old key revoked on 1 of 3 servers;\n  it may still work on the others\n  tls://a:1  revoked") {
		t.Errorf("headline: %q", se)
	}
	if !strings.Contains(unkept(se), "\n  tls://a:1  revoked\n  tls://b:2  write failed: timed out\n  n3  write failed: refused\nhint: when n2, n3 answer, finish it:") {
		t.Errorf("rows or hint not as written:\n%s", se)
	}
	if !strings.Contains(strings.Join(strings.Fields(se), " "), strings.Join(strings.Fields(again), " ")) || strings.Contains(se, "--yes") {
		t.Errorf("the hint is not the same command:\n%s", se)
	}
	if len(*calls) != 0 {
		t.Errorf("revokeUsers was called: %+v", *calls)
	}
	if _, err := os.Lstat(newJoin + ".pending"); err != nil {
		t.Errorf("the rotation marker was not kept: %v", err)
	}
	absent(t, newJoin)
	if rec, _ := s.record(a); rec.User != oldPub {
		t.Errorf("the directory moved to %s", rec.User)
	}
	// the rerun, with the servers answering, finishes it
	fake.writeErr = nil
	out, se, code = s.run("endpoint", "reissue", a.String(), "--out", newJoin, "--public-key", newFile)
	if code != 0 || !strings.HasPrefix(out, "reissued "+a.String()+" on 2 of 2 servers") {
		t.Fatalf("rerun: exit %d, stdout %q, stderr %q", code, out, se)
	}
	if rec, _ := s.record(a); rec.User != newPub {
		t.Errorf("the directory names %s after the rerun", rec.User)
	}
	absent(t, newJoin+".pending")
}

// REQ-011: a reissue whose record no server applied names the likely cause and the repair, and the old key stays.
func TestReissueUnderPolicyRejectedByEveryServer(t *testing.T) {
	rawErr(t)
	s := newShowEnv(t, true)
	s.state(3, 0, policyapply.StateApplied)
	dir, oldPub := createUnderPolicy(t, s, "rej")
	fake, _ := fakeReissue(t, s, true)
	a := ad("rej")
	fake.writeErr = &policyapply.PartialWriteError{KeptPrevious: true,
		NotTook: map[string]string{"n1": "applies another record (jti ABCDEFGH)"},
		URLs:    map[string]string{"n1": "tls://a:1"}}
	_, newFile, _ := epKey(t, dir, "new")
	newJoin := filepath.Join(dir, "new.join")
	out, se, code := s.run("endpoint", "reissue", a.String(), "--out", newJoin, "--public-key", newFile)
	if code != 1 || out != "" {
		t.Fatalf("exit %d, stdout %q, stderr %q", code, out, se)
	}
	for _, want := range []string{
		"error: " + rejectedHead + "\n",
		"  " + a.String() + ": not reissued; the endpoint keeps the key it had\n",
		"  tls://a:1  still applies the record before this write\n",
		"do not restart a server before the repair",
		"operator.nk\n  with the operator key\nhint: mashctl endpoint reissue ",
	} {
		if !strings.Contains(unkept(se), want) {
			t.Errorf("stderr lacks %q:\n%s", want, se)
		}
	}
	again := "mashctl endpoint reissue " + a.String() + " --out " + shellQuote(newJoin) + " --public-key " + shellQuote(newFile)
	if !strings.HasSuffix(strings.Join(strings.Fields(se), " "), strings.Join(strings.Fields(again), " ")) {
		t.Errorf("the hint does not end with %q:\n%s", again, se)
	}
	if rec, _ := s.record(a); rec.User != oldPub {
		t.Errorf("the directory moved to %s", rec.User)
	}
}

// A partial write with a key made here keeps the staged seed beside the creds file.
func TestReissueUnderPolicyPartialWriteWithMadeKeyKeepsTheStagedKey(t *testing.T) {
	rawErr(t)
	s := newShowEnv(t, true)
	s.state(3, 0, policyapply.StateApplied)
	dir, oldPub := createUnderPolicy(t, s, "mk")
	fake, _ := fakeReissue(t, s, true)
	a := ad("mk")
	fake.writeErr = &policyapply.PartialWriteError{Took: []string{"n1"}, NotTook: map[string]string{"n2": "timed out"}}
	newJoin := filepath.Join(dir, "mk.join")
	out, se, code := s.run("endpoint", "reissue", a.String(), "--out", newJoin)
	if code != 1 || out != "" || !strings.HasPrefix(se, "error: "+a.String()+": old key revoked on 1 of 2 servers;\n  it may still work on the others\n  n1  revoked\n") {
		t.Fatalf("exit %d, stdout %q, stderr %q", code, out, se)
	}
	if _, err := os.Lstat(newJoin + ".pending"); err != nil {
		t.Errorf("the staged key was not kept: %v", err)
	}
	absent(t, newJoin)
	if rec, _ := s.record(a); rec.User != oldPub {
		t.Errorf("the directory moved to %s", rec.User)
	}
	fake.writeErr = nil
	if out, se, code = s.run("endpoint", "reissue", a.String(), "--out", newJoin); code != 0 {
		t.Fatalf("rerun: exit %d, stdout %q, stderr %q", code, out, se)
	}
	if rec, _ := s.record(a); rec.User == oldPub {
		t.Error("the rerun did not move the directory")
	}
	absent(t, newJoin+".pending")
}

// A stop before the rotation runs, or a write that pushed nothing, leaves nothing staged, and the old key works.
func TestReissueUnderPolicyRefusalsLeaveNothingStaged(t *testing.T) {
	cases := []struct {
		name  string
		setup func(f *fakeReissueEngine)
		want  string // in stderr
	}{
		{"not in the list set", func(f *fakeReissueEngine) {
			f.pre = errNoScoped
		}, "not applied: o.g.ref is not under the policy in force: it has no scoped key; nothing was changed\nhint: mashctl policy show"},
		{"pending", func(f *fakeReissueEngine) { f.pre = &engine.CreatePendingError{Generation: 4} },
			"not applied: o.g.ref: generation 4 is pending, not on every server;"},
		{"moved", func(f *fakeReissueEngine) { f.pre = &engine.CreateMovedError{Expected: 3, Now: 4} },
			"not applied: generation 4 was applied by another run; nothing was changed"},
		{"no file kept", func(f *fakeReissueEngine) { f.pre = policyapply.ErrNoReceivedInForce },
			"not applied: o.g.ref: the policy file in force is not kept; nothing was changed"},
		{"size", func(f *fakeReissueEngine) { f.writeErr = policyapply.ErrValueTooLarge },
			"not applied: o.g.ref: the policy record would be too large to store;"},
		{"record lost what mash put there", func(f *fakeReissueEngine) {
			f.writeErr = &engine.CreateRecordError{Differs: []string{"o.g.other: its scoped key is missing"}}
		}, "not applied: o.g.ref\n  the servers' account record is not as mash left it\n  nothing was changed\n  o.g.other: its scoped key is missing\n" +
			"hint: undo that change with the tool that made it, check with\n  mashctl policy show, then run again:\n  mashctl endpoint reissue o.g.ref"},
	}
	for _, mode := range []string{"public key", "made here"} {
		for _, c := range cases {
			t.Run(mode+"/"+c.name, func(t *testing.T) {
				rawErr(t)
				s := newShowEnv(t, true)
				s.state(3, 0, policyapply.StateApplied)
				dir, oldPub := createUnderPolicy(t, s, "ref")
				fake, calls := fakeReissue(t, s, true)
				c.setup(fake)
				a := ad("ref")
				newJoin := filepath.Join(dir, "new.join")
				args := []string{"endpoint", "reissue", a.String(), "--out", newJoin}
				newPub := ""
				if mode == "public key" {
					pub, newFile, _ := epKey(t, dir, "new")
					newPub = pub
					args = append(args, "--public-key", newFile)
				}
				prev := epAfterStage
				epAfterStage = func() { newPub = epStagedPub(newJoin + ".pending") } // the key made here
				t.Cleanup(func() { epAfterStage = prev })
				out, se, code := s.run(args...)
				epAfterStage = prev
				if newPub == "" && c.setup != nil && fake.pre == nil {
					t.Error("no new key was seen")
				}
				if newPub != "" { // a refused reissue leaves no issue record of the new key (#2877)
					if _, found, err := s.adminOf().IssuedByKey(context.Background(), newPub); err != nil || found {
						t.Errorf("issue record of the new key: found=%v err=%v, want none", found, err)
					}
				}
				if code != 1 || out != "" || !strings.Contains(strings.Join(strings.Fields(se), " "), strings.Join(strings.Fields(c.want), " ")) {
					t.Fatalf("exit %d, stdout %q, stderr:\n%q\nwant it to contain:\n%q", code, out, se, c.want)
				}
				if len(*calls) != 0 {
					t.Errorf("revokeUsers was called: %+v", *calls)
				}
				absent(t, newJoin, newJoin+".pending")
				if rec, _ := s.record(a); rec.User != oldPub {
					t.Errorf("the directory moved to %s", rec.User)
				}
				// the rerun, with the cause gone, finishes it
				fake.pre, fake.writeErr = nil, nil
				if out, se, code = s.run(args...); code != 0 || !strings.HasPrefix(out, "reissued "+a.String()+" on 2 of 2 servers") {
					t.Fatalf("rerun: exit %d, stdout %q, stderr %q", code, out, se)
				}
			})
		}
	}
}

// The engine refuses an endpoint that has no scoped key before the rotation runs: nothing is signed or recorded.
func TestReissueUnderPolicyOfAnEndpointNotInTheListSetStagesNothing(t *testing.T) {
	rawErr(t)
	s := newShowEnv(t, true)
	s.state(3, 0, policyapply.StateApplied)
	s.seed(ad("legacy"))
	fake, calls := fakeReissue(t, s, true)
	fake.pre = &engine.NotUnderPolicyError{Sender: "o.g.legacy"}
	creds := s.creds(ad("legacy"))
	before, _ := os.ReadFile(creds)
	recs := s.records()
	out, se, code := s.run("endpoint", "reissue", "o.g.legacy")
	if code != 1 || out != "" || strings.Join(strings.Fields(se), " ") != "not applied: o.g.legacy is not under the policy in force: it has no scoped key; nothing was changed hint: mashctl policy show" {
		t.Fatalf("exit %d, stdout %q, stderr %q", code, out, se)
	}
	if len(*calls) != 0 {
		t.Errorf("revokeUsers was called: %+v", *calls)
	}
	absent(t, creds+".pending")
	if after, _ := os.ReadFile(creds); string(after) != string(before) {
		t.Error("the creds file changed")
	}
	if got := s.records(); strings.Join(got, ",") != strings.Join(recs, ",") {
		t.Errorf("records %v, were %v", got, recs)
	}
	if len(fake.loaded) != 0 {
		t.Error("a scoped key was loaded")
	}
}

func TestReissueUnderPolicyWipesTheScopedKeys(t *testing.T) {
	s := newShowEnv(t, true)
	s.state(3, 0, policyapply.StateApplied)
	dir, _ := createUnderPolicy(t, s, "wipe")
	fake, _ := fakeReissue(t, s, true)
	_, newFile, _ := epKey(t, dir, "new")
	if out, se, code := s.run("endpoint", "reissue", ad("wipe").String(), "--out", filepath.Join(dir, "new.join"), "--public-key", newFile); code != 0 {
		t.Fatalf("exit %d, stdout %q, stderr %q", code, out, se)
	}
	if len(fake.loaded) == 0 {
		t.Fatal("no scoped key was loaded")
	}
	fresh, err := fake.ks.EndpointKey(ad("wipe").String(), false)
	if err != nil {
		t.Fatal(err)
	}
	defer fresh.Wipe()
	live, _ := fresh.Seed()
	for _, kp := range fake.loaded {
		if got, err := kp.Seed(); err == nil && string(got) == string(live) {
			t.Error("a scoped key was not wiped")
		}
	}
}

// The headline of a partial write names no server, and no line is over 80 columns, with long server URLs.
func TestReissueUnderPolicyPartialWriteFoldsAt80Columns(t *testing.T) {
	rawErr(t)
	s := newShowEnv(t, true)
	s.state(3, 0, policyapply.StateApplied)
	dir, _ := createUnderPolicy(t, s, "wide")
	fake, _ := fakeReissue(t, s, true)
	a := ad("wide")
	long := "tls://nats-server-with-a-very-long-host-name.east.example.internal:4222"
	fake.writeErr = &policyapply.PartialWriteError{
		Took:    []string{"nats-east-1"},
		NotTook: map[string]string{"nats-east-2": "timed out after thirty seconds waiting for the answer", "nats-west-1": "refused"},
		URLs:    map[string]string{"nats-east-1": long, "nats-east-2": long + "2", "nats-west-1": long + "3"},
	}
	_, se, code := s.run("endpoint", "reissue", a.String(), "--out", filepath.Join(dir, "w.join"))
	if code != 1 {
		t.Fatalf("exit %d, stderr %q", code, se)
	}
	lines := strings.Split(strings.TrimRight(se, "\n"), "\n")
	if want := "error: " + a.String() + ": old key revoked on 1 of 3 servers; it may still work on the others " + long + " revoked"; !strings.HasPrefix(strings.Join(strings.Fields(se), " "), want) {
		t.Errorf("want the headline %q in:\n%s", want, se)
	}
	for _, l := range lines {
		if strings.HasPrefix(l, "  mashctl ") || strings.HasSuffix(l, ".pending") { // a command and a path stand whole
			continue
		}
		if n := utf8.RuneCountInString(l); n > 80 {
			t.Errorf("%d columns: %q", n, l)
		}
	}
	if flat := strings.Join(strings.Fields(se), " "); !strings.Contains(flat, long+" revoked") || !strings.Contains(flat, long+"2 write failed: timed out") {
		t.Errorf("rows missing:\n%s", se)
	}
}

// A failure of the policy record update after a proved push keeps the marker and says the old key is revoked everywhere;
// a failure of the write before the push removes what this run staged. The rerun finishes either.
func TestReissueUnderPolicyLedgerFailureKeepsWhatWasStaged(t *testing.T) {
	for _, mode := range []string{"public key", "made here"} {
		t.Run(mode, func(t *testing.T) {
			rawErr(t)
			s := newShowEnv(t, true)
			s.state(3, 0, policyapply.StateApplied)
			dir, oldPub := createUnderPolicy(t, s, "led")
			fake, _ := fakeReissue(t, s, true)
			a := ad("led")
			fake.writeErr = &engine.LedgerUpdateError{Err: errors.New("kv down")}
			newJoin := filepath.Join(dir, "new.join")
			args := []string{"endpoint", "reissue", a.String(), "--out", newJoin}
			if mode == "public key" {
				_, newFile, _ := epKey(t, dir, "new")
				args = append(args, "--public-key", newFile)
			}
			out, se, code := s.run(args...)
			flat := strings.Join(strings.Fields(se), " ")
			if code != 1 || out != "" || !strings.Contains(flat, "the old key is revoked on every server but the policy record was not updated; run the command again") || strings.Contains(flat, "nothing was changed") {
				t.Fatalf("exit %d, stdout %q, stderr %q", code, out, se)
			}
			if _, err := os.Lstat(newJoin + ".pending"); err != nil {
				t.Errorf("the marker or staged key was not kept: %v", err)
			}
			if rec, _ := s.record(a); rec.User != oldPub {
				t.Errorf("the directory moved to %s", rec.User)
			}
			fake.writeErr = nil
			if out, se, code = s.run(args...); code != 0 {
				t.Fatalf("rerun: exit %d, stdout %q, stderr %q", code, out, se)
			}
		})
	}
}

// Failures of the write that came before the push (a refusal of the issuer, servers that disagree) remove the marker or
// the staged key; a PushError (the push began) keeps it.
func TestReissueUnderPolicyWriteFailuresBeforeAndAfterThePush(t *testing.T) {
	cases := []struct {
		name string
		err  error
		kept bool
	}{
		{"servers disagree", errors.New("the servers hold different records: the key is not proved on every server, so nothing is written"), false},
		{"key under another scope", errors.New("the account carries the key of endpoint o.g.x under another role or with no scope: nothing was signed"), false},
		{"push failed", &engine.PushError{Err: errors.New("push: connection reset")}, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rawErr(t)
			s := newShowEnv(t, true)
			s.state(3, 0, policyapply.StateApplied)
			dir, _ := createUnderPolicy(t, s, "bp")
			fake, _ := fakeReissue(t, s, true)
			fake.writeErr = c.err
			newJoin := filepath.Join(dir, "new.join")
			_, newFile, _ := epKey(t, dir, "new")
			_, se, code := s.run("endpoint", "reissue", ad("bp").String(), "--out", newJoin, "--public-key", newFile)
			if code != 1 {
				t.Fatalf("exit %d, stderr %q", code, se)
			}
			_, err := os.Lstat(newJoin + ".pending")
			if c.kept != (err == nil) {
				t.Errorf("marker kept %v, want %v", err == nil, c.kept)
			}
		})
	}
}

// A reissue under a policy cancels the earlier keys a server still accepts in the write that revokes the old key: one
// write of the account, by the engine, and no ordinary revocation. A write that failed is finished by the same command.
func TestReissueUnderPolicyCancelsALostEarlierKeyInTheSameWrite(t *testing.T) {
	s := newShowEnv(t, true)
	s.state(3, 0, policyapply.StateApplied)
	dir, firstPub := createUnderPolicy(t, s, "lost")
	fake, calls := fakeReissue(t, s, true)
	a := ad("lost")
	secondPub, secondFile, _ := epKey(t, dir, "second")
	if out, se, code := s.run("endpoint", "reissue", a.String(), "--out", filepath.Join(dir, "second.join"), "--public-key", secondFile); code != 0 {
		t.Fatalf("exit %d, stdout %q, stderr %q", code, out, se)
	}
	fake.writes = nil
	thirdPub, thirdFile, _ := epKey(t, dir, "third")
	lost := lostOnly(firstPub)
	fakeRevocations(t, func(p string) (apply.KeyRevocationTimes, error) {
		if p == thirdPub {
			return apply.KeyRevocationTimes{}, nil // the new key was never revoked
		}
		return lost(p)
	})
	args := []string{"endpoint", "reissue", a.String(), "--out", filepath.Join(dir, "third.join"), "--public-key", thirdFile}
	out, se, code := s.run(append(args, "--dry-run")...)
	if code != 0 || !strings.Contains(out, "Would cancel an earlier key of "+a.String()+" again") || len(fake.writes) != 0 {
		t.Fatalf("dry run: exit %d, stdout %q, stderr %q, writes %v", code, out, se, fake.writes)
	}
	fake.writeErr = &policyapply.PartialWriteError{Took: []string{"n1"}, NotTook: map[string]string{"n2": "no answer"}}
	if out, _, code = s.run(args...); code != 1 || out != "" {
		t.Fatalf("a failed write: exit %d, stdout %q", code, out)
	}
	fake.writes, fake.writeErr = nil, nil
	out, se, code = s.run(args...)
	if code != 0 || !strings.Contains(out, "Cancelled an earlier key of "+a.String()+" again") {
		t.Fatalf("exit %d, stdout %q, stderr %q", code, out, se)
	}
	if len(fake.writes) != 1 || !slices.Equal(fake.writes[0], []string{secondPub, firstPub}) {
		t.Errorf("writes %v, want one of %s and %s", fake.writes, secondPub, firstPub)
	}
	if len(*calls) != 0 {
		t.Errorf("ordinary revocations %+v", *calls)
	}
}

// The reissue says what its write put back, and a partial write of the old key and an earlier one speaks for both.
func TestReissueUnderPolicySaysWhatItPutBackAndWhatStillWorks(t *testing.T) {
	rawErr(t)
	s := newShowEnv(t, true)
	s.state(3, 0, policyapply.StateApplied)
	dir, firstPub := createUnderPolicy(t, s, "lost")
	fake, _ := fakeReissue(t, s, true)
	a := ad("lost")
	reissue := func(name string, more ...string) (string, string, int) {
		t.Helper()
		_, file, _ := epKey(t, dir, name)
		return s.run(append([]string{"endpoint", "reissue", a.String(), "--out", filepath.Join(dir, name+".join"), "--public-key", file}, more...)...)
	}
	fake.putBack = 1
	out, se, code := reissue("second")
	if code != 0 || !strings.Contains(out, "Put back 1 lost revocation of another key.\n") {
		t.Fatalf("exit %d, stdout %q, stderr %q", code, out, se)
	}
	fake.putBack = 2
	out, se, code = reissue("third", "--json")
	if code != 0 || !strings.Contains(out, `"revocations_put_back":2`) {
		t.Fatalf("exit %d, stdout %q, stderr %q", code, out, se)
	}
	fake.putBack = 0
	out, se, code = reissue("fourth", "--json")
	if code != 0 || strings.Contains(out, "revocations_put_back") {
		t.Fatalf("exit %d, stdout %q, stderr %q", code, out, se)
	}
	fifth, file, _ := epKey(t, dir, "fifth")
	lost := lostOnly(firstPub)
	fakeRevocations(t, func(p string) (apply.KeyRevocationTimes, error) {
		if p == fifth {
			return apply.KeyRevocationTimes{}, nil // the new key was never revoked
		}
		return lost(p)
	})
	fake.writeErr = &policyapply.PartialWriteError{Took: []string{"n1"}, NotTook: map[string]string{"n2": "no answer"}}
	_, se, code = s.run("endpoint", "reissue", a.String(), "--out", filepath.Join(dir, "fifth.join"), "--public-key", file)
	if code != 1 || !strings.Contains(strings.Join(strings.Fields(se), " "), "error: "+a.String()+": old key and an earlier one may still work on 1 of 2 servers n1 revoked") {
		t.Fatalf("exit %d, stderr %q", code, se)
	}
	for _, l := range strings.Split(se, "\n") {
		if len(l) > 80 && !strings.Contains(l, dir) {
			t.Errorf("%d columns: %q", len(l), l)
		}
	}
}

// A reissue that finishes a stopped one has no old key to revoke (the directory names the new one already): it cancels the earlier keys in a
// write of the engine too.
func TestReissueUnderPolicyWithoutRotationCancelsALostEarlierKey(t *testing.T) {
	s := newShowEnv(t, true)
	s.state(3, 0, policyapply.StateApplied)
	dir, firstPub := createUnderPolicy(t, s, "lost")
	fake, calls := fakeReissue(t, s, true)
	a := ad("lost")
	secondPub, secondFile, _ := epKey(t, dir, "second")
	if out, se, code := s.run("endpoint", "reissue", a.String(), "--out", filepath.Join(dir, "second.join"), "--public-key", secondFile); code != 0 {
		t.Fatalf("exit %d, stdout %q, stderr %q", code, out, se)
	}
	// The run was stopped after the directory moved to the new key and before the join file was written.
	join := filepath.Join(dir, "second.join")
	if err := os.Rename(join, join+".done"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(join+".pending", epMarker(secondPub, a, false), 0o600); err != nil {
		t.Fatal(err)
	}
	fake.writes = nil
	lost := lostOnly(firstPub)
	fakeRevocations(t, func(p string) (apply.KeyRevocationTimes, error) {
		if p == secondPub {
			return apply.KeyRevocationTimes{}, nil
		}
		return lost(p)
	})
	args := []string{"endpoint", "reissue", a.String(), "--out", join, "--public-key", secondFile}
	fake.writeErr = &policyapply.PartialWriteError{Took: []string{"n1"}, NotTook: map[string]string{"n2": "no answer"}}
	if out, _, code := s.run(args...); code != 1 || out != "" {
		t.Fatalf("a failed write: exit %d, stdout %q", code, out)
	}
	fake.writes, fake.writeErr = nil, nil
	out, se, code := s.run(args...)
	if code != 0 || !strings.Contains(out, "Cancelled an earlier key of "+a.String()+" again") {
		t.Fatalf("exit %d, stdout %q, stderr %q", code, out, se)
	}
	if len(fake.writes) != 1 || !slices.Equal(fake.writes[0], []string{firstPub}) || len(*calls) != 0 {
		t.Errorf("writes %v, ordinary revocations %v; want one write of %s", fake.writes, *calls, firstPub)
	}
}

// Under a policy too, a refusal for want of room after the write that cancelled an earlier key says so (#3158).
func TestReissueUnderPolicyNoRoomAfterACancelledKey(t *testing.T) {
	s := newShowEnv(t, true)
	s.state(3, 0, policyapply.StateApplied)
	dir, firstPub := createUnderPolicy(t, s, "lost")
	fake, _ := fakeReissue(t, s, true)
	a := ad("lost")
	secondPub, secondFile, _ := epKey(t, dir, "second")
	join := filepath.Join(dir, "second.join")
	args := []string{"endpoint", "reissue", a.String(), "--out", join, "--public-key", secondFile}
	if out, se, code := s.run(args...); code != 0 {
		t.Fatalf("exit %d, stdout %q, stderr %q", code, out, se)
	}
	// The run was stopped after the directory moved to the new key and before the join file was written.
	if err := os.Rename(join, join+".done"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(join+".pending", epMarker(secondPub, a, false), 0o600); err != nil {
		t.Fatal(err)
	}
	for s.issuedHistory0(secondPub) < store.IssuedMinHistory-2 {
		s.recordAt(a, secondPub, time.Now().Add(-time.Hour))
	}
	s.unmarkIssuedStream()
	fake.writes = nil
	lost := lostOnly(firstPub)
	fakeRevocations(t, func(p string) (apply.KeyRevocationTimes, error) {
		if p == secondPub {
			return apply.KeyRevocationTimes{}, nil
		}
		return lost(p)
	})
	prev := enrollReissue
	t.Cleanup(func() { enrollReissue = prev })
	enrollReissue = func(ctx context.Context, d enroll.Deps, a sap.Address, pub string) (enroll.Result, error) {
		s.recordAt(a, pub, time.Now().Add(-time.Hour))
		return prev(ctx, d, a, pub)
	}
	out, se, code := s.run(args...)
	did := "; this run cancelled an earlier key of " + a.String() + " again: a server still accepted it"
	said := flat(se)
	if code != 1 || out != "" || !strings.Contains(said, "has no room for another entry") ||
		!strings.Contains(said, flat(did)) ||
		strings.Contains(said, "nothing was changed") {
		t.Fatalf("exit %d, stdout %q, stderr %q", code, out, se)
	}
	if len(fake.writes) != 1 || !slices.Equal(fake.writes[0], []string{firstPub}) {
		t.Errorf("writes %v, want one of %s", fake.writes, firstPub)
	}
}

// The compare before the push can still refuse after the record is written: the run says nothing was pushed, the
// record stays, and the same command then finishes (#2877).
func TestReissueUnderPolicyRefusedAfterTheRecordCanBeRunAgain(t *testing.T) {
	for _, mode := range []string{"public key", "made here"} {
		t.Run(mode, func(t *testing.T) {
			rawErr(t)
			s := newShowEnv(t, true)
			s.state(3, 0, policyapply.StateApplied)
			dir, oldPub := createUnderPolicy(t, s, "ref")
			fake, _ := fakeReissue(t, s, true)
			fake.afterErr = errors.New("the account record changed after the plan was made: nothing was pushed; run again")
			a := ad("ref")
			newJoin := filepath.Join(dir, "new.join")
			args := []string{"endpoint", "reissue", a.String(), "--out", newJoin}
			newPub := ""
			if mode == "public key" {
				pub, newFile, _ := epKey(t, dir, "new")
				newPub = pub
				args = append(args, "--public-key", newFile)
			}
			prev := epAfterStage
			epAfterStage = func() { newPub = epStagedPub(newJoin + ".pending") }
			t.Cleanup(func() { epAfterStage = prev })
			out, se, code := s.run(args...)
			epAfterStage = prev
			said := strings.Join(strings.Fields(se), " ")
			if code != 1 || out != "" || !strings.Contains(said, "nothing was pushed") || !strings.Contains(said, "issue record of the new key remains") {
				t.Fatalf("exit %d, stdout %q, stderr %q", code, out, se)
			}
			if _, found, err := s.adminOf().IssuedByKey(context.Background(), newPub); err != nil || !found {
				t.Fatalf("the record of the new key: found=%v err=%v", found, err)
			}
			if rec, _ := s.record(a); rec.User != oldPub {
				t.Errorf("the directory moved to %s", rec.User)
			}
			if _, err := os.Lstat(newJoin + ".pending"); mode == "made here" && err != nil {
				t.Errorf("the recorded key was not kept: %v", err)
			}
			fake.afterErr = nil
			if out, se, code = s.run(args...); code != 0 || !strings.HasPrefix(out, "reissued "+a.String()+" on 2 of 2 servers") {
				t.Fatalf("rerun: exit %d, stdout %q, stderr %q", code, out, se)
			}
			if rec, _ := s.record(a); rec.User != newPub {
				t.Errorf("the rerun used %s, not the recorded key %s", rec.User, newPub)
			}
		})
	}
}

// A rejected reissue keeps the key it made, so the same command finishes the job.
func TestReissueUnderPolicyRejectedKeepsTheStagedKey(t *testing.T) {
	rawErr(t)
	s := newShowEnv(t, true)
	s.state(3, 0, policyapply.StateApplied)
	dir, oldPub := createUnderPolicy(t, s, "rk")
	fake, _ := fakeReissue(t, s, true)
	a := ad("rk")
	fake.writeErr = &policyapply.PartialWriteError{KeptPrevious: true, NotTook: map[string]string{"n1": "applies another record"}}
	join := filepath.Join(dir, "rk.join")
	out, se, code := s.run("endpoint", "reissue", a.String(), "--out", join)
	if code != 1 || out != "" || !strings.Contains(se, "not reissued; the endpoint keeps the key it had") {
		t.Fatalf("exit %d, stdout %q, stderr %q", code, out, se)
	}
	if rec, _ := s.record(a); rec.User != oldPub {
		t.Errorf("the directory moved to %s", rec.User)
	}
	seed, err := os.ReadFile(join + ".pending")
	if err != nil {
		t.Fatalf("the staged key is gone: %v", err)
	}
	kp, err := nkeys.ParseDecoratedUserNKey(seed)
	if err != nil {
		t.Fatal(err)
	}
	staged, _ := kp.PublicKey()
	fake.writeErr = nil
	if _, se, code := s.run("endpoint", "reissue", a.String(), "--out", join); code != 0 {
		t.Fatalf("run again: %d %q", code, se)
	}
	if rec, _ := s.record(a); rec.User != staged {
		t.Errorf("the directory has %s, the staged key was %s", rec.User, staged)
	}
}

// A staged key that the directory names already is the endpoint's live key, and the pending file may be the only copy of
// its seed: a refusal of the write for an earlier key leaves it.
func TestReissueUnderPolicyWithoutRotationRefusedKeepsTheStagedKey(t *testing.T) {
	rawErr(t)
	s := newShowEnv(t, true)
	s.state(3, 0, policyapply.StateApplied)
	dir, firstPub := createUnderPolicy(t, s, "keep")
	fake, _ := fakeReissue(t, s, true)
	a := ad("keep")
	join := filepath.Join(dir, "keep2.join")
	args := []string{"endpoint", "reissue", a.String(), "--out", join}
	// The first run is stopped after the directory moved to the new key, and its join file is lost.
	epVerifyFail = func() error { return errors.New("stopped") }
	t.Cleanup(func() { epVerifyFail = nil })
	if out, _, code := s.run(args...); code != 1 {
		t.Fatalf("the stopped run: exit %d, stdout %q", code, out)
	}
	epVerifyFail = nil
	if err := os.Rename(join, join+".done"); err != nil {
		t.Fatal(err)
	}
	staged := epStagedPub(join + ".pending")
	if rec, _ := s.record(a); staged == "" || rec.User != staged {
		t.Fatalf("the directory has %q, the staged key is %q", rec.User, staged)
	}
	lost := lostOnly(firstPub)
	fakeRevocations(t, func(p string) (apply.KeyRevocationTimes, error) {
		if p == staged {
			return apply.KeyRevocationTimes{}, nil
		}
		return lost(p)
	})
	for name, tc := range map[string]struct {
		err  error
		want string
	}{
		"rejected": {&policyapply.PartialWriteError{KeptPrevious: true, NotTook: map[string]string{"n1": "applies another record"}},
			"earlier key not cancelled; the endpoint keeps its key"},
		"partial": {&policyapply.PartialWriteError{Took: []string{"n1"}, NotTook: map[string]string{"n2": "no answer"}},
			"earlier key revoked on 1 of 2 servers; it may still work on the others"},
		"ledger": {&engine.LedgerUpdateError{Err: errors.New("no answer")}, "the earlier key is revoked on every server"},
	} {
		fake.writeErr = tc.err
		if _, se, code := s.run(args...); code != 1 || !strings.Contains(strings.Join(strings.Fields(se), " "), tc.want) {
			t.Errorf("%s: exit %d, stderr %q, want %q", name, code, se, tc.want)
		}
		if epStagedPub(join+".pending") != staged {
			t.Fatalf("%s: the staged key is gone", name)
		}
	}
	// Dated in the future only at the check under the engine's lock.
	fake.writes, fake.writeErr = nil, nil
	epBeforeRevokeCheck = func() { s.recordIssuedAt(firstPub, time.Now().Add(time.Hour)) }
	t.Cleanup(func() { epBeforeRevokeCheck = nil })
	out, se, code := s.run(args...)
	if code != 1 || out != "" || !strings.Contains(se, "issued") || len(fake.writes) != 0 {
		t.Fatalf("exit %d, stdout %q, stderr %q, writes %v", code, out, se, fake.writes)
	}
	if epStagedPub(join+".pending") != staged {
		t.Error("the refusal removed the only copy of the live key's seed")
	}
}

// A key with no room in its issue record is refused under a policy as without one (#2723): before the account write,
// and, when another run takes the last room meanwhile, by the write of the record, which stops the push. The rotation
// marker goes, and the endpoint keeps its key.
func TestReissueUnderPolicyKeyWithNoRoom(t *testing.T) {
	for _, meanwhile := range []bool{false, true} {
		name := "before"
		if meanwhile {
			name = "meanwhile"
		}
		t.Run(name, func(t *testing.T) {
			s := newShowEnv(t, true)
			s.state(3, 0, policyapply.StateApplied)
			dir, oldPub := createUnderPolicy(t, s, "ref")
			fake, _ := fakeReissue(t, s, true)
			a := ad("ref")
			pub, file, _ := epKey(t, dir, "new")
			for range store.IssuedMinHistory - 2 {
				s.recordAt(a, pub, time.Now().Add(-time.Hour))
			}
			s.unmarkIssuedStream()
			last := func() { s.recordAt(a, pub, time.Now().Add(-time.Hour)) }
			if meanwhile {
				prev := enrollReissue
				t.Cleanup(func() { enrollReissue = prev })
				enrollReissue = func(ctx context.Context, d enroll.Deps, a sap.Address, pub string) (enroll.Result, error) {
					last()
					return prev(ctx, d, a, pub)
				}
			} else {
				last()
			}
			newJoin := filepath.Join(dir, "new.join")
			out, se, code := s.run("endpoint", "reissue", a.String(), "--out", newJoin, "--public-key", file)
			if code != 1 || out != "" || !strings.Contains(flat(se), "has no room for another entry") || !hinted(se, "mash key create --out NAME.seed") {
				t.Fatalf("%d %q %q", code, out, se)
			}
			if want := map[bool]int{true: 1}[meanwhile]; len(fake.writes) != want {
				t.Errorf("%d account writes, want %d", len(fake.writes), want)
			}
			if n := s.issuedHistory0(pub); n != store.IssuedMinHistory-1 {
				t.Errorf("%d issue records", n)
			}
			absent(t, newJoin, newJoin+".pending")
			if rec, _ := s.record(a); rec.User != oldPub {
				t.Errorf("the directory moved to %s", rec.User)
			}
		})
	}
}
