package main

import (
	"github.com/bogworks/mash/internal/cliframe"
	"github.com/bogworks/mash/internal/config"
)

// setupFix is the command that sets mash up; every "not set up" message and doctor's config row carry it.
const setupFix = "mashctl init --config mash-setup.yaml"

// notSetUp reports that mash has not been set up here: no server is configured, or there is no config.json and so no
// owner either. A config.json that exists but names no owner is set up half way, which halfSetUp reports.
func notSetUp(cfg config.Config) bool {
	return cfg.URL == "" || (cfg.Owner == "" && cfg.File == "")
}

// halfSetUp reports a config.json that names a server but no owner.
func halfSetUp(cfg config.Config) bool {
	return cfg.URL != "" && cfg.Owner == "" && cfg.File != ""
}

// notSetUpErr is the one refusal of a verb that needs configuration when there is none, the same for every verb: `error:
// mash is not set up here` with a hint that is the command to run. A verb that changes something passes writes, and
// the message says nothing was changed. It returns nil when the configuration is complete as far as the owner and the
// server go (credentials are another check).
func notSetUpErr(cfg config.Config, writes bool) *cliframe.Error {
	note := ""
	if writes {
		note = "; nothing was changed"
	}
	switch {
	case notSetUp(cfg):
		return cliframe.Failf("mash is not set up here%s", note).WithHint(setupFix)
	case halfSetUp(cfg):
		return cliframe.Failf("config.json has no \"owner\"%s", note).WithHint(setupFix)
	}
	return nil
}
