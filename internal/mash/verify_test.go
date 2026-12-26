package mash

import (
	"testing"

	"github.com/bogworks/mash/internal/testenv"
)

// An Endpoint of this package always has the checks of discovery on: there is no option that turns them off.
func TestOpenAlwaysVerifiesDiscovery(t *testing.T) {
	d := start(t, testenv.Options{})
	o, _ := d.add(t, "alice.g.a")
	if !openOK(t, o).ep.VerifiesDiscovery() {
		t.Fatal("Open gave an endpoint that does not verify discovery")
	}
}
