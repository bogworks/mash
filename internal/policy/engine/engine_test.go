package engine

import (
	"reflect"
	"testing"

	"github.com/bogworks/mash/internal/listset"
	"github.com/bogworks/mash/internal/policyapply"
)

func set(senders ...string) *listset.Compiled {
	c := &listset.Compiled{Owner: "o"}
	for _, s := range senders {
		c.Endpoints = append(c.Endpoints, listset.EndpointTemplate{Sender: s, Name: "n-" + s})
	}
	return c
}

func TestWitnessCreds(t *testing.T) {
	cred := func(s string) policyapply.ProbeCred { return policyapply.ProbeCred{Sender: s, Name: "n-" + s} }
	removed := func(s string) []policyapply.RemovedReach { return []policyapply.RemovedReach{{Sender: s}} }
	cases := []struct {
		name         string
		prev, target *listset.Compiled
		exp          policyapply.Expect
		want         []policyapply.ProbeCred
	}{
		{"first policy: every target endpoint", nil, set("a", "b"), policyapply.Expect{}, []policyapply.ProbeCred{cred("a"), cred("b")}},
		{"removed reach: only that sender", set("a", "b"), set("a", "b"), policyapply.Expect{Removed: removed("b")}, []policyapply.ProbeCred{cred("b")}},
		{"removed sender: its previous identity", set("a", "b"), set("a"), policyapply.Expect{RemovedSenders: []string{"b"}}, []policyapply.ProbeCred{cred("b")}},
		{"both", set("a", "b", "c"), set("a", "b"), policyapply.Expect{Removed: removed("a"), RemovedSenders: []string{"c"}}, []policyapply.ProbeCred{cred("a"), cred("c")}},
		{"nothing", set("a"), set("a"), policyapply.Expect{}, nil},
	}
	for _, c := range cases {
		if got := WitnessCreds(c.prev, c.target, c.exp); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: got %v want %v", c.name, got, c.want)
		}
	}
}
