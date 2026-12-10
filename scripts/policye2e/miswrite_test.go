//go:build e2e

package policye2e

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nats-io/nkeys"

	"github.com/bogworks/mash/internal/ctlkeys"
	"github.com/bogworks/mash/internal/listset"
)

// restartNats stops the deployment's nats-server and starts it again with the setup script's own --stop and --start,
// which signal only the pid the script recorded in server.pid (after checking it is this deployment's nats-server).
// The server keeps its directory, its port and its config.
func (d *deployment) restartNats(ctx context.Context, t *testing.T) {
	t.Helper()
	if r := d.admin(ctx, cfg.SetupScript, "--dir", d.nats, "--stop"); r.RC != 0 {
		t.Fatalf("stop the nats-server failed (exit %d)", r.RC)
	}
	if r := d.admin(ctx, cfg.SetupScript, "--dir", d.nats, "--start"); r.RC != 0 || !strings.Contains(r.Out, "nats-server pid") {
		t.Fatalf("start the nats-server failed (exit %d)", r.RC)
	}
}

// appliedLine says whether any output line starts "applied:" (what mashctl prints when a generation is proved).
func appliedLine(out string) bool {
	for _, l := range strings.Split(out, "\n") {
		if strings.HasPrefix(strings.TrimSpace(l), "applied:") {
			return true
		}
	}
	return false
}

// AT-024: a mis-signed write is never proved. The operator key in the administrator's key store is replaced by another
// operator key, so the account record mashctl pushes is signed by a key the server does not trust. The contract says
// the server answers 200 to such a push; whether this harness's server does is the server's behavior and is not
// asserted here. What is asserted is what mashctl must do whatever the server answered: the write is not proved, the
// run fails (exit 1, no "applied:" line, --json never reads "applied"), a rerun with the same key fails the same way,
// and with the real key back a rerun repairs it and every endpoint connects after a server restart.
func TestE2EMisSignedWrite(t *testing.T) {
	record(t)
	d := newDeployment(t, "miswrite", t.Cleanup)
	ctx := ctxT(t)
	d.migrate(ctx, t)
	d.driver(ctx, t) // makes the policy bucket
	d.startServe(ctx, t, design)
	d.startServe(ctx, t, build)
	d.waitOnline(ctx, t, design, build)

	write := func(name string, rules []listset.FileRule, exc []listset.FileException) string {
		p := filepath.Join(d.dir, name)
		if err := os.WriteFile(p, groupDoc(rules, exc), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	file1 := write("policy1.json", devToDev(), nil)
	file2 := write("policy2.json", devToDev(), []listset.FileException{{From: build, To: design, Effect: listset.ExceptionDeny}})

	// 1. a good policy: generation 1 in force.
	wantOut(t, "apply the first policy", d.policyCtl(ctx, nil, "apply", file1), 0, "applied: generation 1 is in force")
	d.wantShown(ctx, t, 1, 0)
	d.expectMail(ctx, t, design, build)

	accountToken := func() string {
		t.Helper()
		v := d.driver(ctx, t)
		tok, err := v.res.Lookup(ctx, v.account)
		if err != nil {
			t.Fatalf("read the account JWT: %v", err)
		}
		return tok
	}
	tokBefore := accountToken()

	// 2. the operator key is replaced; the real file is moved aside, never deleted, and put back by cleanup if a failure
	// stops the test before step 3.
	c, err := d.loadConfig()
	if err != nil {
		t.Fatal(err)
	}
	// the key folder mashctl uses: its own environment decides (MASH_KEYS_DIR when the administrator's env sets it)
	adminEnv := map[string]string{}
	for _, kv := range d.adminEnv() {
		if k, v, ok := strings.Cut(kv, "="); ok {
			adminEnv[k] = v
		}
	}
	keyDir, err := ctlkeys.DirFor(c, func(k string) string { // the child inherits this process's environment, the list overrides it
		if v, ok := adminEnv[k]; ok {
			return v
		}
		return os.Getenv(k)
	})
	if err != nil {
		t.Fatal(err)
	}
	opKey := filepath.Join(keyDir, "operator.nk")
	aside := opKey + ".real"
	if _, err := os.Stat(opKey); err != nil {
		t.Fatalf("the operator key is not at %s: %v", opKey, err)
	}
	if err := os.Rename(opKey, aside); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := os.Stat(aside); err == nil {
			_ = os.Rename(aside, opKey)
		}
	})
	op, err := nkeys.CreateOperator()
	if err != nil {
		t.Fatal(err)
	}
	seed, err := op.Seed()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(opKey, append(seed, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	step(t, "operator.nk is now a freshly generated operator key; the real one is at operator.nk.real")

	notProved := func(what string) {
		t.Helper()
		r := d.policyCtl(ctx, nil, "apply", file2)
		if r.RC != 1 || appliedLine(r.Out) {
			t.Errorf("%s: exit %d (want 1), applied line %v; output:\n%s", what, r.RC, appliedLine(r.Out), r.Out)
		} else {
			step(t, "%s: exit 1 and no applied line", what)
		}
		// the refusal names the key (internal/apply/trust.go: "... is not an accepted issuer ... operator key"); the output
		// wraps at 80 columns, so match it folded
		if low := strings.ToLower(strings.Join(strings.Fields(r.Out), " ")); !strings.Contains(low, "operator key") && !strings.Contains(low, "issuer") {
			t.Errorf("%s: the refusal does not mention the operator key or the issuer; output:\n%s", what, r.Out)
		}
		j := d.policyCtl(ctx, nil, "apply", file2, "--json")
		i := strings.Index(j.Out, "{")
		var v struct {
			Outcome string `json:"outcome"`
			Error   string `json:"error"`
		}
		if i < 0 {
			t.Errorf("%s: apply --json printed no JSON object; output:\n%s", what, j.Out)
		} else if err := json.NewDecoder(strings.NewReader(j.Out[i:])).Decode(&v); err != nil {
			t.Errorf("%s: apply --json did not decode: %v; output:\n%s", what, err, j.Out)
		}
		// a failed apply prints either an outcome (not "applied") or an error object (live run c9a59418: the wrong key
		// gives {"error":"apply failed: ... not an accepted issuer ..."} with no outcome field); one of them is required
		if v.Outcome == "applied" || (v.Outcome == "" && v.Error == "") {
			t.Errorf("%s: apply --json has outcome %q and error %q; want an error or an outcome other than \"applied\"", what, v.Outcome, v.Error)
		}
		if j.RC != 1 || v.Outcome == "applied" {
			t.Errorf("%s: apply --json exit %d, outcome %q; want exit 1 and not \"applied\"; output:\n%s", what, j.RC, v.Outcome, j.Out)
		}
		// generation 2 is not in force: show records 1 (it may list 2 as pending).
		if s := d.shown(ctx, t); s.Generation != 1 {
			t.Errorf("%s: policy show records generation %d, want 1", what, s.Generation)
		}
	}
	notProved("apply signed by the wrong key")
	notProved("the same wrong key again")
	// Nothing reached the server: with the wrong key mashctl stops at its own check of the account record's issuer,
	// before it signs or pushes anything (the case where the server receives a bad push and the proof then fails is the
	// unit tests' on the proof logic, internal/policyapply/writeproof_test.go), so the account JWT is byte-identical.
	if got := accountToken(); got != tokBefore {
		t.Errorf("the account JWT changed though no wrong-key apply succeeded (%d bytes before, %d after)", len(tokBefore), len(got))
	} else {
		step(t, "the account JWT is byte-identical before and after the wrong-key runs")
	}

	// The exception is on build -> design, a pair that has sent no mail: design -> build was mailed above, and an
	// exception on it would be stopped by the seven-day cutoff guard (AT-006), which would hide what this test shows.
	// 3. the real key back (the rename replaces the wrong key's file): the rerun repairs it.
	if err := os.Rename(aside, opKey); err != nil {
		t.Fatal(err)
	}
	wantOut(t, "apply with the real key", d.policyCtl(ctx, nil, "apply", file2), 0, "applied: generation 2 is in force")
	d.wantShown(ctx, t, 2, 0)
	d.expectMailRefused(ctx, t, build, design) // the exception

	// 4. after a server restart every endpoint of the account connects, and mail the policy allows is delivered.
	d.restartNats(ctx, t)
	d.waitOnline(ctx, t, design, build)
	d.expectMail(ctx, t, design, build)
}
