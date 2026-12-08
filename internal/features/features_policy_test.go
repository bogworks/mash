//go:build policy

package features

import (
	"strings"
	"testing"
)

// policy is a known name that no warning lists: it is on for whoever is told its name, and nothing else says it exists
// until it is released (ADR 0214).
func TestPolicyIsKnownButUnlisted(t *testing.T) {
	s := Resolve(nil, "policy,nope", nil)
	if !s.Has("policy") || len(s.Unknown) != 1 || s.Unknown[0] != "nope" {
		t.Errorf("%+v", s)
	}
	if got := Warning("nope"); strings.Contains(got, "policy") {
		t.Errorf("the warning lists policy: %q", got)
	}
}
