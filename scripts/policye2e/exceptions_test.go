//go:build e2e

package policye2e

import (
	"testing"
	"time"

	"github.com/bogworks/mash/internal/listset"
)

// AT-004 (REQ-006): an exception is a pair-level rule beside the rules. A deny exception stops mail and prompt only; an
// allow exception lets a pair mail and prompt with no rule behind it; and the compiled result is the one REQ-006 states.

func denyDesignBuild() []listset.FileException {
	return []listset.FileException{{From: design, To: build, Effect: listset.ExceptionDeny}}
}

func allowBuildDeploy() []listset.FileException {
	return []listset.FileException{{From: build, To: deploy, Effect: listset.ExceptionAllow}}
}

func TestE2EExceptions(t *testing.T) {
	record(t)
	d := sharedDeployment(t)
	ctx := ctxT(t)

	t.Run("deny exception", func(t *testing.T) {
		d.startServe(ctx, t, build)
		d.ensure(ctx, t, devToDev(), denyDesignBuild())
		d.waitOnline(ctx, t, build)
		d.expectMailRefused(ctx, t, design, build)
		d.expectPromptRefused(ctx, t, design, build)
		// a deny exception covers mail and prompt only: status and heartbeat stay open (40 s covers the 30 s heartbeat)
		st, hb, viol := d.statusOpen(ctx, t, design, build, 40*time.Second)
		if !st || !hb || len(viol) > 0 {
			t.Fatalf("design -> build under a deny exception: status answered %v, heartbeat seen %v, permission errors %v", st, hb, viol)
		}
		step(t, "design -> build: mail and prompt are closed, status answered and heartbeat seen")
		d.expectMail(ctx, t, build, design) // the other direction is untouched
	})

	t.Run("allow exception without a rule", func(t *testing.T) {
		d.ensure(ctx, t, nil, allowBuildDeploy())
		d.expectMail(ctx, t, build, deploy)
		d.expectPrompt(ctx, t, build, deploy)       // an exception covers mail and prompt
		d.expectMailRefused(ctx, t, design, deploy) // no exception for design
		d.expectMailRefused(ctx, t, deploy, build)  // an exception is one way
	})
}

// TestE2EExceptionsCompiled needs no servers: for both policies, the compiled result agrees with REQ-006 for every
// ordered pair of the three endpoints and the four verbs.
func TestE2EExceptionsCompiled(t *testing.T) {
	record(t)
	{
		cases := []struct {
			name  string
			rules []listset.FileRule
			exc   []listset.FileException
		}{
			{"deny exception", devToDev(), denyDesignBuild()},
			{"allow exception", nil, allowBuildDeploy()},
		}
		for _, c := range cases {
			ls, comp, err := check(groupDoc(c.rules, c.exc))
			if err != nil {
				t.Fatalf("%s: check: %v", c.name, err)
			}
			for _, from := range acmeEndpoints {
				for _, to := range acmeEndpoints {
					if from == to {
						continue
					}
					ex, err := listset.Explain(*ls, comp, from, to)
					if err != nil {
						t.Fatalf("%s: explain %s -> %s: %v", c.name, from, to, err)
					}
					for _, v := range ex.Verbs {
						want := req006(c.rules, c.exc, from, to, v.Verb)
						if v.Allowed != want {
							t.Errorf("%s: %s -> %s %s: compiled allows %v (%s), REQ-006 says %v", c.name, from, to, v.Verb, v.Allowed, v.Reason, want)
						}
					}
				}
			}
		}
		step(t, "both policies: compiled result agrees with REQ-006 for every ordered pair and the four verbs")
	}
}

// groupOf is the group of an acme address, the middle word.
func groupOf(addr string) string { return addr[len("acme.") : len(addr)-len(instanceOf(addr))-1] }

// req006 is the rule of REQ-006, written from the requirement and not from the compiler. With rules: a deny rule
// closes any verb; mail and prompt are open only for an allow rule or an allow exception, and a deny exception closes
// them; status and heartbeat are open unless a deny rule closes them. A group file with no rules grants
// nothing but the open verbs, so the same statement holds with an empty rule list.
func req006(rules []listset.FileRule, exc []listset.FileException, from, to string, v listset.Verb) bool {
	match := func(r listset.FileRule) bool {
		if r.From != groupOf(from) || r.To != groupOf(to) {
			return false
		}
		for _, x := range r.Verbs {
			if x == v {
				return true
			}
		}
		return false
	}
	var allowRule, denyRule, allowExc, denyExc bool
	for _, r := range rules {
		if match(r) {
			if r.Effect == "deny" {
				denyRule = true
			} else {
				allowRule = true
			}
		}
	}
	for _, e := range exc {
		if e.From == from && e.To == to {
			allowExc = allowExc || e.Effect == listset.ExceptionAllow
			denyExc = denyExc || e.Effect == listset.ExceptionDeny
		}
	}
	if denyRule {
		return false
	}
	if v == listset.Mail || v == listset.Prompt {
		return !denyExc && (allowRule || allowExc)
	}
	return true
}
