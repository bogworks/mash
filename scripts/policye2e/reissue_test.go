//go:build e2e

package policye2e

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/nats-io/jwt/v2"
	"github.com/nats-io/nats.go"

	"github.com/bogworks/mash/internal/ctlkeys"
)

// readRevocationTimes is the revocation list of the account JWT the servers hold: user public key -> the time (unix
// seconds) its revocation covers credentials issued up to.
func (d *deployment) readRevocationTimes(ctx context.Context, t *testing.T) map[string]int64 {
	t.Helper()
	v := d.driver(ctx, t)
	tok, err := v.res.Lookup(ctx, v.account)
	if err != nil {
		t.Fatalf("read the account JWT: %v", err)
	}
	ac, err := jwt.DecodeAccountClaims(tok)
	if err != nil {
		t.Fatalf("decode the account JWT: %v", err)
	}
	m := map[string]int64{}
	for k, ts := range ac.Revocations {
		m[k] = ts
	}
	return m
}

// loseRevocation writes the account as another tool would that worked from an older copy of it: as the servers hold it,
// without the revocation of user.
func (d *deployment) loseRevocation(ctx context.Context, t *testing.T, user string) {
	t.Helper()
	v := d.driver(ctx, t)
	tok, err := v.res.Lookup(ctx, v.account)
	if err != nil {
		t.Fatalf("read the account JWT: %v", err)
	}
	ac, err := jwt.DecodeAccountClaims(tok)
	if err != nil {
		t.Fatalf("decode the account JWT: %v", err)
	}
	if _, had := ac.Revocations[user]; !had {
		t.Fatalf("the user key %s is not revoked", user)
	}
	delete(ac.Revocations, user)
	op, _, err := v.ks.Operator()
	if err != nil {
		t.Fatalf("the operator key: %v", err)
	}
	defer op.Wipe()
	if tok, err = ac.Encode(op); err != nil {
		t.Fatal(err)
	}
	if _, err := v.cl.Push(ctx, tok, nil); err != nil {
		t.Fatalf("push the account JWT: %v", err)
	}
	time.Sleep(2 * time.Second) // the server applies it
	step(t, "another writer pushed the account without the revocation of %s", user)
}

// sameRevocations reports every revocation of before that after lacks or has at another time.
func sameRevocations(t *testing.T, before, after map[string]int64, what string) {
	t.Helper()
	for k, ts := range before {
		if got, ok := after[k]; !ok || got != ts {
			t.Errorf("the revocation of %s was removed or changed by %s: time %d -> %d", k, what, ts, got)
		}
	}
}

// timedReissue runs `mashctl endpoint reissue addr args...` like timedDelete does (no receipt entry of its own; the
// caller records the ones it chooses) and says how long it took.
func (d *deployment) timedReissue(ctx context.Context, addr string, args ...string) (result, time.Duration) {
	e := append(d.adminEnv(), "MASH_FEATURES=policy", "MASH_POLICY_BUCKET="+policyBucketPattern())
	cctx, cancel := context.WithTimeout(ctx, createBound)
	defer cancel()
	c := host{name: "mash-a"}.cmd(cctx, e, append([]string{ctlPolicy, "endpoint", "reissue", addr}, args...)...)
	var buf bytes.Buffer
	c.Stdout, c.Stderr = &buf, &buf
	start := time.Now()
	err := c.Run()
	took := time.Since(start)
	rc := 0
	if err != nil {
		rc = exitCode(err)
		if _, ok := err.(*exec.ExitError); !ok {
			buf.WriteString("\n" + err.Error() + "\n")
		}
	}
	return result{Out: buf.String(), RC: rc}, took
}

// Extra coverage for the last sentence of AT-018 and for REQ-010 (not a counted scenario): an endpoint reissued under
// a policy through the real `mashctl endpoint reissue`. Without the operator key it stops and changes nothing; with it,
// the new credential is signed by the endpoint's scoped key, the old credential is refused on connect and the new one
// works, the account gains exactly one revocation (the old user key) and no signing key or template moves, and no other
// endpoint is disconnected. A MIGRATED endpoint (design), whose key already carries the migration's older revocation, is
// reissued too: its revocation time is raised, its pre-reissue credential is refused on connect and the new one works.
// The run records how long a reissue takes.
//
// AT-012 is only half shown here: this deployment has no foreign key, template or claim, so the test shows that mash's
// own keys and templates are unchanged; that a foreign scoped key survives byte for byte is the unit test
// TestRevokeUserAddsOnlyTheRevocation (internal/policyserve).
//
// The test makes its own deployment, set up as TestE2EDeleteUnderPolicy sets up its own. build is the bystander; gus
// (created under the policy) and design (migrated) are the endpoints reissued.
func TestE2EReissueUnderPolicy(t *testing.T) {
	recordExtra(t)
	d := newDeployment(t, "reissue", t.Cleanup)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Hour)
	t.Cleanup(cancel)

	// 1. migrated, a policy applied, design and build online, gus created and serving.
	d.migrate(ctx, t)
	v := d.driver(ctx, t)
	file := filepath.Join(d.dir, "policy1.json")
	doc := groupDoc(devToDev(), nil)
	if err := os.WriteFile(file, doc, 0o600); err != nil {
		t.Fatal(err)
	}
	note("policy file policy1.json:\n```\n%s\n```", doc)
	wantOut(t, "apply", d.policyCtl(ctx, nil, "apply", file), 0, "applied: generation 1 is in force")
	d.wantShown(ctx, t, 1, 0)
	d.waitOnline(ctx, t, design, build)
	servers := len(v.urls)
	step(t, "the deployment has %d NATS server(s)", servers)

	base := d.readAccount(ctx, t)
	wantOut(t, "create "+gus, d.policyCtlRaw(ctx, "endpoint", "create", gus), 0, "created "+gus+" on")
	credsFile := filepath.Join(d.mash, gus+".creds")
	if err := d.ep.putFile(ctx, credsFile, d.epCreds(gus), 0o600); err != nil {
		t.Fatal(err)
	}
	d.startServe(ctx, t, gus)
	d.waitOnline(ctx, t, gus)
	cids := d.stableCids(ctx, t, design, build, gus)
	step(t, "design, build and %s are connected under generation 1; connection ids: design %v, build %v, gus %v", gus, cids[design], cids[build], cids[gus])
	d.expectMail(ctx, t, gus, design)
	d.expectMail(ctx, t, design, build)

	withGus := d.readAccount(ctx, t)
	var scoped string
	for k := range withGus.keys {
		if _, had := base.keys[k]; !had {
			scoped = k
		}
	}
	if scoped == "" || len(withGus.keys) != len(base.keys)+1 {
		t.Fatalf("the account has %d signing keys after the create, want %d (exactly one new)", len(withGus.keys), len(base.keys)+1)
	}
	oldRaw, err := os.ReadFile(credsFile)
	if err != nil {
		t.Fatalf("no creds file after the create: %v", err)
	}
	oc, err := credsClaims(oldRaw)
	if err != nil {
		t.Fatalf("decode the creds: %v", err)
	}
	oldUser := oc.Subject
	revBefore := d.readRevocationTimes(ctx, t)
	if revBefore[oldUser] != 0 {
		t.Fatalf("the user key %s is revoked before the reissue", oldUser)
	}
	step(t, "before the reissue: %d signing keys, %d revocation(s), jti %s; %s's scoped key %s, its user key %s", len(withGus.keys), len(revBefore), withGus.jti, gus, scoped, oldUser)

	// 2. without the operator key.
	keyDir, err := ctlkeys.DirFor(v.cfg, func(string) string { return "" }) // mashctl runs with only MASH_CONFIG_DIR set
	if err != nil {
		t.Fatal(err)
	}
	opKey := filepath.Join(keyDir, "operator.nk")
	aside := filepath.Join(d.dir, "operator.nk.aside")
	if _, err := os.Stat(opKey); err != nil {
		t.Fatalf("the operator key is not at %s: %v", opKey, err)
	}
	asideOut := false
	restore := func() {
		if asideOut {
			if err := os.Rename(aside, opKey); err != nil {
				t.Errorf("put the operator key back: %v", err)
				return
			}
			asideOut = false
		}
	}
	t.Cleanup(restore)
	if err := os.Rename(opKey, aside); err != nil {
		t.Fatalf("move the operator key aside: %v", err)
	}
	asideOut = true
	step(t, "the operator key is moved aside (to %s) for this step", aside)
	r := d.policyCtlRaw(ctx, "endpoint", "reissue", gus)
	restore()
	step(t, "the operator key is back in %s", keyDir)
	wantOut(t, "reissue without the operator key", r, 1, "not applied: under a policy, reissue needs the operator key; nothing was changed")
	if got, err := os.ReadFile(credsFile); err != nil || !bytes.Equal(got, oldRaw) {
		t.Errorf("the creds file %s changed or is gone after the refused reissue (err %v)", credsFile, err)
	} else {
		step(t, "the creds file is as it was")
	}
	if _, err := os.Stat(credsFile + ".pending"); err == nil {
		t.Errorf("a marker or staged key file was left by the refused reissue: %s.pending", credsFile)
	}
	a := d.readAccount(ctx, t)
	if a.jti != withGus.jti || !equalKeys(withGus.keys, a.keys) || !maps.Equal(d.readRevocationTimes(ctx, t), revBefore) {
		t.Errorf("the account changed although the reissue was refused: jti %s -> %s", withGus.jti, a.jti)
	} else {
		step(t, "nothing changed on the account: jti %s, %d signing keys, %d revocations", a.jti, len(a.keys), len(revBefore))
	}
	if got := cidsOf(d.connz(ctx, t), gus); !slices.Equal(got, cids[gus]) {
		t.Errorf("%s's connection changed after the refused reissue: %v -> %v", gus, cids[gus], got)
	}
	d.expectMail(ctx, t, gus, design) // the old credential still works
	step(t, "%s's old credential still works", gus)

	// 3. with the key.
	r, took := d.timedReissue(ctx, gus)
	recordCommand(d.policyShow("endpoint reissue "+gus), r.Out, r.RC)
	step(t, "reissue of %s took %s", gus, took.Round(time.Millisecond))
	wantOut(t, "reissue "+gus, r, 0, fmt.Sprintf("reissued %s on %d of %d servers; its old key no longer works", gus, servers, servers))

	newRaw, err := os.ReadFile(credsFile)
	if err != nil {
		t.Fatalf("no creds file after the reissue: %v", err)
	}
	nc, err := credsClaims(newRaw)
	if err != nil {
		t.Fatalf("decode the new creds: %v", err)
	}
	switch {
	case nc.Subject == oldUser:
		t.Errorf("the new credential has the old user key %s", oldUser)
	case nc.Issuer != scoped:
		t.Errorf("the new credential is issued by %s, want %s's scoped key %s", nc.Issuer, gus, scoped)
	case nc.IssuerAccount != v.account:
		t.Errorf("the new credential's issuer account is %s, want the account %s", nc.IssuerAccount, v.account)
	default:
		step(t, "the new credential (user key %s) is signed by %s's scoped key %s, issuer account is the account", nc.Subject, gus, scoped)
	}
	note("the generation stamp of the new credential (it equals the generation in force) is covered by the unit tests in internal/policy/engine and cmd/mashctl; this test asserts the issuer, which is what binds the credential to the policy")

	// The account changed by one revocation and nothing else (mash's own keys and templates; no foreign key is present).
	after := d.readAccount(ctx, t)
	if !equalKeys(withGus.keys, after.keys) {
		t.Errorf("the signing keys or their templates changed by the reissue: %d -> %d keys", len(withGus.keys), len(after.keys))
	} else {
		step(t, "the account's signing keys and scoped templates are identical (%d keys)", len(after.keys))
	}
	revAfter := d.readRevocationTimes(ctx, t)
	var gained []string
	for k := range revAfter {
		if revBefore[k] == 0 {
			gained = append(gained, k)
		}
	}
	sameRevocations(t, revBefore, revAfter, "the reissue")
	if len(gained) != 1 || gained[0] != oldUser {
		t.Errorf("the reissue added revocations %v, want exactly %s's old user key %s", gained, gus, oldUser)
	} else {
		step(t, "exactly one revocation was added, %s's old user key %s (%d -> %d); the new key %s is not revoked", gus, oldUser, len(revBefore), len(revAfter), nc.Subject)
	}
	if revAfter[nc.Subject] != 0 {
		t.Errorf("the new user key %s is revoked", nc.Subject)
	}
	d.wantShown(ctx, t, 1, 0)

	// The old credential (still the copy on the endpoint host) is refused on connect; the new one works.
	time.Sleep(5 * time.Second) // the server closes the old connection; a reconnect forced on others would show by now
	if err := d.connectAs(ctx, t, gus); !errors.Is(err, nats.ErrAuthorization) && !errors.Is(err, nats.ErrAuthRevoked) {
		t.Errorf("a connect with %s's old credential was not rejected at authentication: %v", gus, err)
	} else {
		step(t, "a fresh connect with %s's old credential is rejected: %v", gus, err)
	}
	tok := token("mail")
	if rr := d.mail(ctx, gus, design, tok); rr.RC == 0 {
		t.Errorf("send with %s's old credential exited 0: %q", gus, rr.Out)
	} else if ok, _ := d.delivered(ctx, t, design, gus, tok); ok {
		t.Errorf("mail sent with %s's old credential reached design", gus)
	} else {
		step(t, "send with %s's old credential fails (exit %d); nothing reached design", gus, rr.RC)
		note("send with the old credential:\n```\n%s\n```", rr.Out)
	}
	d.stopServe(gus)
	if err := d.ep.putFile(ctx, credsFile, d.epCreds(gus), 0o600); err != nil {
		t.Fatal(err)
	}
	d.startServe(ctx, t, gus)
	d.waitOnline(ctx, t, gus)
	d.expectMail(ctx, t, gus, design)
	d.expectMail(ctx, t, gus, build)
	step(t, "%s connects and sends with the new credential", gus)

	now := d.stableCids(ctx, t, design, build)
	for _, a := range []string{design, build} {
		if !slices.Equal(now[a], cids[a]) {
			t.Errorf("%s was reconnected by the reissue: connection ids %v -> %v", a, cids[a], now[a])
		} else {
			step(t, "%s kept its connection (ids %v): the reissue disconnected no one else", a, now[a])
		}
	}
	d.expectMail(ctx, t, design, build)

	// 4. a reissue with the key the directory already names is refused and changes nothing. This refusal comes from the
	// 0.5.x resume check, before any policy code runs: a pre-policy check, not REQ-010 evidence.
	pubFile := filepath.Join(d.dir, gus+".pub")
	if err := os.WriteFile(pubFile, []byte(nc.Subject+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	outFile := filepath.Join(d.dir, gus+".join")
	r = d.policyCtlRaw(ctx, "endpoint", "reissue", gus, "--out", outFile, "--public-key", pubFile)
	note("pre-policy check (not policy coverage): the refusal below comes from the resume check, before any policy code runs")
	wantOut(t, "reissue "+gus+" with its current public key", r, 1, "nothing would be rotated")
	if _, err := os.Stat(outFile); err == nil {
		t.Errorf("a join file was written by the refused reissue: %s", outFile)
	}
	last := d.readAccount(ctx, t)
	if last.jti != after.jti || !equalKeys(after.keys, last.keys) || !maps.Equal(d.readRevocationTimes(ctx, t), revAfter) {
		t.Errorf("the refused key_unchanged reissue changed the account: jti %s -> %s", after.jti, last.jti)
	} else {
		step(t, "the key_unchanged refusal changed nothing: jti %s, %d signing keys, %d revocations", last.jti, len(last.keys), len(revAfter))
	}

	// 5. a migrated endpoint: design's key already carries the migration's revocation, timed before the credential in use.
	// The reissue must raise that revocation (a revocation covers only credentials issued up to its time), or the
	// migrated credential would keep working.
	designOld, err := os.ReadFile(filepath.Join(d.mash, design+".creds"))
	if err != nil {
		t.Fatalf("no creds file for %s on the administrator host: %v", design, err)
	}
	dc, err := credsClaims(designOld)
	if err != nil {
		t.Fatalf("decode %s's creds: %v", design, err)
	}
	designUser := dc.Subject
	timesBefore := d.readRevocationTimes(ctx, t)
	if _, had := timesBefore[designUser]; !had {
		t.Fatalf("the migrated user key %s of %s has no revocation before the reissue; the migration should have added one", designUser, design)
	}
	step(t, "%s is migrated: its user key %s is already revoked at %d, before its credential in use", design, designUser, timesBefore[designUser])
	beforeDesign := d.readAccount(ctx, t)
	cidsB := d.stableCids(ctx, t, build)
	r, took = d.timedReissue(ctx, design)
	recordCommand(d.policyShow("endpoint reissue "+design), r.Out, r.RC)
	step(t, "reissue of the migrated %s took %s", design, took.Round(time.Millisecond))
	wantOut(t, "reissue "+design, r, 0, fmt.Sprintf("reissued %s on %d of %d servers; its old key no longer works", design, servers, servers))
	timesAfter := d.readRevocationTimes(ctx, t)
	if timesAfter[designUser] <= timesBefore[designUser] {
		t.Errorf("the revocation of %s's old key was not raised: %d -> %d", design, timesBefore[designUser], timesAfter[designUser])
	} else {
		step(t, "the revocation of %s's old key was raised: %d -> %d", design, timesBefore[designUser], timesAfter[designUser])
	}
	if len(timesAfter) != len(timesBefore) {
		t.Errorf("the number of revocations changed: %d -> %d", len(timesBefore), len(timesAfter))
	}
	if afterDesign := d.readAccount(ctx, t); !equalKeys(beforeDesign.keys, afterDesign.keys) {
		t.Errorf("the signing keys or their templates changed by the reissue of %s", design)
	}
	time.Sleep(5 * time.Second)
	if err := d.connectAs(ctx, t, design); !errors.Is(err, nats.ErrAuthorization) && !errors.Is(err, nats.ErrAuthRevoked) {
		t.Errorf("a connect with %s's pre-reissue (migrated) credential was not rejected at authentication: %v", design, err)
	} else {
		step(t, "a fresh connect with %s's pre-reissue credential is rejected: %v", design, err)
	}
	tok2 := token("mail")
	if rr := d.mail(ctx, design, build, tok2); rr.RC == 0 {
		t.Errorf("send with %s's pre-reissue credential exited 0: %q", design, rr.Out)
	} else if ok, _ := d.delivered(ctx, t, build, design, tok2); ok {
		t.Errorf("mail sent with %s's migrated credential reached build", design)
	} else {
		step(t, "send with %s's pre-reissue credential fails (exit %d); nothing reached build", design, rr.RC)
		note("send with the pre-reissue credential:\n```\n%s\n```", rr.Out)
	}
	d.stopServe(design)
	if err := d.ep.putFile(ctx, filepath.Join(d.mash, design+".creds"), d.epCreds(design), 0o600); err != nil {
		t.Fatal(err)
	}
	d.startServe(ctx, t, design)
	d.waitOnline(ctx, t, design)
	d.expectMail(ctx, t, design, build)
	d.expectMail(ctx, t, build, design)
	step(t, "%s connects and sends with the new credential", design)
	if got := d.stableCids(ctx, t, build); !slices.Equal(got[build], cidsB[build]) {
		t.Errorf("build was reconnected by the reissue of %s: %v -> %v", design, cidsB[build], got[build])
	}

	// 6. another writer of the account undoes the revocation of gus's first key, and its credential works again. The
	// reissue cancels it in its own write, and so does a delete, of an endpoint in place and of a deleted one (#2876,
	// #2880). Each write leaves the account and the ledger alike: the next policy command goes on.
	lose := func() {
		t.Helper()
		d.loseRevocation(ctx, t, oldUser)
		if err := d.connectWith(ctx, t, oldRaw); err != nil {
			t.Fatalf("%s's first credential does not work with its revocation gone: %v", gus, err)
		}
	}
	cancelled := func(what string) {
		t.Helper()
		if d.readRevocationTimes(ctx, t)[oldUser] == 0 {
			t.Errorf("%s left %s's first key %s accepted", what, gus, oldUser)
		}
		if err := d.connectWith(ctx, t, oldRaw); err == nil || !authRefused(err) {
			t.Errorf("a connect with %s's first credential after %s: %v, want it refused", gus, what, err)
		} else {
			step(t, "after %s, a connect with %s's first credential is refused: %v", what, gus, err)
		}
		d.wantShown(ctx, t, 1, 0)
		v := d.driver(ctx, t)
		held, err := v.res.Lookup(ctx, v.account)
		if err != nil {
			t.Fatalf("read the account JWT: %v", err)
		}
		if inForce, err := v.ledger.InForceJWT(); err != nil || inForce != held {
			t.Errorf("after %s the record in force is not the one the servers hold (%v)", what, err)
		} else {
			step(t, "after %s the record in force is the one the servers hold", what)
		}
	}
	lose()
	r, _ = d.timedReissue(ctx, gus)
	recordCommand(d.policyShow("endpoint reissue "+gus), r.Out, r.RC)
	wantOut(t, "reissue "+gus+" with a lost revocation", r, 0, "Cancelled an earlier key of "+gus+" again")
	cancelled("the reissue")
	lose()
	r = d.policyCtlRaw(ctx, "endpoint", "delete", gus, "--yes")
	wantOut(t, "delete "+gus+" with a lost revocation", r, 0, "Cancelled an earlier key of "+gus+" again")
	cancelled("the delete")
	d.loseRevocation(ctx, t, oldUser) // gus's scoped key is gone, so the credential is refused already; the key is not
	r = d.policyCtlRaw(ctx, "endpoint", "delete", gus)
	wantOut(t, "delete "+gus+" again with a lost revocation", r, 0, "Cancelled the key of "+gus+" again")
	cancelled("the second delete")
	d.stopServe(gus)
	// Under a policy a create refuses to write from an account record that is not the one in force.
	const next = "acme.dev.next"
	wantOut(t, "create "+next+" after them", d.policyCtlRaw(ctx, "endpoint", "create", next), 0, "created "+next+" on")

	// 7. one server down.
	t.Run("one server down", func(t *testing.T) {
		reason := fmt.Sprintf("the deployment has %d NATS server(s) and the harness records the pid of one only: no second server to stop", servers)
		step(t, "SKIPPED: one server down: %s", reason)
		t.Skip(reason)
	})
}
