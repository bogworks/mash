//go:build e2e

package policye2e

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bogworks/mash/internal/ctlkeys"
)

// AT-021 (REQ-013): without the operator key, as on a hosted account, `policy apply`, `policy apply --finish`,
// `policy plan` (with servers) and `policy show` stop with the "no operator key" text and change nothing, while
// `endpoint create` with no policy in force works as in 0.5.x. The operator key is moved aside for the stops and put
// back by a cleanup.
func TestE2EHostedStop(t *testing.T) {
	record(t)
	d := newDeployment(t, "hosted", t.Cleanup)
	ctx := ctxT(t)

	c, err := d.loadConfig()
	if err != nil {
		t.Fatalf("load the configuration: %v", err)
	}
	keyDir, err := ctlkeys.DirFor(c, func(string) string { return "" }) // mashctl runs with only MASH_CONFIG_DIR set
	if err != nil {
		t.Fatalf("the key store: %v", err)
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
	step(t, "the operator key is moved aside (to %s)", aside)

	file := filepath.Join(d.dir, "policy.json")
	if err := os.WriteFile(file, groupDoc(devToDev(), nil), 0o600); err != nil {
		t.Fatal(err)
	}
	common := []string{
		"no operator key in",
		"nothing was changed",
		`on your own servers, add "operator_key" to your setup file`,
		"a hosted account has no policy: the provider holds that key",
		"mashctl init --config FILE",
	}
	for _, c := range []struct {
		args []string
		head string
	}{
		{[]string{"apply", file}, "not applied:"},
		{[]string{"apply", "--finish"}, "not applied:"},
		{[]string{"plan", file}, "error:"},
		{[]string{"show"}, "error:"},
	} {
		r := d.policyCtl(ctx, nil, c.args...)
		wantOut(t, "policy "+strings.Join(c.args, " ")+" without the operator key", r, 1, append([]string{c.head}, common[:1]...)...)
		wantOut(t, "policy "+strings.Join(c.args, " ")+" without the operator key (text)", r, 1, common[2:]...)
		if !strings.Contains(strings.Join(strings.Fields(r.Out), " "), "nothing was changed") && c.head == "not applied:" {
			t.Errorf("policy %s does not say nothing was changed:\n%s", c.args[0], r.Out)
		}
		if strings.Contains(flat(r.Out), "mashctl: no operator key (operator.nk)") {
			t.Errorf("policy %s printed the raw key error:\n%s", c.args[0], r.Out)
		}
	}
	// plan --offline and check need no key and no server.
	r := d.policyCtl(ctx, nil, "check", file)
	wantOut(t, "policy check without the operator key", r, 0)
	r = d.policyCtl(ctx, nil, "plan", file, "--offline")
	wantOut(t, "policy plan --offline without the operator key", r, 0)

	// With no policy in force, create is as in 0.5.x, key or no key.
	r = d.admin(ctx, "mashctl", "endpoint", "create", "acme.dev.hosted")
	if r.RC != 0 || !strings.Contains(flat(r.Out), "Created endpoint acme.dev.hosted") {
		t.Errorf("endpoint create with no policy and no operator key: exit %d, output:\n%s", r.RC, r.Out)
	} else {
		step(t, "endpoint create acme.dev.hosted works with no policy in force and no operator key")
	}
	// Delete with no policy is as in the released 0.6.4: it revokes with the operator key, so without the key it stops,
	// changes nothing and says the key is still valid (the same exit and text as v0.6.4 on this setup, x-ops1, 10 Dec).
	r = d.admin(ctx, "mashctl", "endpoint", "delete", "acme.dev.hosted", "--yes")
	wantOut(t, "endpoint delete with no policy and no operator key", r, 1, "error: revoked:", "no operator key (operator.nk)", "nothing was revoked; the key is still valid")
	restore()
	step(t, "the operator key is back in %s", keyDir)
}
