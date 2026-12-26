package main

import (
	"log"
	"os"

	"github.com/bogworks/mash/internal/config"
	"github.com/bogworks/mash/internal/endpoint"
	"github.com/bogworks/mash/internal/sapsdk/discovery"
)

// commandOptions completes o with what every endpoint of this command has: the core prints nothing by itself, so the
// command gives it standard error, with the prefixes the command's lines carry, and the S5 checks of discovery
// (REQ-016, TO-12), which every endpoint of the mash command has. Every open goes through here.
func commandOptions(cfg config.Config, o endpoint.ClientOptions) endpoint.ClientOptions {
	o.Log = log.New(os.Stderr, "mash["+cfg.DisplayName()+"]: ", 0)
	o.PlainLog = log.New(os.Stderr, "mash: ", 0)
	o.VerifyDiscovery = discovery.VerifyView
	return o
}
