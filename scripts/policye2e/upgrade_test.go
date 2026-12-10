//go:build e2e

package policye2e

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/nats.go"

	"github.com/bogworks/mash/internal/apply"
	"github.com/bogworks/mash/internal/config"
	"github.com/bogworks/mash/internal/ctlkeys"
	"github.com/bogworks/mash/internal/natsauth"
)

// sysView is the server's system view of the account (connections, the account JWT) without the policy driver: opening
// the driver creates the policy bucket, which a released deployment must not see before the policy build is on it.
type sysView struct {
	sys     *nats.Conn
	res     apply.NATS
	account string
	trust   apply.Trust
}

func (d *deployment) openSysView(ctx context.Context, t *testing.T) *sysView {
	t.Helper()
	c, err := d.loadConfig()
	if err != nil {
		t.Fatal(err)
	}
	keyDir, err := ctlkeys.DirFor(c, os.Getenv)
	if err != nil {
		t.Fatal(err)
	}
	ks, err := ctlkeys.Open(keyDir, c.SigningKeyPub)
	if err != nil {
		t.Fatal(err)
	}
	_, acct, err := ks.Account()
	if err != nil {
		t.Fatal(err)
	}
	trust, err := apply.LoadTrust(ks)
	if err != nil {
		t.Fatal(err)
	}
	sysRaw, err := config.ReadCredsFile(c.SysCreds)
	if err != nil {
		t.Fatal(err)
	}
	nc, err := nats.Connect(c.URL, append(append([]nats.Option{}, natsauth.TLSOptions(c.TLSCA, c.TLSCert, c.TLSKey)...),
		natsauth.UserCredentialBytes(sysRaw), nats.Name("policye2e-upgrade-sys"), nats.Timeout(5*time.Second))...)
	if err != nil {
		t.Fatal(err)
	}
	d.later(nc.Close)
	return &sysView{sys: nc, res: apply.NATS{Conn: nc}, account: acct, trust: trust}
}

func (v *sysView) connz(ctx context.Context, t *testing.T) []apply.ConnzConn {
	t.Helper()
	cs, err := v.res.Connz(ctx, v.account, nil, 0)
	if err != nil {
		t.Fatalf("connz: %v", err)
	}
	var out []apply.ConnzConn
	for _, s := range cs {
		out = append(out, s.Conns...)
	}
	return out
}

// waitFresh waits until each endpoint has a connection, and none of the ids it had in before (nil: any connection).
func (v *sysView) waitFresh(ctx context.Context, t *testing.T, before map[string][]uint64, addrs ...string) {
	t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for {
		conns := v.connz(ctx, t)
		missing := ""
		for _, a := range addrs {
			now := cidsOf(conns, a)
			if len(now) == 0 {
				missing = a + " (not connected)"
				break
			}
			for _, c := range now {
				if slices.Contains(before[a], c) {
					missing = a + " (still on the old connection)"
				}
			}
		}
		if missing == "" {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s did not connect on a new connection within 60 s", missing)
		}
		time.Sleep(time.Second)
	}
}

// accountShape is the account JWT's identity (jti) and its signing keys, sorted.
func (v *sysView) accountShape(ctx context.Context, t *testing.T) (string, []string) {
	t.Helper()
	ac, err := apply.CurrentAccountClaims(ctx, v.res, v.account, v.trust, 1)
	if err != nil {
		t.Fatalf("account JWT: %v", err)
	}
	keys := ac.SigningKeys.Keys()
	slices.Sort(keys)
	return ac.ID, keys
}

// connectWith says whether the server accepts a connection on these credential bytes.
func (d *deployment) connectWith(ctx context.Context, t *testing.T, raw []byte) error {
	t.Helper()
	c := d.driver(ctx, t)
	nc, err := nats.Connect(d.url, append(append([]nats.Option{}, natsauth.TLSOptions(c.cfg.TLSCA, "", "")...),
		natsauth.UserCredentialBytes(raw), nats.Name("policye2e-upgrade-probe"), nats.NoReconnect(), nats.Timeout(10*time.Second))...)
	if err == nil {
		nc.Close()
	}
	return err
}

// authRefusedRE matches the server's refusal of a credential (as opposed to a TLS or timeout error).
var authRefusedRE = regexp.MustCompile(`(?i)authorization violation|authentication`)

func authRefused(err error) bool {
	return errors.Is(err, nats.ErrAuthorization) || authRefusedRE.MatchString(err.Error())
}

// expectVersions runs mash version and mashctl version and checks whether each output contains ver (want) or not.
func (d *deployment) expectVersions(ctx context.Context, t *testing.T, ver string, want bool, label string) {
	t.Helper()
	for _, bin := range []string{"mash", "mashctl"} {
		r := d.admin(ctx, bin, "version")
		if r.RC != 0 || strings.Contains(r.Out, ver) != want {
			t.Fatalf("the %s %s version output %q (exit %d): want it to contain %q: %v", label, bin, firstLine(r.Out), r.RC, ver, want)
		}
		step(t, "the %s %s reports %s", label, bin, firstLine(r.Out))
	}
}

// AT-008: an upgrade from the released v0.6.4 (no policy code) to the policy build changes nothing until a policy is
// applied; then the migration and a policy work. E2E_OLD_BIN holds the released mash and mashctl.
func TestE2EUpgradeFromRelease(t *testing.T) {
	record(t)
	if cfg.OldBin == "" {
		if partial, _ := regexp.MatchString(strings.SplitN(cfg.Run, "/", 2)[0], t.Name()); cfg.Run != "" && !partial {
			t.Skip("E2E_OLD_BIN is empty and E2E_RUN selects other tests")
		}
		t.Fatal("E2E_OLD_BIN is required for AT-008: set it to the directory holding the released mash and mashctl")
	}
	note("old version %s (E2E_OLD_VERSION)", cfg.OldVersion)
	d := newDeploymentBin(t, "upgrade", t.Cleanup, cfg.OldBin)
	ctx := ctxT(t)

	// the released binaries, and that they carry no policy command
	d.expectVersions(ctx, t, cfg.OldVersion, true, "released")
	polFile := filepath.Join(d.dir, "policy-upgrade.json")
	if err := os.WriteFile(polFile, groupDoc(devToDev(), nil), 0o600); err != nil {
		t.Fatal(err)
	}
	r := host{name: "mash-a"}.run(ctx, append(d.adminEnv(), "MASH_FEATURES=policy"), "mashctl", "policy", "check", polFile)
	if r.RC == 0 || !strings.Contains(r.Out, `unknown command "policy"`) {
		t.Errorf("the released mashctl did not refuse policy as an unknown command (exit %d): %s", r.RC, firstLine(r.Out))
	} else {
		step(t, "the released mashctl has no policy command, even with MASH_FEATURES=policy (exit %d)", r.RC)
	}

	// a. the released build: serves, reach, credentials
	for _, a := range allEndpoints {
		d.startServe(ctx, t, a)
	}
	sv := d.openSysView(ctx, t)
	sv.waitFresh(ctx, t, nil, allEndpoints...)
	reach := func(label string) {
		t.Run("reach "+label, func(t *testing.T) {
			d.expectMail(ctx, t, design, build)
			d.expectMail(ctx, t, build, deploy)
			d.expectMailRefused(ctx, t, design, ann)
		})
	}
	reach("on the released build")
	// the credentials as the endpoint host holds them (what serve reads), and the administrator's copies
	credBefore := map[string][]byte{}
	for _, a := range allEndpoints {
		raw, err := d.ep.get(ctx, d.epCreds(a))
		if err != nil {
			t.Fatal(err)
		}
		credBefore[a] = raw
		sum := sha256.Sum256(raw)
		note("credential %s on the endpoint host sha256 %s", a, hex.EncodeToString(sum[:]))
	}
	adminBefore := map[string][]byte{}
	for _, a := range allEndpoints {
		raw, err := os.ReadFile(filepath.Join(d.mash, a+".creds"))
		if err != nil {
			t.Fatal(err)
		}
		adminBefore[a] = raw
	}
	jtiBefore, keysBefore := sv.accountShape(ctx, t)
	note("account JWT before the upgrade: jti %s, signing keys %v", jtiBefore, keysBefore)
	conns := sv.connz(ctx, t)
	oldCids := map[string][]uint64{}
	for _, a := range allEndpoints {
		oldCids[a] = cidsOf(conns, a)
		note("released build: %s connection ids %v", a, oldCids[a])
	}

	// b. the upgrade: stop the serves (the tunnel stays), put the policy build on the endpoint host, restart
	for _, a := range allEndpoints {
		d.stopServe(a)
	}
	d.bin = cfg.Bin
	if err := d.ep.putFile(ctx, filepath.Join(d.bin, "mash"), d.epMash, 0o755); err != nil {
		t.Fatal(err)
	}
	d.expectVersions(ctx, t, cfg.OldVersion, false, "policy build")
	for _, a := range allEndpoints {
		d.startServe(ctx, t, a)
	}
	sv.waitFresh(ctx, t, oldCids, allEndpoints...)
	conns = sv.connz(ctx, t)
	for _, a := range allEndpoints {
		note("policy build: %s connection ids %v (new connections, none of %v)", a, cidsOf(conns, a), oldCids[a])
	}
	if jti, keys := sv.accountShape(ctx, t); jti != jtiBefore || !slices.Equal(keys, keysBefore) {
		t.Errorf("the account JWT changed by the upgrade (jti %s -> %s, signing keys %v -> %v)", jtiBefore, jti, keysBefore, keys)
	} else {
		step(t, "the upgrade did not write the account (same JWT id, same signing keys)")
	}
	for _, a := range allEndpoints {
		raw, err := d.ep.get(ctx, d.epCreds(a))
		if err != nil {
			t.Fatal(err)
		}
		if string(raw) != string(credBefore[a]) {
			t.Errorf("%s: the credential file on the endpoint host changed by the upgrade", a)
		}
		if adm, err := os.ReadFile(filepath.Join(d.mash, a+".creds")); err != nil || string(adm) != string(adminBefore[a]) {
			t.Errorf("%s: the administrator's copy of the credential changed by the upgrade (err %v)", a, err)
		}
		uc, err := credsClaims(raw)
		if err != nil {
			t.Fatal(err)
		}
		if uc.IssuerAccount != "" || len(uc.Pub.Allow) == 0 {
			t.Errorf("%s: credential is not a 0.5.x credential after the upgrade (issuer account %q, %d publish lines)", a, uc.IssuerAccount, len(uc.Pub.Allow))
		}
	}
	// Only now is the policy driver opened (it makes the policy bucket if there is none, so the bucket may exist from here;
	// the released phase above never opened it). Generation 0 is the check that no policy is in force.
	v := d.driver(ctx, t)
	if pubs, err := v.ks.EndpointPublics(); err != nil || len(pubs) != 0 {
		t.Errorf("per-endpoint keys exist after the upgrade (%d, err %v), want none", len(pubs), err)
	} else {
		step(t, "after the upgrade the credentials are byte-identical 0.5.x credentials and the account has no per-endpoint key")
	}
	if rec, err := v.ledger.InForce(); err != nil || rec.Generation != 0 {
		t.Errorf("a policy generation is in force after the upgrade (%d, err %v), want none", rec.Generation, err)
	}
	reach("after the upgrade")
	if r := (host{name: "mash-a"}).run(ctx, d.adminEnv(), ctlPolicy, "policy", "check", polFile); r.RC == 0 {
		t.Errorf("mashctl policy check is offered without MASH_FEATURES=policy")
	} else {
		step(t, "mashctl policy check is not offered without MASH_FEATURES=policy (exit %d)", r.RC)
	}
	if r := d.policyCtl(ctx, nil, "check", polFile); r.RC != 0 {
		t.Errorf("mashctl policy check fails with MASH_FEATURES=policy (exit %d)", r.RC)
	} else {
		step(t, "mashctl policy check works with MASH_FEATURES=policy")
	}

	// c. the migration with the endpoints online
	// migrate starts the acme serves itself; a running serve keeps its old credential in memory, so stop them first (the
	// globex endpoint stays up on its old credential)
	for _, a := range acmeEndpoints {
		d.stopServe(a)
	}
	d.migrate(ctx, t)
	reach("after the migration")
	for _, a := range acmeEndpoints {
		d.natsAs(ctx, t, a) // the new credential connects
		var err error
		deadline := time.Now().Add(30 * time.Second)
		for {
			err = d.connectWith(ctx, t, credBefore[a])
			if err != nil && authRefused(err) {
				break
			}
			if time.Now().After(deadline) {
				break
			}
			time.Sleep(2 * time.Second)
		}
		if err == nil {
			t.Errorf("%s: the old credential still connects after the migration", a)
		} else if !authRefused(err) {
			t.Errorf("%s: the old credential was not shown refused by authentication; last error: %v", a, err)
		}
	}
	step(t, "after the migration the new credentials connect and the old acme credentials do not")

	// d. a policy: dev reaches dev only
	d.ensure(ctx, t, devToDev(), nil)
	t.Run("reach with the policy", func(t *testing.T) {
		d.expectMail(ctx, t, design, build)
		d.expectMailRefused(ctx, t, design, deploy)
	})
	note("result: with the policy dev -> dev, design -> build is delivered and design -> deploy is refused (outside reach)")
}
