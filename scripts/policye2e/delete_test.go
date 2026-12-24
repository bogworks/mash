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

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/bogworks/mash/internal/ctlkeys"
	"github.com/bogworks/mash/internal/natsauth"
	"github.com/bogworks/mash/internal/sap"
)

// timedDelete runs `mashctl endpoint delete addr --yes` like timedCreate does (no receipt entry of its own; the caller
// records the ones it chooses) and says how long it took.
func (d *deployment) timedDelete(ctx context.Context, addr string) (result, time.Duration) {
	e := append(d.adminEnv(), "MASH_FEATURES=policy", "MASH_POLICY_BUCKET="+policyBucketPattern())
	cctx, cancel := context.WithTimeout(ctx, createBound)
	defer cancel()
	c := host{name: "mash-a"}.cmd(cctx, e, ctlPolicy, "endpoint", "delete", addr, "--yes")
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

// Extra coverage for AT-020 and the delete half of AT-003 and REQ-010 (not a counted scenario): an endpoint deleted
// under a policy through the real `mashctl endpoint delete`. Without the operator key it stops and changes nothing
// (--dry-run too); with it, the scoped key leaves the account, the user key is revoked, no other key or template moves,
// the endpoint's connection is closed and its old credential is refused, no other endpoint reconnects, and mail between
// the others still works. A second delete finds no endpoint and changes nothing. The run records how long a delete
// takes, for gus and for ten more endpoints created and deleted in turn.
//
// The test makes its own deployment, set up as TestE2ECreateUnderPolicy sets up its own.
func TestE2EDeleteUnderPolicy(t *testing.T) {
	recordExtra(t)
	d := newDeployment(t, "delete", t.Cleanup)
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
	d.expectMail(ctx, t, design, build) // dev -> dev
	d.expectMail(ctx, t, gus, design)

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
	raw, err := os.ReadFile(credsFile)
	if err != nil {
		t.Fatalf("no creds file after the create: %v", err)
	}
	uc, err := credsClaims(raw)
	if err != nil {
		t.Fatalf("decode the creds: %v", err)
	}
	userKey := uc.Subject
	step(t, "the account JWT before the delete: %d signing keys, jti %s; %s's scoped key %s, its user key %s", len(withGus.keys), withGus.jti, gus, scoped, userKey)
	revBefore := d.readRevocationTimes(ctx, t)
	if revBefore[userKey] != 0 {
		t.Fatalf("the user key %s is revoked before the delete", userKey)
	}
	step(t, "the account holds %d revocation(s) before the delete", len(revBefore))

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
	unchanged := func(what string) {
		t.Helper()
		a := d.readAccount(ctx, t)
		r := d.readRevocationTimes(ctx, t)
		if a.jti != withGus.jti || !equalKeys(withGus.keys, a.keys) || !maps.Equal(r, revBefore) {
			t.Errorf("the account changed although %s: jti %s -> %s, %d -> %d keys, %d -> %d revocations", what, withGus.jti, a.jti, len(withGus.keys), len(a.keys), len(revBefore), len(r))
		} else {
			step(t, "nothing changed on the account after %s: jti %s, %d signing keys, %d revocations", what, a.jti, len(a.keys), len(r))
		}
		if got, err := os.ReadFile(credsFile); err != nil || !bytes.Equal(got, raw) {
			t.Errorf("the creds file changed or is gone after %s (err %v)", what, err)
		}
		if got := cidsOf(d.connz(ctx, t), gus); !slices.Equal(got, cids[gus]) {
			t.Errorf("%s's connection changed after %s: %v -> %v", gus, what, cids[gus], got)
		} else {
			step(t, "%s still holds its connection (ids %v)", gus, got)
		}
	}
	if err := os.Rename(opKey, aside); err != nil {
		t.Fatalf("move the operator key aside: %v", err)
	}
	asideOut = true
	step(t, "the operator key is moved aside (to %s) for steps 2 and 3", aside)
	r := d.policyCtlRaw(ctx, "endpoint", "delete", gus, "--yes")
	wantOut(t, "delete without the operator key", r, 1, "not applied: under a policy, delete needs the operator key")
	unchanged("the refused delete")

	// 3. --dry-run, still without the key.
	r = d.policyCtlRaw(ctx, "endpoint", "delete", gus, "--dry-run")
	restore()
	step(t, "the operator key is back in %s", keyDir)
	wantOut(t, "delete --dry-run without the operator key", r, 0)
	unchanged("the dry run")

	// 4. with the key. This process holds a connection of its own with gus's credential across the delete: it never closes
	// it, so if it ends, the server ended it, whatever gus's serve process does.
	revoked := make(chan struct{}, 1) // the server said that it closes held because the user is revoked
	held, err := d.dialAs(ctx, t, gus, nats.ErrorHandler(func(_ *nats.Conn, _ *nats.Subscription, err error) {
		if errors.Is(err, nats.ErrAuthRevoked) {
			select {
			case revoked <- struct{}{}:
			default:
			}
		}
	}))
	if err != nil {
		t.Fatalf("connect with %s's credential before the delete: %v", gus, err)
	}
	defer held.Close()
	gusAddr, err := sap.ParseAddress(gus)
	if err != nil {
		t.Fatal(err)
	}
	inbox := gusAddr.InboxStream()
	if _, err := v.js.Stream(ctx, inbox); err != nil {
		t.Fatalf("%s's inbox stream %s before the delete: %v", gus, inbox, err)
	}
	r, took := d.timedDelete(ctx, gus)
	recordCommand(d.policyShow("endpoint delete "+gus+" --yes"), r.Out, r.RC)
	step(t, "delete of %s took %s", gus, took.Round(time.Millisecond))
	wantOut(t, "delete "+gus, r, 0, fmt.Sprintf("deleted %s on %d of %d servers; its credential no longer works", gus, servers, servers))
	// The line "it was connected; the servers closed its connection" is dropped by ruling and is not asserted.

	gone := d.readAccount(ctx, t)
	for k, sc := range withGus.keys {
		if k == scoped {
			if _, still := gone.keys[k]; still {
				t.Errorf("the scoped key %s of %s is still on the account", k, gus)
			}
			continue
		}
		if gone.keys[k] != sc {
			t.Errorf("signing key %s was changed or removed by the delete", k)
		}
	}
	for k := range gone.keys {
		if _, had := withGus.keys[k]; !had {
			t.Errorf("the delete added a signing key: %s", k)
		}
	}
	if len(gone.keys) != len(withGus.keys)-1 {
		t.Errorf("the account has %d signing keys after the delete, want %d (exactly one fewer)", len(gone.keys), len(withGus.keys)-1)
	} else {
		step(t, "the account's signing keys lost exactly %s's scoped key (%d -> %d); every other key and template is identical", gus, len(withGus.keys), len(gone.keys))
	}
	revAfter := d.readRevocationTimes(ctx, t)
	sameRevocations(t, revBefore, revAfter, "the delete")
	if revAfter[userKey] == 0 {
		t.Errorf("%s's user key %s is not in the account's revocations", gus, userKey)
	} else {
		step(t, "%s's user key %s is in the account's revocations (%d -> %d)", gus, userKey, len(revBefore), len(revAfter))
	}
	d.wantShown(ctx, t, 1, 0)

	deadline := time.Now().Add(30 * time.Second)
	for len(cidsOf(d.connz(ctx, t), gus)) > 0 && time.Now().Before(deadline) {
		time.Sleep(time.Second)
	}
	if got := cidsOf(d.connz(ctx, t), gus); len(got) > 0 {
		t.Errorf("%s still has connections %v after the delete", gus, got)
	} else {
		step(t, "%s's connection (ids %v) is gone from the server", gus, cids[gus])
	}
	for !held.IsClosed() && time.Now().Before(deadline) {
		time.Sleep(100 * time.Millisecond)
	}
	if !held.IsClosed() {
		t.Errorf("a connection this test held with %s's credential is still open after the delete", gus)
	} else {
		select {
		case <-revoked:
			step(t, "the server closed the connection this test held with %s's credential: %v", gus, nats.ErrAuthRevoked)
		case <-time.After(5 * time.Second):
			t.Errorf("the connection this test held with %s's credential closed, but not because the user is revoked: %v", gus, held.LastError())
		}
	}
	// A fresh connection with the old creds (the copy on the endpoint host: the archived marker keeps no key) is
	// rejected at authentication; a send with them delivers nothing.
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
	time.Sleep(5 * time.Second) // a reconnect forced by the delete would show by now
	now := d.stableCids(ctx, t, design, build)
	for _, a := range []string{design, build} {
		if !slices.Equal(now[a], cids[a]) {
			t.Errorf("%s was reconnected by the delete: connection ids %v -> %v", a, cids[a], now[a])
		} else {
			step(t, "%s kept its connection (ids %v): the delete reconnected no one", a, now[a])
		}
	}
	d.expectMail(ctx, t, design, build) // dev -> dev still works
	rr := d.mail(ctx, design, gus, token("mail"))
	if rr.RC == 0 {
		t.Errorf("mail design -> %s exited 0 after the delete, want it not delivered", gus)
	} else {
		step(t, "mail design -> %s is not deliverable (exit %d)", gus, rr.RC)
		note("send to the deleted address:\n```\n%s\n```", rr.Out)
	}
	if _, err := v.js.Stream(ctx, inbox); !errors.Is(err, jetstream.ErrStreamNotFound) {
		t.Errorf("%s's inbox stream %s after the delete and that send: got %v, want none", gus, inbox, err)
	} else {
		step(t, "%s's inbox stream %s is gone, so that mail was stored nowhere", gus, inbox)
	}
	if _, err := os.Stat(credsFile); err == nil {
		t.Errorf("the creds file %s is still in place after the delete", credsFile)
	}
	if _, err := os.Stat(credsFile + ".deleted"); err != nil {
		t.Errorf("the creds file was not archived as %s.deleted: %v", credsFile, err)
	} else {
		step(t, "the creds file is archived as %s.deleted", filepath.Base(credsFile))
	}
	d.stopServe(gus)

	// 5. the same command again.
	r = d.policyCtlRaw(ctx, "endpoint", "delete", gus, "--yes")
	wantOut(t, "delete "+gus+" again", r, 1, "no endpoint "+gus)
	again := d.readAccount(ctx, t)
	if again.jti != gone.jti || !equalKeys(gone.keys, again.keys) || !maps.Equal(d.readRevocationTimes(ctx, t), revAfter) {
		t.Errorf("the second delete changed the account: jti %s -> %s", gone.jti, again.jti)
	} else {
		step(t, "the second delete changed nothing: jti %s, %d signing keys, %d revocations", again.jti, len(again.keys), len(revAfter))
	}

	// 5a. an endpoint made while the policy switch was off: in the directory, not in force, no scoped key. Its delete
	// revokes its credential and leaves every signing key.
	t.Run("made with the switch off", func(t *testing.T) {
		const off = "acme.dev.off"
		wantOut(t, "create "+off+" without the switch", d.admin(ctx, "mashctl", "endpoint", "create", off), 0, "Created endpoint "+off)
		if _, err := os.Stat(filepath.Join(keyDir, "endpoints", off+".nk")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s has a scoped key in the key store (err %v); this step needs one without", off, err)
		}
		offCreds, err := os.ReadFile(filepath.Join(d.mash, off+".creds"))
		if err != nil {
			t.Fatal(err)
		}
		if err := d.ep.putFile(ctx, filepath.Join(d.mash, off+".creds"), d.epCreds(off), 0o600); err != nil {
			t.Fatal(err)
		}
		offClaims, err := credsClaims(offCreds)
		if err != nil {
			t.Fatal(err)
		}
		if err := d.connectAs(ctx, t, off); err != nil {
			t.Fatalf("connect with %s's credential before the delete: %v", off, err)
		}
		before := d.readAccount(ctx, t)
		wantOut(t, "delete "+off, d.policyCtlRaw(ctx, "endpoint", "delete", off, "--yes"), 0, "deleted "+off)
		after := d.readAccount(ctx, t)
		if !equalKeys(before.keys, after.keys) || d.readRevocationTimes(ctx, t)[offClaims.Subject] == 0 {
			t.Errorf("after the delete: %d -> %d signing keys, user key revoked: %v", len(before.keys), len(after.keys), d.readRevocationTimes(ctx, t)[offClaims.Subject] != 0)
		}
		if err := d.connectAs(ctx, t, off); !errors.Is(err, nats.ErrAuthorization) && !errors.Is(err, nats.ErrAuthRevoked) {
			t.Errorf("a connect with %s's old credential was not rejected at authentication: %v", off, err)
		}
		d.wantShown(ctx, t, 1, 0)
	})

	// 6. timing: ten more, each created and then deleted.
	t.Run("timing", func(t *testing.T) {
		for i := 1; i <= 10; i++ {
			addr := fmt.Sprintf("acme.dev.d%02d", i)
			cr, _ := d.timedCreate(ctx, addr)
			if cr.RC != 0 {
				recordCommand(d.policyShow("endpoint create "+addr), cr.Out, cr.RC)
				t.Fatalf("create %s failed (exit %d)", addr, cr.RC)
			}
			dr, took := d.timedDelete(ctx, addr)
			if dr.RC != 0 {
				recordCommand(d.policyShow("endpoint delete "+addr+" --yes"), dr.Out, dr.RC)
				t.Fatalf("delete %s failed (exit %d)", addr, dr.RC)
			}
			step(t, "delete %d of 10 (%s) took %s", i, addr, took.Round(time.Millisecond))
		}
		d.wantShown(ctx, t, 1, 0)
	})

	// 7. one server down.
	t.Run("one server down", func(t *testing.T) {
		reason := fmt.Sprintf("the deployment has %d NATS server(s) and the harness records the pid of one only: no second server to stop", servers)
		step(t, "SKIPPED: one server down: %s", reason)
		t.Skip(reason)
	})
}

// dialAs opens a new NATS connection with addr's credentials, read from the endpoint host. It does not reconnect: once
// the server closes it, it stays closed.
func (d *deployment) dialAs(ctx context.Context, t *testing.T, addr string, extra ...nats.Option) (*nats.Conn, error) {
	t.Helper()
	raw, err := d.ep.get(ctx, d.epCreds(addr))
	if err != nil {
		t.Fatal(err)
	}
	opts := append(append([]nats.Option{}, natsauth.TLSOptions(d.driver(ctx, t).cfg.TLSCA, "", "")...),
		natsauth.UserCredentialBytes(raw), nats.Name("policye2e-deleted"), nats.NoReconnect(), nats.Timeout(10*time.Second))
	return nats.Connect(d.url, append(opts, extra...)...)
}

// connectAs opens such a connection, closes it and returns what the connect returned.
func (d *deployment) connectAs(ctx context.Context, t *testing.T, addr string) error {
	t.Helper()
	nc, err := d.dialAs(ctx, t, addr)
	if err == nil {
		nc.Close()
	}
	return err
}
