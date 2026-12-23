package policyserve

import (
	"context"
	"strings"
	"testing"

	"github.com/bogworks/mash/internal/apply"
	"github.com/bogworks/mash/internal/listset"
)

// With three servers declared and two replies, AddEndpoint refuses: a retry where only the servers that hold the new
// key answer must not take the done path.
func TestAddEndpointRefusesWhenAServerIsSilent(t *testing.T) {
	w := newBaseWorld(t, 3)
	tok, _ := w.record(t, "x", w.op)
	w.iss.Resolver = baseResolver{applied: map[string]apply.Applied{"A": {JWT: tok}, "B": {JWT: tok}}}
	_, _, err := w.iss.AddEndpoint(context.Background(), listset.EndpointTemplate{Sender: "foo.d.x"})
	if err == nil || !strings.Contains(err.Error(), "only 2 of 3 servers answered") {
		t.Fatalf("err = %v, want only 2 of 3 servers answered", err)
	}
}
