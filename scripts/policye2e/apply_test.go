//go:build e2e

package policye2e

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bogworks/mash/internal/listset"
)

// ctlPolicy is the mashctl built with -tags policy; it is on the policy command line only when MASH_FEATURES has policy.
const ctlPolicy = "mashctl-policy"

// policyCtl runs `mashctl-policy policy args...` as the administrator, on this host (where the admin credentials are),
// with the same configuration as the other mashctl commands plus the feature switch and the policy bucket pattern.
func (d *deployment) policyCtl(ctx context.Context, extraEnv []string, args ...string) result {
	e := append(d.adminEnv(), "MASH_FEATURES=policy", "MASH_POLICY_BUCKET="+policyBucketPattern)
	e = append(e, extraEnv...)
	return host{name: "mash-a"}.run(ctx, e, append([]string{ctlPolicy, "policy"}, args...)...)
}

// shownPolicy is the part of `policy show --json` this test reads.
type shownPolicy struct {
	InForce           bool    `json:"in_force"`
	Generation        uint64  `json:"generation"`
	PendingGeneration *uint64 `json:"pending_generation"`
}

// shown runs `policy show --json` and decodes it. The info and warning lines of stderr come after the JSON.
func (d *deployment) shown(ctx context.Context, t *testing.T) shownPolicy {
	t.Helper()
	r := d.policyCtl(ctx, nil, "show", "--json")
	if r.RC != 0 {
		t.Fatalf("policy show failed (exit %d)", r.RC)
	}
	i := strings.Index(r.Out, "{")
	if i < 0 {
		t.Fatalf("policy show --json printed no JSON")
	}
	var v shownPolicy
	if err := json.NewDecoder(strings.NewReader(r.Out[i:])).Decode(&v); err != nil {
		t.Fatalf("policy show --json: %v", err)
	}
	return v
}

// wantShown requires what show says about the generations: the one recorded, and the one pending (0: none).
func (d *deployment) wantShown(ctx context.Context, t *testing.T, gen, pending uint64) {
	t.Helper()
	v := d.shown(ctx, t)
	var p uint64
	if v.PendingGeneration != nil {
		p = *v.PendingGeneration
	}
	if v.Generation != gen || p != pending {
		t.Errorf("policy show: generation %d, pending %d; want generation %d, pending %d", v.Generation, p, gen, pending)
		return
	}
	step(t, "policy show agrees: generation %d, pending %d, in force %v", v.Generation, p, v.InForce)
}

func wantOut(t *testing.T, what string, r result, rc int, parts ...string) {
	t.Helper()
	if r.RC != rc {
		t.Errorf("%s: exit %d, want %d; output:\n%s", what, r.RC, rc, r.Out)
		return
	}
	for _, p := range parts {
		if !strings.Contains(r.Out, p) {
			t.Errorf("%s: the output does not say %q; output:\n%s", what, p, r.Out)
			return
		}
	}
	step(t, "%s: exit %d, says %q", what, rc, strings.Join(parts, `" and "`))
}

// Scenario 6: the commands. The policy goes in through the real `mashctl policy apply`, not the Go driver. This
// deployment is its own: migrated, with the policy bucket made, and no policy until step 2.
func TestE2EApplyCommands(t *testing.T) {
	record(t)
	d := newDeployment(t, "commands", t.Cleanup)
	ctx := ctxT(t)
	d.migrate(ctx, t)
	d.driver(ctx, t) // makes the policy bucket, as operations does; mashctl never makes it

	write := func(name string, rules []listset.FileRule) string {
		p := filepath.Join(d.dir, name)
		doc := groupDoc(rules, nil)
		if err := os.WriteFile(p, doc, 0o600); err != nil {
			t.Fatal(err)
		}
		note("policy file %s:\n```\n%s\n```", name, doc)
		return p
	}
	file1 := write("policy1.json", devToDev())
	file2 := write("policy2.json", append(devToDev(), rule("dev", "ops", "", listset.Mail)))

	// 1. the dry run shows the plan and changes nothing.
	d.wantShown(ctx, t, 0, 0)
	r := d.policyCtl(ctx, nil, "apply", file1, "--dry-run")
	wantOut(t, "apply --dry-run", r, 0, "nothing was changed")
	d.wantShown(ctx, t, 0, 0)
	if r := d.policyCtl(ctx, nil, "show"); !strings.Contains(r.Out, "no policy in force") {
		t.Errorf("show after the dry run does not say no policy is in force")
	}
	// with nothing in force every pair is open. design -> build is the mail file1 allows, so it is no cutoff later.
	d.expectMail(ctx, t, design, build)

	// 2. apply: generation 1; a reach the file denies is refused, an allowed one delivered.
	r = d.policyCtl(ctx, nil, "apply", file1)
	wantOut(t, "apply", r, 0, "applied: generation 1 is in force")
	d.wantShown(ctx, t, 1, 0)
	d.expectMail(ctx, t, design, build)
	d.expectMailRefused(ctx, t, design, deploy)

	// 3. the same file again: nothing to apply, still generation 1.
	r = d.policyCtl(ctx, nil, "apply", file1)
	wantOut(t, "apply again", r, 0, "nothing to apply: generation 1 is in force")
	d.wantShown(ctx, t, 1, 0)

	// 4. a stale caller: refused, nothing changed.
	r = d.policyCtl(ctx, nil, "apply", file2, "--expect-generation", "99")
	wantOut(t, "apply --expect-generation 99", r, 1, "generation 1 is in force, not generation 99", "nothing was changed")
	d.wantShown(ctx, t, 1, 0)
	d.expectMailRefused(ctx, t, design, deploy) // file2 was not applied

	// 5. --finish with nothing pending.
	r = d.policyCtl(ctx, nil, "apply", "--finish")
	wantOut(t, "apply --finish with nothing pending", r, 1, "no generation is pending; nothing to finish")
	d.wantShown(ctx, t, 1, 0)

	// 6. resume. A generation is made pending, deterministically and without touching any other tool, by telling mashctl
	// the cluster has two servers when it has one: MASH_SERVER names the real server and a second address nothing
	// listens on. The generation is recorded pending, pushed, and not proved on every server (the server set is
	// incomplete), so apply answers partial, exit 1. --finish with the real configuration, one server, proves it.
	dead := "tls://127.0.0.1:1" // nothing listens on port 1
	two := []string{"MASH_SERVER=" + d.url + "," + dead}
	r = d.policyCtl(ctx, two, "apply", file2)
	wantOut(t, "apply "+filepath.Base(file2)+" against a cluster of two servers, one of them not there", r, 1, "generation 2", "pending")
	d.wantShown(ctx, t, 1, 2)
	r = d.policyCtl(ctx, nil, "apply", "--finish")
	wantOut(t, "apply --finish", r, 0, "applied: generation 2 is in force")
	d.wantShown(ctx, t, 2, 0)
	d.expectMail(ctx, t, design, deploy) // file2 allows dev -> ops mail
	d.expectMail(ctx, t, design, build)

	// not covered: a mashctl that is killed mid-run. Its output says nothing until the end, so no line of it marks "the
	// push began", and a kill by timing is not deterministic. The pending record this step leaves is the same one such a
	// kill leaves (it is written before the first push), and --finish reads only that record.
	t.Log("resume/--finish: not covered: an interrupted mashctl process (no output marks the push; a kill by timing is not deterministic); a pending generation from an incomplete server set stands in for it")
}
