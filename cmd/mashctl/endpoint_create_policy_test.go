//go:build policy

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/nats-io/jwt/v2"
	"github.com/nats-io/nkeys"

	"github.com/bogworks/mash/internal/config"
	"github.com/bogworks/mash/internal/ctlkeys"
	"github.com/bogworks/mash/internal/enroll"
	"github.com/bogworks/mash/internal/policy/engine"
	"github.com/bogworks/mash/internal/policyapply"
	"github.com/bogworks/mash/internal/sap"
	"github.com/bogworks/mash/internal/store"
	"github.com/bogworks/mash/internal/testenv"
)

// realKeyRevokedAt is the read of one key that no test has replaced.
var realKeyRevokedAt = keyRevokedAt

// testenvOwnerAddr is the address of the endpoint inst in group of the test's owner.
func testenvOwnerAddr(group, inst string) string { return testenv.Owner + "." + group + "." + inst }

// fakeCreateEngine stands in for the account write: it makes the endpoint's scoped key in the key store, as the engine
// does, and writes nothing to any server.
type fakeCreateEngine struct {
	ks       *ctlkeys.Authority
	err      error // what CreateEndpoint returns, when set
	warnings []string
	calls    []string
	gens     []uint64
	closed   int
	finished int // how many times finish was called

	applied []string // the servers proved by the record they apply, when set
}

func (f *fakeCreateEngine) CreateEndpoint(ctx context.Context, addr string, gen uint64, finish func(context.Context, engine.CreateEndpointResult) error) (engine.CreateEndpointResult, error) {
	f.calls, f.gens = append(f.calls, addr), append(f.gens, gen)
	if f.err != nil {
		return engine.CreateEndpointResult{}, f.err
	}
	kp, err := f.ks.EndpointKey(addr, true)
	if err != nil {
		return engine.CreateEndpointResult{}, err
	}
	kp.Wipe()
	res := engine.CreateEndpointResult{
		Scoped:     func(context.Context) (nkeys.KeyPair, error) { return f.ks.EndpointKey(addr, false) },
		Generation: int(gen), Proved: 2, Servers: 2, Warnings: f.warnings,
		ByApplied: []string{"nats-2"}, ByStored: []string{"nats-10"},
	}
	if f.applied != nil {
		res.ByApplied = f.applied
	}
	if finish != nil {
		f.finished++
		if err := finish(ctx, res); err != nil {
			return res, &engine.CreateFinishError{Err: err}
		}
	}
	return res, nil
}

func (f *fakeCreateEngine) Close() { f.closed++ }

// useFakeCreate replaces the engine with a fake. The operator key is the one newShowEnv put into the key store.
func useFakeCreate(t *testing.T, s *showEnv) *fakeCreateEngine {
	t.Helper()
	fakeRevoke(t, nil) // no live system account: the revocation check of the user key answers "not revoked"
	f := &fakeCreateEngine{ks: s.keys()}
	prev := policyCreateConnect
	policyCreateConnect = func(context.Context, config.Config) (createEngine, error) { return f, nil }
	t.Cleanup(func() { policyCreateConnect = prev })
	return f
}

// joinUserClaims is the user claims in the join file at path: its user JWT (a create with --public-key), or the JWT in
// its creds.
func joinUserClaims(t *testing.T, path string) *jwt.UserClaims {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var j joinFile
	if err := json.Unmarshal(raw, &j); err != nil {
		t.Fatal(err)
	}
	tok := j.UserJWT
	if tok == "" {
		if tok, err = jwt.ParseDecoratedJWT([]byte(j.Creds)); err != nil {
			t.Fatal(err)
		}
	}
	uc, err := jwt.DecodeUserClaims(tok)
	if err != nil {
		t.Fatal(err)
	}
	return uc
}

// #2524: under a policy the credential is signed by the endpoint's scoped key, not by the account key.
func TestCreateUnderPolicySignsWithScopedKey(t *testing.T) {
	s := newShowEnv(t, true)
	s.state(3, 0, policyapply.StateApplied)
	fake := useFakeCreate(t, s)
	out := t.TempDir()
	pub, file, _ := epKey(t, out, "k")
	join := filepath.Join(out, "k.join")
	addr := testenvOwnerAddr("dev", "gus")
	so, se, code := s.run("endpoint", "create", addr, "--out", join, "--public-key", file)
	if code != 0 {
		t.Fatalf("exit %d, stderr %q", code, se)
	}
	if !strings.HasPrefix(so, "created "+addr+" on 2 of 2 servers\n") {
		t.Errorf("stdout %q", so)
	}
	if len(fake.calls) != 1 || fake.calls[0] != addr || fake.gens[0] != 3 {
		t.Errorf("engine calls %v at %v", fake.calls, fake.gens)
	}
	if g := issuedGen(t, s, pub); g != 3 {
		t.Errorf("record generation = %d, want 3", g)
	}
	ks := s.keys()
	scopedPub, ok := mustPublics(t, ks)[addr]
	if !ok {
		t.Fatal("no scoped key was made")
	}
	_, acct, err := ks.Account()
	if err != nil {
		t.Fatal(err)
	}
	uc := joinUserClaims(t, join)
	if uc.Issuer != scopedPub || uc.Issuer == acct {
		t.Errorf("issuer %s, want the scoped key %s (account %s)", uc.Issuer, scopedPub, acct)
	}
	if sp, err := ks.SigningRecord(); err == nil && sp != "" && uc.Issuer == sp {
		t.Error("signed with signing.pub")
	}
	if uc.IssuerAccount != acct {
		t.Errorf("issuer_account %s, want %s", uc.IssuerAccount, acct)
	}
	if !uc.HasEmptyPermissions() {
		t.Error("the user is not scoped")
	}
	if len(uc.Pub.Allow)+len(uc.Pub.Deny)+len(uc.Sub.Allow)+len(uc.Sub.Deny) != 0 || uc.Resp != nil {
		t.Errorf("permissions in a scoped user: %+v %+v", uc.Pub, uc.Sub)
	}
	if uc.Name != addr || uc.Subject != pub {
		t.Errorf("name %q subject %s", uc.Name, uc.Subject)
	}
	if fake.closed != 1 {
		t.Errorf("engine closed %d times", fake.closed)
	}
}

// REQ-011: create says which servers were proved by the record they apply and which by the record they store, in the
// words of policy apply.
func TestCreateUnderPolicyReportsProofKinds(t *testing.T) {
	s := newShowEnv(t, true)
	s.state(3, 0, policyapply.StateApplied)
	useFakeCreate(t, s)
	out := t.TempDir()
	_, file, _ := epKey(t, out, "k")
	addr := testenvOwnerAddr("dev", "gus")
	so, se, code := s.run("endpoint", "create", addr, "--out", filepath.Join(out, "a.join"), "--public-key", file)
	want := "created " + addr + " on 2 of 2 servers\n" +
		"  nats-10  proved by the record it stores\n" +
		"  nats-2   proved by the record it applies\n"
	if code != 0 || !strings.HasPrefix(so, want) {
		t.Fatalf("exit %d, stdout %q, stderr %q", code, so, se)
	}
	_, file, _ = epKey(t, out, "l")
	so, se, code = s.run("endpoint", "create", testenvOwnerAddr("dev", "hal"), "--out", filepath.Join(out, "b.join"),
		"--public-key", file, "--json")
	var j struct {
		Applied []string `json:"proved_by_applied_record"`
		Stored  []string `json:"proved_by_stored_record"`
	}
	if code != 0 || json.Unmarshal([]byte(so), &j) != nil || !slices.Equal(j.Applied, []string{"nats-2"}) ||
		!slices.Equal(j.Stored, []string{"nats-10"}) {
		t.Fatalf("exit %d, stdout %q, stderr %q", code, so, se)
	}
}

func mustPublics(t *testing.T, ks *ctlkeys.Authority) map[string]string {
	t.Helper()
	m, err := ks.EndpointPublics()
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// rawErr keeps the line breaks of stderr in the test: the harness otherwise unfolds it.
func rawErr(t *testing.T) {
	t.Helper()
	prev := rawStderr
	rawStderr = true
	t.Cleanup(func() { rawStderr = prev })
}

func TestCreateUnderPolicyPrintsWarnings(t *testing.T) {
	rawErr(t)
	s := newShowEnv(t, true)
	s.state(3, 0, policyapply.StateApplied)
	fake := useFakeCreate(t, s)
	fake.warnings = []string{"warning: group dev is in no rule", "hint: add a rule", "warning: the account is 91% full"}
	out := t.TempDir()
	_, file, _ := epKey(t, out, "k")
	so, se, code := s.run("endpoint", "create", testenvOwnerAddr("dev", "w"), "--out", filepath.Join(out, "k.join"), "--public-key", file)
	if code != 0 {
		t.Fatalf("exit %d, stderr %q", code, se)
	}
	// 3b: warning: and hint: lines go to stderr, the join-file lines to stdout.
	if se != "warning: group dev is in no rule\nhint: add a rule\nwarning: the account is 91% full\n" {
		t.Errorf("stderr %q", se)
	}
	if strings.Contains(so, "warning:") || strings.Contains(so, "hint:") {
		t.Errorf("stdout carries warnings: %q", so)
	}
}

const operatorStop = `not applied: under a policy, create needs the operator key; nothing was changed
  no operator key in %s
  on your own servers, add "operator_key" to your setup file
  (a hosted account has no policy: the provider holds that key)
hint: mashctl init --config FILE
`

// The operator key is missing: the revocation of a given or staged key cannot be looked up either (the real lookup
// needs it), and the user gets REQ-010's refusal, not the lookup's error.
func TestCreateUnderPolicyWithoutOperatorKeyStops(t *testing.T) {
	for _, staged := range []bool{false, true} {
		t.Run(map[bool]string{false: "public key", true: "staged key"}[staged], func(t *testing.T) {
			s := newShowEnv(t, true)
			s.state(3, 0, policyapply.StateApplied)
			if err := os.Remove(filepath.Join(s.env["MASH_KEYS_DIR"], "operator.nk")); err != nil {
				t.Fatal(err)
			}
			fake := &fakeCreateEngine{ks: s.keys()}
			prev := policyCreateConnect
			policyCreateConnect = func(context.Context, config.Config) (createEngine, error) { return fake, nil }
			t.Cleanup(func() { policyCreateConnect = prev })
			read := keyRevokedAt
			keyRevokedAt = realKeyRevokedAt
			t.Cleanup(func() { keyRevokedAt = read })
			out := t.TempDir()
			pub, file, _ := epKey(t, out, "k")
			join := filepath.Join(out, "k.join")
			args := []string{"endpoint", "create", testenvOwnerAddr("dev", "noop"), "--out", join}
			if staged {
				var err error
				if pub, _, _, err = epStageKey(join + ".pending"); err != nil {
					t.Fatal(err)
				}
			} else {
				args = append(args, "--public-key", file)
			}
			_, se, code := s.run(args...)
			if want := operatorStopIn(s); code != 1 || unkept(se) != want {
				t.Fatalf("exit %d, stderr:\n%q\nwant:\n%q", code, se, want)
			}
			if len(fake.calls) != 0 {
				t.Error("the engine was asked")
			}
			if _, err := os.Lstat(join); err == nil {
				t.Errorf("%s was written", join)
			}
			if _, err := os.Lstat(join + ".pending"); (err == nil) != staged {
				t.Errorf("staged key present = %v", err == nil)
			}
			if _, found, _ := s.adminOf().IssuedByKey(context.Background(), pub); found {
				t.Error("an issue record was written")
			}
		})
	}
}

// operatorStopIn is operatorStop with s's key folder in it.
func operatorStopIn(s *showEnv) string {
	dir := s.env["MASH_KEYS_DIR"]
	if len(dir) > 59 { // the path goes on a line of its own when the line would pass 80 columns
		return strings.Replace(operatorStop, "no operator key in %s", "no operator key in\n  "+dir, 1)
	}
	return strings.Replace(operatorStop, "no operator key in %s", "no operator key in "+dir, 1)
}

// A dry run refuses what the real run of create and reissue refuses for the policy, in the same words.
func TestDryRunUnderPolicyRefusesAsTheRealRunDoes(t *testing.T) {
	for _, tc := range []struct {
		name, verb string
		setup      func(t *testing.T, s *showEnv)
	}{
		{"create, first apply pending", "create", func(_ *testing.T, s *showEnv) { s.state(0, 1, policyapply.StatePartial) }},
		{"create, bucket unset", "create", func(_ *testing.T, s *showEnv) { delete(s.env, policyapply.PolicyBucketEnv) }},
		{"create, no operator key", "create", func(t *testing.T, s *showEnv) {
			if err := os.Remove(filepath.Join(s.env["MASH_KEYS_DIR"], "operator.nk")); err != nil {
				t.Fatal(err)
			}
		}},
		{"reissue, first apply pending", "reissue", func(_ *testing.T, s *showEnv) { s.state(0, 1, policyapply.StatePartial) }},
		{"reissue, bucket unset", "reissue", func(_ *testing.T, s *showEnv) { delete(s.env, policyapply.PolicyBucketEnv) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newShowEnv(t, true)
			useFakeCreate(t, s)
			out := t.TempDir()
			addr := ad("dry").String()
			if tc.verb == "reissue" { // the endpoint exists before the policy does
				_, oldFile, _ := epKey(t, out, "old")
				if _, se, code := s.run("endpoint", "create", addr, "--out", filepath.Join(out, "old.join"), "--public-key", oldFile); code != 0 {
					t.Fatalf("create: %q", se)
				}
			}
			if !strings.Contains(tc.name, "pending") {
				s.state(3, 0, policyapply.StateApplied)
			}
			tc.setup(t, s)
			_, file, _ := epKey(t, out, "k")
			args := []string{"endpoint", tc.verb, addr, "--out", filepath.Join(out, "k.join"), "--public-key", file}
			_, real, realCode := s.run(args...)
			so, dry, code := s.run(append(args, "--dry-run")...)
			if realCode != 1 || code != 1 || dry != real {
				t.Errorf("real: exit %d, stderr %q\ndry: exit %d, stdout %q, stderr %q", realCode, real, code, so, dry)
			}
		})
	}
}

func TestCreateUnderPolicyStops(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want []string // substrings of stderr
		keep bool     // the staged key is kept
	}{
		{"partial write", &policyapply.PartialWriteError{Took: []string{"nats1"}, NotTook: map[string]string{"nats2": "timed out after 10s"},
			URLs: map[string]string{"nats1": "tls://nats1:4222", "nats2": "tls://nats2:4222"}},
			[]string{"error: ", ": written to 1 of 2 servers; no credential issued, so it cannot connect yet", "\n  tls://nats1:4222  written\n",
				"\n  tls://nats2:4222  write failed: timed out after 10s\n", "\n  its key takes room on nats1 until the create is finished or deleted\n",
				"\nhint: when nats2 answers, finish it: mashctl endpoint create "}, true},
		{"partial write, two servers missed", &policyapply.PartialWriteError{Took: []string{"nats1"}, NotTook: map[string]string{"nats2": "timed out", "nats3": "refused"}},
			[]string{"\nhint: when nats2, nats3 answer, finish it: mashctl endpoint create "}, true},
		{"no policy file kept", policyapply.ErrNoReceivedInForce,
			[]string{"not applied: ", "the policy file in force is not kept; nothing was changed", "hint: apply the policy file again: mashctl policy apply FILE"}, false},
		{"generation moved", &engine.CreateMovedError{Expected: 3, Now: 4},
			[]string{"not applied: generation 4 was applied by another run; nothing was changed"}, false},
		{"pending", &engine.CreatePendingError{Generation: 4},
			[]string{"is pending, not on every server; nothing was changed", "hint: mashctl policy apply --finish"}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := newShowEnv(t, true)
			s.state(3, 0, policyapply.StateApplied)
			fake := useFakeCreate(t, s)
			fake.err = c.err
			out := t.TempDir()
			pub, file, _ := epKey(t, out, "k")
			join := filepath.Join(out, "k.join")
			_, se, code := s.run("endpoint", "create", testenvOwnerAddr("dev", "stop"), "--out", join, "--public-key", file)
			if code != 1 {
				t.Fatalf("exit %d, stderr %q", code, se)
			}
			flat := strings.Join(strings.Fields(se), " ") // the text folds at 80 columns
			for _, w := range c.want {
				if !strings.Contains(se, w) && !strings.Contains(flat, strings.Join(strings.Fields(w), " ")) {
					t.Errorf("stderr lacks %q:\n%s", w, se)
				}
			}
			if _, err := os.Lstat(join); err == nil {
				t.Error("a creds file was written")
			}
			if _, found, _ := s.adminOf().IssuedByKey(context.Background(), pub); found {
				t.Error("an issue record was written: a credential was issued")
			}
			if fake.closed != 1 {
				t.Errorf("engine closed %d times", fake.closed)
			}
		})
	}
}

// Without --public-key the key is staged: it is removed when nothing was changed and kept for the rerun after a partial write.
func TestCreateUnderPolicyStagedKey(t *testing.T) {
	for _, partial := range []bool{false, true} {
		s := newShowEnv(t, true)
		s.state(3, 0, policyapply.StateApplied)
		fake := useFakeCreate(t, s)
		fake.err = &engine.CreatePendingError{Generation: 4}
		if partial {
			fake.err = &policyapply.PartialWriteError{Took: []string{"nats1"}, NotTook: map[string]string{"nats2": "down"}}
		}
		join := filepath.Join(t.TempDir(), "k.join")
		if _, se, code := s.run("endpoint", "create", testenvOwnerAddr("dev", "stg"), "--out", join); code != 1 {
			t.Fatalf("exit %d, stderr %q", code, se)
		}
		_, err := os.Lstat(join + ".pending")
		if partial != (err == nil) {
			t.Errorf("partial %v: staged key present = %v", partial, err == nil)
		}
		if _, err := os.Lstat(join); err == nil {
			t.Error("a join file was written")
		}
	}
}

func TestCreateWithPolicySwitchOnAndBucketUnsetIsRefused(t *testing.T) {
	s := newShowEnv(t, true)
	s.state(3, 0, policyapply.StateApplied)
	fake := useFakeCreate(t, s)
	delete(s.env, policyapply.PolicyBucketEnv)
	out := t.TempDir()
	pub, file, _ := epKey(t, out, "k")
	_, se, code := s.run("endpoint", "create", testenvOwnerAddr("dev", "nob"), "--out", filepath.Join(out, "k.join"), "--public-key", file)
	if code != 1 || se != "error: policy is on but MASH_POLICY_BUCKET is not set; nothing was changed\n" {
		t.Fatalf("exit %d, stderr %q", code, se)
	}
	if len(fake.calls) != 0 {
		t.Error("the engine was asked")
	}
	if _, found, _ := s.adminOf().IssuedByKey(context.Background(), pub); found {
		t.Error("an issue record was written")
	}
}

func TestCreateWithSwitchOffIsUnchanged(t *testing.T) {
	s := newShowEnv(t, true)
	s.state(3, 0, policyapply.StateApplied)
	fake := useFakeCreate(t, s)
	delete(s.env, "MASH_FEATURES")
	fakeRevoke(t, nil)
	out := t.TempDir()
	pub, file, _ := epKey(t, out, "k")
	join := filepath.Join(out, "k.join")
	so, se, code := s.run("endpoint", "create", testenvOwnerAddr("dev", "off"), "--out", join, "--public-key", file)
	if code != 0 || !strings.HasPrefix(so, "Created endpoint ") {
		t.Fatalf("exit %d, stdout %q, stderr %q", code, so, se)
	}
	if len(fake.calls) != 0 {
		t.Error("the engine was asked")
	}
	if g := issuedGen(t, s, pub); g != 0 {
		t.Errorf("generation = %d, want 0", g)
	}
	if uc := joinUserClaims(t, join); uc.HasEmptyPermissions() || len(uc.Pub.Allow) == 0 {
		t.Errorf("the legacy credential carries its permissions: empty permissions %v, pub %v", uc.HasEmptyPermissions(), uc.Pub.Allow)
	}
}

// Under a policy the address checks run before anything is written to the account: each refusal is the one the create
// gives without a policy, and the engine is never asked.
func TestCreateUnderPolicyRefusesBeforeTheWrite(t *testing.T) {
	cases := []struct {
		name  string
		setup func(t *testing.T, s *showEnv, out, addr string) (keyFile string)
		want  string // of the message
	}{
		{"retired address", func(t *testing.T, s *showEnv, out, addr string) string {
			s.seed(ad("ret"))
			s.killedDelete(ad("ret"), store.RetiredFinal)
			_, f, _ := epKey(t, out, "k")
			return f
		}, "was deleted and its address cannot be used again"},
		{"address taken by another key", func(t *testing.T, s *showEnv, out, addr string) string {
			s.seed(ad("ret"))
			_, f, _ := epKey(t, out, "k")
			return f
		}, "already exists"},
		{"public key already issued", func(t *testing.T, s *showEnv, out, addr string) string {
			pub, f, _ := epKey(t, out, "k")
			if err := s.adminOf().RecordIssuedChecked(context.Background(), store.Issued{PublicKey: pub, Address: ad("other").Flat(), Owner: testenv.Owner,
				Kind: store.IssuedEndpoint, Tags: []string{}, Purpose: store.PurposeIssue}); err != nil {
				t.Fatal(err)
			}
			return f
		}, "was already issued to another address"},
		{"no room in the key's issue record", func(t *testing.T, s *showEnv, out, addr string) string {
			pub, f, _ := epKey(t, out, "k")
			s.noRoomKey(ad("ret"), pub, true)
			return f
		}, "has no room for another entry"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := newShowEnv(t, true)
			s.state(3, 0, policyapply.StateApplied)
			fake := useFakeCreate(t, s)
			out := t.TempDir()
			addr := ad("ret").String()
			file := c.setup(t, s, out, addr)
			join := filepath.Join(out, "k.join")
			args := []string{"endpoint", "create", addr, "--out", join, "--public-key", file}
			_, se, code := s.run(args...)
			if code != 1 || !strings.Contains(flat(se), c.want) {
				t.Fatalf("exit %d, stderr %q, want %q", code, se, c.want)
			}
			if len(fake.calls) != 0 || fake.finished != 0 {
				t.Fatalf("the account write ran: %v", fake.calls)
			}
			// the same refusal without a policy
			feat := s.env["MASH_FEATURES"]
			delete(s.env, "MASH_FEATURES")
			_, se0, code0 := s.run(args...)
			s.env["MASH_FEATURES"] = feat
			if code0 != 1 || se0 != se {
				t.Errorf("with policy %q, without %q (exit %d)", se, se0, code0)
			}
			if _, err := os.Lstat(join); err == nil {
				t.Error("a join file was written")
			}
		})
	}
}

// A refused create leaves no staged key behind (nothing was written to a server, so no rerun needs it).
func TestCreateUnderPolicyRefusalRemovesStagedKey(t *testing.T) {
	s := newShowEnv(t, true)
	s.state(3, 0, policyapply.StateApplied)
	fake := useFakeCreate(t, s)
	s.seed(ad("ret"))
	s.killedDelete(ad("ret"), store.RetiredFinal)
	join := filepath.Join(t.TempDir(), "k.join")
	_, se, code := s.run("endpoint", "create", ad("ret").String(), "--out", join)
	if code != 1 {
		t.Fatalf("exit %d, stderr %q", code, se)
	}
	if len(fake.calls) != 0 {
		t.Error("the account write ran")
	}
	if _, err := os.Lstat(join + ".pending"); err == nil {
		t.Error("the staged key was left as .pending after a permanent refusal")
	}
}

// A refusal that comes after the account write (a race for the address) is permanent too: the staged key goes.
func TestCreateUnderPolicyLateRefusalRemovesStagedKey(t *testing.T) {
	s := newShowEnv(t, true)
	s.state(3, 0, policyapply.StateApplied)
	useFakeCreate(t, s)
	prev := enrollCreate
	enrollCreate = func(context.Context, enroll.Deps, enroll.Request) (enroll.Result, error) {
		return enroll.Result{}, &enroll.Refusal{Code: enroll.CodeAddressTaken, Msg: "taken"}
	}
	t.Cleanup(func() { enrollCreate = prev })
	join := filepath.Join(t.TempDir(), "k.join")
	if _, se, code := s.run("endpoint", "create", testenvOwnerAddr("dev", "late"), "--out", join); code != 1 {
		t.Fatalf("exit %d, stderr %q", code, se)
	}
	if _, err := os.Lstat(join + ".pending"); err == nil {
		t.Error("the staged key was left as .pending")
	}
}

var partialErr = &policyapply.PartialWriteError{
	Took:    []string{"tls://nats1.example.internal:4222"},
	NotTook: map[string]string{"tls://nats2.example.internal:4222": "timed out", "tls://nats3.example.internal:4222": "timed out"},
}

// The JSON of a partial write: the error field is the sentence, with no "error: " in it, and the hint is one command.
func TestCreateUnderPolicyPartialJSON(t *testing.T) {
	s := newShowEnv(t, true)
	s.state(3, 0, policyapply.StateApplied)
	fake := useFakeCreate(t, s)
	fake.err = partialErr
	out := t.TempDir()
	_, file, _ := epKey(t, out, "k")
	so, _, code := s.run("endpoint", "create", testenvOwnerAddr("dev", "pj"), "--out", filepath.Join(out, "k.join"), "--public-key", file, "--json")
	if code != 1 {
		t.Fatalf("exit %d", code)
	}
	var got struct{ Error, Hint string }
	if err := json.Unmarshal([]byte(so), &got); err != nil {
		t.Fatalf("%v: %q", err, so)
	}
	if strings.Contains(got.Error, "error:") || strings.Contains(got.Error, ";  ") || !strings.Contains(got.Error, "written to 1 of 3 servers") {
		t.Errorf("error field %q", got.Error)
	}
	if strings.Contains(got.Hint, "\n") || !strings.Contains(got.Hint, ": mashctl endpoint create ") {
		t.Errorf("hint field %q", got.Hint)
	}
}

// The hint of a partial write is under 80 columns, the command to type on a line of its own.
func TestCreateUnderPolicyPartialHintFolds(t *testing.T) {
	rawErr(t)
	s := newShowEnv(t, true)
	s.state(3, 0, policyapply.StateApplied)
	fake := useFakeCreate(t, s)
	fake.err = partialErr
	out := t.TempDir()
	_, file, _ := epKey(t, out, "k")
	_, se, code := s.run("endpoint", "create", testenvOwnerAddr("dev", "ph"), "--out", filepath.Join(out, "k.join"), "--public-key", file)
	if code != 1 {
		t.Fatalf("exit %d", code)
	}
	lines := strings.Split(strings.TrimRight(se, "\n"), "\n")
	at := -1
	for i, l := range lines {
		if strings.HasPrefix(l, "  mashctl endpoint create ") {
			at = i
		}
	}
	if at < 1 || !strings.HasPrefix(lines[at-1], "  ") && !strings.HasPrefix(lines[at-1], "hint: ") {
		t.Fatalf("the command is not on a line of its own:\n%q", se)
	}
	for _, l := range lines[:at] {
		if n := utf8.RuneCountInString(l); n > 80 {
			t.Errorf("line of %d columns: %q", n, l)
		}
	}
	if !strings.Contains(se, "nats2.example.internal:4222, tls://nats3") {
		t.Errorf("the hint does not name both servers:\n%s", se)
	}
}

// A refusal over the account record names what differs and what to run, in lines under 80 columns.
func TestCreateWriteErrorNamesWhatDiffers(t *testing.T) {
	addr, err := sap.ParseAddress(testenvOwnerAddr("dev", "bob"))
	if err != nil {
		t.Fatal(err)
	}
	const again = "mashctl endpoint create again"
	differs := []string{"acme.dev.a: its scoped key is missing", "user key UABCDEFG...: the revocation is gone or dated earlier"}
	var out, errb bytes.Buffer
	if code := epReport(&out, &errb, createWriteError(addr, &engine.CreateRecordError{Differs: differs}, again, lostKeyWay{}), false); code != 1 {
		t.Fatalf("exit %d", code)
	}
	for _, want := range append(differs, "not applied: "+addr.String(), "nothing was changed", "mashctl policy show", "  "+again) {
		if !strings.Contains(errb.String(), want) {
			t.Errorf("no %q in:\n%s", want, errb.String())
		}
	}
	for _, l := range strings.Split(errb.String(), "\n") {
		if utf8.RuneCountInString(l) >= 80 {
			t.Errorf("line of %d columns: %q", utf8.RuneCountInString(l), l)
		}
	}
}

// Lost revocations alone have a way out, which the stop names (#3029); with another difference they do not.
func TestCreateWriteErrorOverLostRevocations(t *testing.T) {
	addr, err := sap.ParseAddress(testenvOwnerAddr("dev", "bob"))
	if err != nil {
		t.Fatal(err)
	}
	const again = "mashctl endpoint create again"
	differs := []string{"user key UABCDEFG...: the revocation is gone or dated earlier"}
	for _, only := range []bool{true, false} {
		var out, errb bytes.Buffer
		if code := epReport(&out, &errb, createWriteError(addr, &engine.CreateRecordError{Differs: differs, OnlyRevocations: only}, again, lostKeyWay{}), false); code != 1 {
			t.Fatalf("exit %d", code)
		}
		if got := strings.Contains(errb.String(), "mashctl endpoint reissue ADDRESS"); got != only {
			t.Errorf("only revocations %v:\n%s", only, errb.String())
		}
		for _, l := range strings.Split(errb.String(), "\n") {
			if utf8.RuneCountInString(l) >= 80 {
				t.Errorf("line of %d columns: %q", utf8.RuneCountInString(l), l)
			}
		}
	}
}

// An endpoint in force without its committed key is refused in one sentence, with the step that mends it.
func TestCreateWriteErrorNamesTheKeyStore(t *testing.T) {
	addr, err := sap.ParseAddress(testenvOwnerAddr("dev", "bob"))
	if err != nil {
		t.Fatal(err)
	}
	const again = "mashctl endpoint create again"
	for missing, want := range map[bool]string{true: "is not in the key store", false: "is not the one the policy in force names"} {
		var b *epBare
		if !errors.As(createWriteError(addr, &engine.CreateKeyError{Missing: missing}, again,
			lostKeyWay{recorded: true, delete: "mashctl endpoint delete " + addr.String(), apply: "mashctl policy apply FILE"}), &b) {
			t.Fatal("not an epBare")
		}
		if len(b.lines) != 1 || !strings.HasPrefix(b.lines[0], "not applied: "+addr.String()+": ") ||
			!strings.Contains(b.lines[0], want) || !strings.HasSuffix(b.lines[0], "; nothing was changed") {
			t.Errorf("lines %q", b.lines)
		}
		for _, want := range []string{"\n  endpoints/" + addr.String() + ".nk\n", "\n  " + again + "\n",
			"\n  mashctl endpoint delete " + addr.String() + "\n", "\n  mashctl policy apply FILE"} {
			if !strings.Contains(b.hint, want) {
				t.Errorf("no %q in hint %q", want, b.hint)
			}
		}
		for _, l := range strings.Split("hint: "+b.hint, "\n") {
			if utf8.RuneCountInString(l) >= 80 {
				t.Errorf("line of %d columns: %q", utf8.RuneCountInString(l), l)
			}
		}
	}
}

// With no directory record the only repair named is the restore.
func TestCreateWriteErrorLostKeyWithNoRecord(t *testing.T) {
	addr, err := sap.ParseAddress(testenvOwnerAddr("dev", "bob"))
	if err != nil {
		t.Fatal(err)
	}
	var b *epBare
	way := lostKeyWay{delete: "mashctl endpoint delete x", apply: "mashctl policy apply FILE"}
	if !errors.As(createWriteError(addr, &engine.CreateKeyError{Missing: true}, "mashctl endpoint create again", way), &b) {
		t.Fatal("not an epBare")
	}
	if strings.Contains(b.hint, "endpoint delete") || strings.Contains(b.hint, "policy apply") || !strings.HasSuffix(b.hint, "\n  mashctl endpoint create again") {
		t.Errorf("hint %q", b.hint)
	}
}

// The key folder and the server names of a create's stops are measured in terminal cells.
func TestCreateUnderPolicyStopsCountCells(t *testing.T) {
	store := t.TempDir()
	if err := os.Chmod(store, 0o700); err != nil {
		t.Fatal(err)
	}
	ks, err := ctlkeys.Open(store, "")
	if err != nil {
		t.Fatal(err)
	}
	dir := "/" + strings.Repeat("鍵", 32)
	wideOnly(t, "  no operator key in "+dir)
	var bare *epBare
	if err := policyCreateStop(config.Config{}, func(string) string { return dir }, ks); !errors.As(err, &bare) {
		t.Fatalf("policyCreateStop: %v", err)
	}
	if got := strings.Join(bare.lines, "\n"); !strings.Contains(got, "\n  no operator key in\n  "+dir+"\n") {
		t.Errorf("the folder is not on a line of its own: %q", got)
	}

	addr, err := sap.ParseAddress("acme.demo.bob")
	if err != nil {
		t.Fatal(err)
	}
	const again = "mashctl endpoint create"
	server := strings.Repeat("東", 20)
	wideOnly(t, "hint: when "+server+" answers, finish it: "+again)
	bare = nil
	if err := createWriteError(addr, &policyapply.PartialWriteError{NotTook: map[string]string{server: "timed out"}}, again, lostKeyWay{}); !errors.As(err, &bare) {
		t.Fatalf("createWriteError: %v", err)
	}
	if want := "when " + server + " answers, finish it:\n  " + again; bare.hint != want {
		t.Errorf("hint %q, want %q", bare.hint, want)
	}
}

// REQ-011: a create whose record no server applied names the likely cause, the repair and the order of it.
func TestCreateUnderPolicyRejectedByEveryServer(t *testing.T) {
	rawErr(t)
	s := newShowEnv(t, true)
	s.state(3, 0, policyapply.StateApplied)
	fake := useFakeCreate(t, s)
	fake.err = &engine.CreateMayBeWrittenError{Err: &policyapply.PartialWriteError{KeptPrevious: true,
		Took:    []string{"n3"},
		NotTook: map[string]string{"n1": "applies another record (jti ABCDEFGH)", "n2": "applies another record (jti ABCDEFGH)"},
		URLs:    map[string]string{"n1": "tls://nats1:4222"}}}
	out := t.TempDir()
	_, file, _ := epKey(t, out, "k")
	addr := testenvOwnerAddr("dev", "rj")
	args := []string{"endpoint", "create", addr, "--out", filepath.Join(out, "k.join"), "--public-key", file}
	_, se, code := s.run(args...)
	if code != 1 {
		t.Fatalf("exit %d", code)
	}
	for _, want := range []string{
		"error: no server applied the account record mashctl pushed; it is not in force\n",
		"  " + addr + ": no credential issued\n",
		"  tls://nats1:4222  still applies the record before this write\n",
		"  n2  still applies the record before this write\n",
		"  n3  has not loaded the account; it stores that record\n",
		"  the likely cause: the key in the key store is not the operator key\n",
		"  do not restart a server before the repair: it would load that record\n  and refuse every endpoint of the account\n",
		"operator.nk\n  with the operator key\nhint: mashctl endpoint create " + addr,
	} {
		if !strings.Contains(se, want) {
			t.Errorf("stderr lacks %q:\n%s", want, se)
		}
	}
	again := "mashctl endpoint create " + addr + " --out " + shellQuote(filepath.Join(out, "k.join")) + " --public-key " + shellQuote(file) + " --json"
	so, _, code := s.run(append(args, "--json")...)
	var got struct{ Error, Hint string }
	if err := json.Unmarshal([]byte(so), &got); err != nil || code != 1 {
		t.Fatalf("exit %d, %v: %q", code, err, so)
	}
	if !strings.Contains(got.Error, "do not restart a server before the repair") || !strings.Contains(got.Error, "with the operator key") || got.Hint != again {
		t.Errorf("json %+v", got)
	}
}
