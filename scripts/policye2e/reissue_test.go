//go:build e2e

package policye2e

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/bogworks/mash/internal/ctlkeys"
)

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

// Extra coverage for the last sentence of AT-018 and for AT-012 and REQ-010 (not a counted scenario): an endpoint
// reissued under a policy through the real `mashctl endpoint reissue`. Without the operator key it stops and changes
// nothing; with it, the new credential is signed by the endpoint's scoped key, the old credential is refused on connect
// and the new one works, the account gains exactly one revocation (the old user key) and no signing key or template
// moves, and no other endpoint is disconnected. A reissue with the key the directory already names is refused. The run
// records how long a reissue takes.
//
// The test makes its own deployment, set up as TestE2EDeleteUnderPolicy sets up its own. design and build stay as they
// are (build is the bystander); gus is the endpoint reissued.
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
	revBefore := d.readRevocations(ctx, t)
	if revBefore[oldUser] {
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
	if a.jti != withGus.jti || !equalKeys(withGus.keys, a.keys) || len(d.readRevocations(ctx, t)) != len(revBefore) {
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

	// AT-012: the account changed by one revocation and nothing else.
	after := d.readAccount(ctx, t)
	if !equalKeys(withGus.keys, after.keys) {
		t.Errorf("the signing keys or their templates changed by the reissue: %d -> %d keys", len(withGus.keys), len(after.keys))
	} else {
		step(t, "the account's signing keys and scoped templates are identical (%d keys)", len(after.keys))
	}
	revAfter := d.readRevocations(ctx, t)
	var gained []string
	for k := range revAfter {
		if !revBefore[k] {
			gained = append(gained, k)
		}
	}
	for k := range revBefore {
		if !revAfter[k] {
			t.Errorf("revocation %s was removed by the reissue", k)
		}
	}
	if len(gained) != 1 || gained[0] != oldUser {
		t.Errorf("the reissue added revocations %v, want exactly %s's old user key %s", gained, gus, oldUser)
	} else {
		step(t, "exactly one revocation was added, %s's old user key %s (%d -> %d); the new key %s is not revoked", gus, oldUser, len(revBefore), len(revAfter), nc.Subject)
	}
	if revAfter[nc.Subject] {
		t.Errorf("the new user key %s is revoked", nc.Subject)
	}
	d.wantShown(ctx, t, 1, 0)

	// The old credential (still the copy on the endpoint host) is refused on connect; the new one works.
	time.Sleep(5 * time.Second) // the server closes the old connection; a reconnect forced on others would show by now
	tok := token("mail")
	if rr := d.mail(ctx, gus, design, tok); !refusedAtConnect(rr) {
		t.Errorf("a connect with %s's old credential was not refused by the server: send exited %d with %q", gus, rr.RC, rr.Out)
	} else if ok, _ := d.delivered(ctx, t, design, gus, tok); ok {
		t.Errorf("mail sent with %s's old credential reached design", gus)
	} else {
		step(t, "a fresh connect with %s's old credential is refused with the server's error (exit %d); nothing reached design", gus, rr.RC)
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

	// 4. a reissue with the key the directory already names is refused and changes nothing.
	pubFile := filepath.Join(d.dir, gus+".pub")
	if err := os.WriteFile(pubFile, []byte(nc.Subject+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	outFile := filepath.Join(d.dir, gus+".join")
	r = d.policyCtlRaw(ctx, "endpoint", "reissue", gus, "--out", outFile, "--public-key", pubFile)
	wantOut(t, "reissue "+gus+" with its current public key", r, 1, "nothing would be rotated")
	if _, err := os.Stat(outFile); err == nil {
		t.Errorf("a join file was written by the refused reissue: %s", outFile)
	}
	last := d.readAccount(ctx, t)
	if last.jti != after.jti || !equalKeys(after.keys, last.keys) || len(d.readRevocations(ctx, t)) != len(revAfter) {
		t.Errorf("the refused key_unchanged reissue changed the account: jti %s -> %s", after.jti, last.jti)
	} else {
		step(t, "the key_unchanged refusal changed nothing: jti %s, %d signing keys, %d revocations", last.jti, len(last.keys), len(revAfter))
	}

	// 5. one server down.
	t.Run("one server down", func(t *testing.T) {
		reason := fmt.Sprintf("the deployment has %d NATS server(s) and the harness records the pid of one only: no second server to stop", servers)
		step(t, "SKIPPED: one server down: %s", reason)
		t.Skip(reason)
	})
}
