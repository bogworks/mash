//go:build e2e

package policye2e

import (
	"context"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

var acctRE = regexp.MustCompile(`(?m)^account (A[A-Z2-7]{20,})`)

// migrate gives the acme endpoints their per-endpoint keys and credentials with the real scripts/policymigrate, as the
// release guide says (keys, credentials, deliver, receive on the endpoint's host, revoke), and puts the endpoints back
// online on their new credentials. The templates are then exactly the 0.5.x permissions: no reach changes, and no
// policy is in force yet. The globex endpoint is not migrated: it stays on its old credential.
func (d *deployment) migrate(ctx context.Context, t *testing.T) {
	t.Helper()
	note("\n#### migration (scripts/policymigrate)\n")
	pm := func(args ...string) result {
		return d.admin(ctx, append([]string{"policymigrate"}, args...)...)
	}
	if r := pm("keys", "-owner", "acme"); r.RC != 0 {
		t.Fatalf("policymigrate keys failed")
	}
	if r := pm("credentials", "-owner", "acme"); r.RC != 0 {
		t.Fatalf("policymigrate credentials failed")
	}
	out := filepath.Join(d.dir, "delivery")
	r := pm("deliver", "-owner", "acme", "-out", out)
	if r.RC != 0 {
		t.Fatalf("policymigrate deliver failed")
	}
	m := acctRE.FindStringSubmatch(r.Out)
	if m == nil {
		t.Fatalf("policymigrate deliver printed no account")
	}
	d.account = m[1]
	for _, a := range acmeEndpoints {
		jf := filepath.Join(d.epDir, "delivery", a+".jwt")
		if err := d.ep.putFile(ctx, filepath.Join(out, a+".jwt"), jf, 0o600); err != nil {
			t.Fatal(err)
		}
		r := d.ep.run(ctx, nil, d.epPMig, "receive", "-jwt", jf, "-creds", d.epCreds(a), "-account", d.account, "-address", a)
		if r.RC != 0 || !strings.Contains(r.Out, "replaced") {
			t.Fatalf("policymigrate receive %s failed", a)
		}
	}
	for _, a := range acmeEndpoints {
		d.startServe(ctx, t, a)
	}
	d.waitOnline(ctx, t, acmeEndpoints...)
	// revoke proves each endpoint seen on its new credential, then revokes the old one
	var last result
	for i := 0; i < 5; i++ {
		last = pm("revoke", "-owner", "acme")
		if last.RC == 0 {
			break
		}
		time.Sleep(3 * time.Second)
	}
	if last.RC != 0 {
		t.Fatalf("policymigrate revoke failed")
	}
	pm("status", "-owner", "acme")
	d.migrated = true
}
