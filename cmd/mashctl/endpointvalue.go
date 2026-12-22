package main

import (
	"github.com/bogworks/mash/internal/cliframe"
	"github.com/bogworks/mash/internal/cmdcore"
	"github.com/bogworks/mash/internal/config"
	"github.com/bogworks/mash/internal/sap"
)

// badEndpointValue is the usage error of an endpoint the person gave that is not an address, named for where it was
// given: the --endpoint flag when it was typed, MASH_ENDPOINT when it came from the environment. The value is shown
// as a usage error shows an argument (cmdcore.Echo): not at all when it is long, looks like a secret or has a user. It is nil when there is no
// endpoint set this way, or when it is an address; a config.json "endpoint" is left to config.Load.
func badEndpointValue(lookup config.Lookup, args []string) *cliframe.Error {
	v, ok := lookup("MASH_ENDPOINT")
	if !ok || v == "" {
		return nil
	}
	if _, err := sap.ParseAddress(v); err == nil {
		return nil
	}
	given := "MASH_ENDPOINT"
	if fl, ok := lookup(config.FlagSourcePrefix + "MASH_ENDPOINT"); ok && fl != "" {
		given = fl
	}
	const want = "an endpoint address is owner.group.name, for example alice.dev.design"
	e := cliframe.Usagef("%s is not an endpoint address: %s", given, want)
	if shown, ok := cmdcore.Echo(v); ok {
		e = cliframe.Usagef("%s %q is not an endpoint address: %s", given, shown, want)
	}
	return e.WithHint(verbHint(args))
}
