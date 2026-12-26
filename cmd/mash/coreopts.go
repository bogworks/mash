package main

import (
	"log"
	"os"

	"github.com/bogworks/mash/internal/config"
	"github.com/bogworks/mash/internal/endpoint"
)

// commandOptions completes o with what every endpoint of this command has: the core prints nothing by itself, so the
// command gives it standard error, with the prefixes the command's lines carry. Every open goes through here.
func commandOptions(cfg config.Config, o endpoint.ClientOptions) endpoint.ClientOptions {
	o.Log = log.New(os.Stderr, "mash["+cfg.DisplayName()+"]: ", 0)
	o.PlainLog = log.New(os.Stderr, "mash: ", 0)
	return o
}
