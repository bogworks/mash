package main

import (
	"github.com/bogworks/mash/internal/cliframe"
	"github.com/bogworks/mash/internal/config"
)

// setupFix is the hint toward setting mash up: init's own help, which names no setup file, as none may exist yet. The
// "not set up" messages, doctor's config row and its other fixes that are `mashctl init` carry it (ADR 0168). A
// refusal that init itself prints after reading a setup file may name `mashctl init --config` instead.
const setupFix = "mashctl init --help"

// notSetUp reports that mash has not been set up here: no server is configured and there is no config.json either.
// A config.json with no server, or a server with no owner, is configured part way and has its own words.
func notSetUp(cfg config.Config) bool {
	return cfg.URL == "" && cfg.File == ""
}

// notSetUpErr is the one refusal of a verb that needs configuration when there is none, the same for every verb. A
// verb that changes something passes writes, and the message says nothing was changed. It returns nil when the
// configuration names a server and an owner (credentials are another check).
func notSetUpErr(cfg config.Config, writes bool) *cliframe.Error {
	note := ""
	if writes {
		note = "; nothing was changed"
	}
	switch {
	case notSetUp(cfg):
		return cliframe.Failf("mash is not set up here%s", note).WithHint(setupFix)
	case cfg.URL == "":
		return cliframe.Failf("no server is configured: set MASH_SERVER, or \"servers\" in config.json%s", note).WithWrap().WithHint("mashctl doctor")
	case cfg.Owner == "" && cfg.File != "":
		return cliframe.Failf("config.json has no \"owner\"%s", note).WithHint(setupFix)
	case cfg.Owner == "":
		return cliframe.Failf("no owner is set: use --endpoint OWNER.GROUP.NAME, MASH_ENDPOINT, or \"owner\" in config.json%s", note).WithWrap().WithHint("mashctl doctor")
	}
	return nil
}
