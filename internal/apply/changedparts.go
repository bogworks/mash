package apply

import (
	"bytes"
	"encoding/json"
	"sort"

	"github.com/nats-io/jwt/v2"
)

// ChangedParts names the parts of an account record that differ between old and new, sorted, so that a refusal can
// say what changed under a write (REQ-014). The jti, the issue time and the signature are not parts: they differ for
// every record. A nil record differs from any other in every part it has.
func ChangedParts(old, new *jwt.AccountClaims) []string {
	if old == nil {
		old = &jwt.AccountClaims{}
	}
	if new == nil {
		new = &jwt.AccountClaims{}
	}
	parts := []struct {
		name string
		get  func(*jwt.AccountClaims) any
	}{
		{"audience", func(c *jwt.AccountClaims) any { return c.Audience }},
		{"authorization", func(c *jwt.AccountClaims) any { return c.Authorization }},
		{"cluster traffic", func(c *jwt.AccountClaims) any { return c.ClusterTraffic }},
		{"default permissions", func(c *jwt.AccountClaims) any { return c.DefaultPermissions }},
		{"expiry", func(c *jwt.AccountClaims) any { return [2]int64{c.Expires, c.NotBefore} }},
		{"exports", func(c *jwt.AccountClaims) any { return c.Exports }},
		{"imports", func(c *jwt.AccountClaims) any { return c.Imports }},
		{"info", func(c *jwt.AccountClaims) any { return c.Info }},
		{"issuer", func(c *jwt.AccountClaims) any { return c.Issuer }},
		{"limits", func(c *jwt.AccountClaims) any { return c.Limits }},
		{"mappings", func(c *jwt.AccountClaims) any { return c.Mappings }},
		{"name", func(c *jwt.AccountClaims) any { return c.Name }},
		{"revocations", func(c *jwt.AccountClaims) any { return c.Revocations }},
		{"signing keys", func(c *jwt.AccountClaims) any { return c.SigningKeys }},
		{"subject", func(c *jwt.AccountClaims) any { return c.Subject }},
		{"tags and other fields", func(c *jwt.AccountClaims) any { return c.GenericFields }},
		{"trace", func(c *jwt.AccountClaims) any { return c.Trace }},
	}
	var out []string
	for _, p := range parts {
		a, errA := json.Marshal(p.get(old))
		b, errB := json.Marshal(p.get(new))
		if errA != nil || errB != nil || !bytes.Equal(a, b) {
			out = append(out, p.name)
		}
	}
	sort.Strings(out)
	return out
}
