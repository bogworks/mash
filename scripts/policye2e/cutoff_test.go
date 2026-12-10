//go:build e2e

package policye2e

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/bogworks/mash/internal/listset"
)

// Scenario (AT-006): mail stored this week from ops to dev would be cut off by the file. plan warns, apply stops and
// pushes nothing, --block-recent-senders goes on, and where a deny rule covers the pair the hint names the rule.
//
// Not reachable live: the unreadable-mailbox case (a receiver whose stored mail cannot be read). It is covered by the
// unit tests in cmd/mashctl; a live deployment cannot make a mailbox unreadable without breaking it.
//
// Exit-code assumptions: plan exits 0 even with the stop warning (the contract does not make it nonzero); apply exits 1
// when it stops, 0 when it goes on.
func TestE2ECutoff(t *testing.T) {
	record(t)
	// A fresh deployment of its own: migrated, policy bucket made, no policy in force.
	d := newDeployment(t, "cutoff", t.Cleanup)
	ctx := ctxT(t)
	d.migrate(ctx, t)
	d.driver(ctx, t)

	write := func(name string, rules []listset.FileRule) string {
		p := filepath.Join(d.dir, name)
		doc := groupDoc(rules, nil)
		if err := os.WriteFile(p, doc, 0o600); err != nil {
			t.Fatal(err)
		}
		note("policy file %s:\n```\n%s\n```", name, doc)
		return p
	}
	pair := deploy + " -> " + design

	// 1. with no policy deploy mails design: the message is stored in design's inbox.
	tok := token("cutoff")
	if r := d.mail(ctx, deploy, design, tok); r.RC != 0 {
		t.Fatalf("mail %s to %s with no policy failed (exit %d)", deploy, design, r.RC)
	}
	countStored := func() int {
		n := 0
		for _, m := range d.inbox(ctx, t, design) {
			if m.From == deploy && strings.HasPrefix(m.Preview, tok) {
				n++
			}
		}
		return n
	}
	if n := countStored(); n != 1 {
		t.Fatalf("design's inbox holds %d messages from deploy with the token, want 1", n)
	}
	step(t, "deploy's mail is stored in design's inbox")

	file1 := write("cut1.json", devToDev()) // ops -> dev is not allowed
	d.wantShown(ctx, t, 0, 0)
	was := map[string][]uint64{}
	before := d.connz(ctx, t)
	for _, a := range acmeEndpoints {
		was[a] = cidsOf(before, a)
	}
	accountToken := func() string {
		t.Helper()
		v := d.driver(ctx, t)
		tok, err := v.res.Lookup(ctx, v.account)
		if err != nil {
			t.Fatalf("read the account JWT: %v", err)
		}
		return tok
	}
	var tokBefore string // taken at the start of the stopped-apply phase
	nothingPushed := func(what string) {
		t.Helper()
		if tok := accountToken(); tok != tokBefore {
			t.Errorf("%s: the account JWT changed", what)
		}
		d.wantShown(ctx, t, 0, 0)
		after := d.connz(ctx, t)
		for _, a := range acmeEndpoints {
			if got := cidsOf(after, a); !slices.Equal(got, was[a]) {
				t.Errorf("%s: %s reconnected (connections %v, were %v)", what, a, got, was[a])
			}
		}
	}

	// 2. plan warns.
	r := d.policyCtl(ctx, nil, "plan", file1)
	wantOut(t, "plan", r, 0, "warning: apply will stop:", pair)
	if !regexp.MustCompile(`\b1 pair\b`).MatchString(strings.Join(strings.Fields(r.Out), " ")) {
		t.Errorf("plan: the output does not say \"1 pair\"; output:\n%s", r.Out)
	}

	// 3. apply stops, exit 1, pushes nothing.
	tokBefore = accountToken()
	r = d.policyCtl(ctx, nil, "apply", file1)
	wantOut(t, "apply", r, 1, "not applied:", "would lose mail; nothing was changed", pair,
		`"from": "`+deploy+`"`, `"to": "`+design+`"`,
		"--block-recent-senders")
	if f := strings.Join(strings.Fields(r.Out), " "); !strings.Contains(f, `hint: to keep that mail, add this to "exceptions" in`) {
		t.Errorf("apply: the output does not carry the exceptions hint; output:\n%s", r.Out)
	}
	nothingPushed("apply that stopped")

	// 4. a deny rule covers the pair: the hint names the rule, not an exception.
	file2 := write("cut2.json", append(devToDev(), rule("ops", "dev", "deny", listset.Mail)))
	r = d.policyCtl(ctx, nil, "apply", file2)
	wantOut(t, "apply with a deny rule", r, 1, "not applied:", "would lose mail; nothing was changed", pair,
		"the deny rule at", "--block-recent-senders")
	// the hint wraps at 80 columns, so match it with the folds taken out
	flat := strings.Join(strings.Fields(r.Out), " ")
	if !strings.Contains(flat, "an allow exception would not help") {
		t.Errorf("apply with a deny rule: the hint does not say an allow exception would not help; output:\n%s", r.Out)
	}
	if strings.Contains(flat, `to keep that mail, add this to "exceptions"`) {
		t.Errorf("the hint offers an exception where a deny rule covers the pair; output:\n%s", r.Out)
	}
	nothingPushed("apply with a deny rule that stopped")

	// 5. --block-recent-senders goes on and names the pair; the stored mail stays; new mail is refused.
	r = d.policyCtl(ctx, nil, "apply", file1, "--block-recent-senders")
	wantOut(t, "apply --block-recent-senders", r, 0, "cut off: "+deploy+" -> "+design)
	d.wantShown(ctx, t, 1, 0)
	if n := countStored(); n != 1 {
		t.Errorf("after the cutoff design's inbox holds %d copies of the stored message, want 1", n)
	} else {
		step(t, "the stored message is still in design's inbox, once")
	}
	d.expectMailRefused(ctx, t, deploy, design)
}
