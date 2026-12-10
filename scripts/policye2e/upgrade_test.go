//go:build e2e

package policye2e

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/nats.go"

	"github.com/bogworks/mash/internal/natsauth"
)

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

// AT-008: an upgrade from the released v0.6.4 (no policy code) to the policy build changes nothing until a policy is
// applied; then the migration and a policy work. E2E_OLD_BIN holds the released mash and mashctl.
func TestE2EUpgradeFromRelease(t *testing.T) {
	record(t)
	if cfg.OldBin == "" {
		t.Skip("E2E_OLD_BIN is empty: set it to the directory holding the released v0.6.4 mash and mashctl to run AT-008")
	}
	d := newDeploymentBin(t, "upgrade", t.Cleanup, cfg.OldBin)
	ctx := ctxT(t)

	// the released binaries, and that they carry no policy command
	d.admin(ctx, "mash", "version")
	d.admin(ctx, "mashctl", "version")
	polFile := filepath.Join(d.dir, "policy-upgrade.json")
	if err := os.WriteFile(polFile, groupDoc(devToDev(), nil), 0o600); err != nil {
		t.Fatal(err)
	}
	r := host{name: "mash-a"}.run(ctx, append(d.adminEnv(), "MASH_FEATURES=policy"), "mashctl", "policy", "check", polFile)
	if r.RC == 0 || strings.Contains(r.Out, "Usage: mashctl policy") {
		t.Errorf("the released mashctl ran a policy command (exit %d)", r.RC)
	} else {
		step(t, "the released mashctl has no policy command, even with MASH_FEATURES=policy (exit %d)", r.RC)
	}

	// a. the released build: serves, reach, credentials
	for _, a := range allEndpoints {
		d.startServe(ctx, t, a)
	}
	d.waitOnline(ctx, t, allEndpoints...)
	reach := func(label string) {
		t.Run("reach "+label, func(t *testing.T) {
			d.expectMail(ctx, t, design, build)
			d.expectMail(ctx, t, build, deploy)
			d.expectMailRefused(ctx, t, design, ann)
		})
	}
	reach("on the released build")
	credBefore := map[string][]byte{}
	for _, a := range allEndpoints {
		raw, err := os.ReadFile(filepath.Join(d.mash, a+".creds"))
		if err != nil {
			t.Fatal(err)
		}
		credBefore[a] = raw
		sum := sha256.Sum256(raw)
		note("credential %s sha256 %s", a, hex.EncodeToString(sum[:]))
	}
	conns := d.connz(ctx, t)
	for _, a := range allEndpoints {
		note("released build: %s connection ids %v", a, cidsOf(conns, a))
	}

	// b. the upgrade: stop the serves (the tunnel stays), put the policy build on the endpoint host, restart
	for _, a := range allEndpoints {
		d.stopServe(a)
	}
	d.bin = cfg.Bin
	if err := d.ep.putFile(ctx, filepath.Join(d.bin, "mash"), d.epMash, 0o755); err != nil {
		t.Fatal(err)
	}
	d.admin(ctx, "mash", "version")
	d.admin(ctx, "mashctl", "version")
	for _, a := range allEndpoints {
		d.startServe(ctx, t, a)
	}
	d.waitOnline(ctx, t, allEndpoints...)
	conns = d.connz(ctx, t)
	for _, a := range allEndpoints {
		note("policy build: %s connection ids %v", a, cidsOf(conns, a))
	}
	for _, a := range allEndpoints {
		raw, err := os.ReadFile(filepath.Join(d.mash, a+".creds"))
		if err != nil {
			t.Fatal(err)
		}
		if string(raw) != string(credBefore[a]) {
			t.Errorf("%s: the credential file changed by the upgrade", a)
		}
		uc, err := credsClaims(raw)
		if err != nil {
			t.Fatal(err)
		}
		if uc.IssuerAccount != "" || len(uc.Pub.Allow) == 0 {
			t.Errorf("%s: credential is not a 0.5.x credential after the upgrade (issuer account %q, %d publish lines)", a, uc.IssuerAccount, len(uc.Pub.Allow))
		}
	}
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
	d.migrate(ctx, t)
	reach("after the migration")
	for _, a := range acmeEndpoints {
		d.natsAs(ctx, t, a) // the new credential connects
		var err error
		for i := 0; i < 10; i++ {
			if err = d.connectWith(ctx, t, credBefore[a]); err != nil {
				break
			}
			time.Sleep(2 * time.Second)
		}
		if err == nil {
			t.Errorf("%s: the old credential still connects after the migration", a)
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
