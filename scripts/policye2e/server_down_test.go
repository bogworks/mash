//go:build e2e

package policye2e

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/bogworks/mash/internal/listset"
)

// recordExtra is record for coverage outside the counted scenarios of the addendum: the receipt heads it
// "Extra coverage (not a counted scenario)", and the eight scenarios stay eight.
func recordExtra(t *testing.T) {
	t.Helper()
	note("\n## Extra coverage (not a counted scenario): %s", t.Name())
	t.Cleanup(func() {
		switch {
		case t.Failed():
			note("\nFAIL (extra): %s", t.Name())
		case t.Skipped():
			note("\nSKIP (extra): %s", t.Name())
		default:
			note("\nPASS (extra): %s", t.Name())
		}
	})
}

// Extra coverage for #2373 (not a counted scenario): a deployment of two real servers, one of them down. Apply cannot
// prove the generation on the down server, says so and leaves the generation pending; once the server is back,
// `apply --finish` completes it.
func TestExtraApplyOneServerDown(t *testing.T) {
	recordExtra(t)
	var s2 *secondServer
	d := newDeploymentWith(t, "twoservers", t.Cleanup, withSecondServer(t, &s2))
	ctx := ctxT(t)
	d.migrate(ctx, t)
	d.driver(ctx, t) // makes the policy bucket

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

	r := d.policyCtl(ctx, nil, "apply", file1)
	wantOut(t, "apply with both servers up", r, 0, "applied: generation 1 is in force")
	d.wantShown(ctx, t, 1, 0)
	d.expectMail(ctx, t, design, build)
	d.expectMailRefused(ctx, t, design, deploy)

	s2.stop()
	r = d.policyCtl(ctx, nil, "apply", file2)
	note("apply with server 2 down, as mashctl said it (exit %d)", r.RC)
	wantOut(t, "apply with server 2 down", r, 1)
	d.wantShown(ctx, t, 1, 2)

	s2.start(t)
	r = d.policyCtl(ctx, nil, "apply", "--finish")
	wantOut(t, "apply --finish with server 2 back", r, 0, "applied: generation 2 is in force")
	d.wantShown(ctx, t, 2, 0)
	d.expectMail(ctx, t, design, deploy) // file2 allows dev -> ops mail
	d.expectMail(ctx, t, design, build)
}
