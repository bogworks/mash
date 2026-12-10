//go:build e2e

package policye2e

import (
	"testing"

	"github.com/bogworks/mash/internal/listset"
)

// AT-025: a group that may mail only listed endpoints. With a policy in force mail and prompt are denied unless a rule
// or an exception allows. An exception is one pair, one way, and covers mail and prompt together (contract section 9:
// it has no verbs), so "mail only" for one listed endpoint cannot be said by an exception; a rule with verbs [mail]
// says it for a whole group.
func TestE2EListedEndpoints(t *testing.T) {
	record(t)
	d := sharedDeployment(t)
	ctx := ctxT(t)

	t.Run("listed endpoint by exception", func(t *testing.T) {
		d.ensure(ctx, t, nil, []listset.FileException{{From: deploy, To: design, Effect: listset.ExceptionAllow}})
		d.expectMail(ctx, t, deploy, design)
		d.expectMailRefused(ctx, t, deploy, build)
		// AT-025 gap, documented: the exception allows mail and prompt together, so deploy -> design can prompt too.
		// It cannot be mail-only.
		d.expectPrompt(ctx, t, deploy, design)
		d.expectPromptRefused(ctx, t, deploy, build)
		note("AT-025: an allow exception opens prompt together with mail (contract section 9); asserted as the documented gap")
	})

	t.Run("mail only, whole group", func(t *testing.T) {
		d.ensure(ctx, t, []listset.FileRule{rule("ops", "dev", "", listset.Mail)}, nil)
		d.expectMail(ctx, t, deploy, design)
		d.expectMail(ctx, t, deploy, build)
		d.expectPromptRefused(ctx, t, deploy, design)
		d.expectMailRefused(ctx, t, design, deploy) // one way only
	})
}
