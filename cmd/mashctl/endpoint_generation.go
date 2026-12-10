package main

import (
	"context"

	madmin "github.com/bogworks/mash/internal/admin"
	"github.com/bogworks/mash/internal/config"
)

// policyGeneration builds the reader of the generation of the policy in force, over the open admin connection. It is
// nil in a build without the policy tag, and the issue record then keeps generation 0.
var policyGeneration func(ctx context.Context, cfg config.Config, env func(string) string, adm *madmin.Admin) (func(context.Context) (int, error), error)

// generationFor returns the reader to put in enroll.Deps.Generation, or nil when there is none to ask.
func generationFor(ctx context.Context, cfg config.Config, env func(string) string, adm *madmin.Admin) (func(context.Context) (int, error), error) {
	if policyGeneration == nil {
		return nil, nil
	}
	return policyGeneration(ctx, cfg, env, adm)
}
