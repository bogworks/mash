package endpoint

import (
	"slices"
	"testing"
)

// The server's /connz names a connection by the endpoint's whole address, so two endpoints with the same last part in
// different groups are told apart.
func TestConnectionNameIsTheFullAddress(t *testing.T) {
	f := newFixture(t)
	dev, ops := f.provision(t, "dev", "e01"), f.provision(t, "ops", "e01")
	f.serveAt(t, dev, noPrompt)
	f.serveAt(t, ops, noPrompt)
	got := f.e.ConnNames(t)
	for _, want := range []string{"mash " + dev.String(), "mash " + ops.String()} {
		if !slices.Contains(got, want) {
			t.Errorf("connection names %q lack %q", got, want)
		}
	}
	if slices.Contains(got, "mash e01") {
		t.Errorf("connection names %q hold the bare name", got)
	}
}
