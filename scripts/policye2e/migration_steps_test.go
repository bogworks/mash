//go:build e2e

package policye2e

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/jwt/v2"
	"github.com/nats-io/nats.go"

	"github.com/bogworks/mash/internal/natsauth"
)

// migConnectWith connects to the server with these credentials alone, as an endpoint would, and closes at once. The error
// is the server's answer.
func (d *deployment) migConnectWith(ctx context.Context, t *testing.T, creds []byte) error {
	t.Helper()
	c := d.driver(ctx, t)
	nc, err := nats.Connect(d.url, append(append([]nats.Option{}, natsauth.TLSOptions(c.cfg.TLSCA, "", "")...),
		natsauth.UserCredentialBytes(creds), nats.Name("policye2e-migsteps"), nats.NoReconnect(), nats.Timeout(10*time.Second))...)
	if err != nil {
		return err
	}
	nc.Close()
	return nil
}

// migAuthRefusal says whether err is the server refusing the credential (and not a network or timeout error).
func migAuthRefusal(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, nats.ErrAuthorization) || errors.Is(err, nats.ErrAuthExpired) {
		return true
	}
	s := strings.ToLower(err.Error())
	return strings.Contains(s, "authorization violation") || strings.Contains(s, "authentication")
}

// migAccountNow is the account JWT the server holds now.
func (d *deployment) migAccountNow(ctx context.Context, t *testing.T) (*jwt.AccountClaims, string) {
	t.Helper()
	v := d.driver(ctx, t)
	tok, err := v.res.Lookup(ctx, v.account)
	if err != nil {
		t.Fatalf("read the account JWT: %v", err)
	}
	ac, err := jwt.DecodeAccountClaims(tok)
	if err != nil {
		t.Fatalf("decode the account JWT: %v", err)
	}
	return ac, tok
}

// migWithoutKeys is the JSON of the account claims with the named signing keys removed and the record's own id and issue
// time left out: what the record says apart from those keys.
func migWithoutKeys(t *testing.T, tok string, drop []string) string {
	t.Helper()
	ac, err := jwt.DecodeAccountClaims(tok)
	if err != nil {
		t.Fatal(err)
	}
	ac.SigningKeys.Remove(drop...)
	ac.ID, ac.IssuedAt = "", 0
	b, err := json.Marshal(ac)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func migSum(b []byte) string { h := sha256.Sum256(b); return hex.EncodeToString(h[:]) }

// migCredsOnHost reads the endpoint's creds file on the endpoint host.
func (d *deployment) migCredsOnHost(ctx context.Context, t *testing.T, a string) []byte {
	t.Helper()
	raw, err := d.ep.get(ctx, d.epCreds(a))
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// migWaitConnectedAt waits until the server shows addr connected with a credential issued at iat.
func (d *deployment) migWaitConnectedAt(ctx context.Context, t *testing.T, addr string, iat int64) {
	t.Helper()
	deadline := time.Now().Add(45 * time.Second)
	for {
		for _, c := range d.connz(ctx, t) {
			if c.UserName == addr && c.IssuedAt == iat {
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s is not connected on the credential issued at %d", addr, iat)
		}
		time.Sleep(time.Second)
	}
}

// migRestartOnNew stops the endpoint's serve, starts it again so it connects with what its creds file holds now, and
// waits until the server shows it on that credential.
func (d *deployment) migRestartOnNew(ctx context.Context, t *testing.T, a string) {
	t.Helper()
	d.stopServe(a)
	d.startServe(ctx, t, a)
	uc, err := credsClaims(d.migCredsOnHost(ctx, t, a))
	if err != nil {
		t.Fatal(err)
	}
	d.migWaitConnectedAt(ctx, t, a, uc.IssuedAt)
}

// AT-016: the migration, one step at a time, with the real scripts/policymigrate. (d.migrate runs the same steps in one
// go; this test looks at what each step does and does not do.)
func TestE2EMigrationSteps(t *testing.T) {
	record(t)
	d := newDeployment(t, "migsteps", t.Cleanup)
	ctx := ctxT(t)
	v := d.driver(ctx, t)
	d.account = v.account
	pm := func(args ...string) result { return d.admin(ctx, append([]string{"policymigrate"}, args...)...) }

	// the endpoints are online before the migration, as the release guide has it
	for _, a := range acmeEndpoints {
		d.startServe(ctx, t, a)
	}
	d.waitOnline(ctx, t, acmeEndpoints...)

	// ---- 0. before
	note("\n#### step 0: before\n")
	d.expectMail(ctx, t, design, build)
	oldCreds := map[string][]byte{}
	oldSum := map[string]string{}
	oldIat := map[string]int64{}
	userKey := map[string]string{}
	cidsBefore := map[string][]uint64{}
	conns := d.connz(ctx, t)
	for _, a := range acmeEndpoints {
		raw := d.migCredsOnHost(ctx, t, a)
		uc, err := credsClaims(raw)
		if err != nil {
			t.Fatal(err)
		}
		oldCreds[a], oldSum[a], oldIat[a], userKey[a] = raw, migSum(raw), uc.IssuedAt, uc.Subject
		cidsBefore[a] = cidsOf(conns, a)
		if len(cidsBefore[a]) == 0 {
			t.Fatalf("%s is not connected before the migration", a)
		}
		if uc.Issuer != v.account {
			t.Fatalf("%s: the credential is not signed by the account key before the migration", a)
		}
	}
	step(t, "before: %d endpoints online with their 0.5.x credentials (sha256 and connection ids recorded)", len(acmeEndpoints))
	acBefore, tokBefore := d.migAccountNow(ctx, t)
	keysBefore := acBefore.SigningKeys.Keys()
	revBefore := maps.Clone(acBefore.Revocations)

	// ---- 1. keys
	note("\n#### step 1: keys\n")
	if r := pm("keys", "-owner", "acme"); r.RC != 0 || !strings.Contains(r.Out, "keys: 3 endpoints, one key each, written and proved on every server") {
		t.Fatalf("policymigrate keys (exit %d) did not report 3 endpoints written and proved", r.RC)
	}
	acKeys, tokKeys := d.migAccountNow(ctx, t)
	var added []string
	for _, k := range acKeys.SigningKeys.Keys() {
		if !slices.Contains(keysBefore, k) {
			added = append(added, k)
		}
	}
	if len(added) != len(acmeEndpoints) {
		t.Errorf("the account JWT holds %d new signing keys, want %d (one per acme endpoint)", len(added), len(acmeEndpoints))
	}
	roles := map[string]bool{}
	for _, k := range added {
		sc, _ := acKeys.SigningKeys.GetScope(k)
		if us, ok := sc.(*jwt.UserScope); ok {
			roles[us.Role] = true
		}
	}
	for _, a := range acmeEndpoints {
		if !roles[a] {
			t.Errorf("no new scoped signing key has the role %s", a)
		}
	}
	for _, k := range keysBefore {
		if !acKeys.SigningKeys.Contains(k) {
			t.Errorf("the signing key %s was in the account JWT before and is gone", k)
		}
	}
	if migWithoutKeys(t, tokBefore, nil) != migWithoutKeys(t, tokKeys, added) {
		t.Errorf("the account JWT changed in more than the %d new signing keys", len(added))
	}
	if !maps.Equal(acKeys.Revocations, revBefore) && len(acKeys.Revocations)+len(revBefore) > 0 {
		t.Errorf("the revocations of the account JWT changed in step 1")
	}
	step(t, "keys: exit 0, the account JWT holds exactly %d more signing keys (roles %v), nothing else in it changed", len(added), acmeEndpoints)
	d.expectMail(ctx, t, design, build)
	conns = d.connz(ctx, t)
	for _, a := range acmeEndpoints {
		if got := d.migCredsOnHost(ctx, t, a); migSum(got) != oldSum[a] {
			t.Errorf("%s: the creds file changed in step 1", a)
		}
		if !slices.Equal(cidsOf(conns, a), cidsBefore[a]) {
			t.Errorf("%s: connection ids %v, were %v: it was disconnected in step 1", a, cidsOf(conns, a), cidsBefore[a])
		}
	}
	step(t, "keys: reach unchanged (mail design -> build delivered), credentials and connection ids unchanged")

	// ---- 2. credentials, deliver
	note("\n#### step 2: credentials and deliver\n")
	if r := pm("credentials", "-owner", "acme"); r.RC != 0 || !strings.Contains(r.Out, "credentials: 3 new, 0 already there") {
		t.Fatalf("policymigrate credentials (exit %d) did not report 3 new", r.RC)
	}
	out := filepath.Join(d.dir, "delivery")
	if r := pm("deliver", "-owner", "acme", "-out", out); r.RC != 0 || !strings.Contains(r.Out, "deliver: 3 files in "+out) {
		t.Fatalf("policymigrate deliver (exit %d) did not report 3 files", r.RC)
	}
	pubs, err := v.ks.EndpointPublics()
	if err != nil {
		t.Fatal(err)
	}
	newIat := map[string]int64{}
	for _, a := range acmeEndpoints {
		raw, err := os.ReadFile(filepath.Join(out, a+".jwt"))
		if err != nil {
			t.Fatal(err)
		}
		uc, err := jwt.DecodeUserClaims(strings.TrimSpace(string(raw)))
		if err != nil {
			t.Fatalf("%s: the delivered file is not a user JWT: %v", a, err)
		}
		newIat[a] = uc.IssuedAt
		if uc.Issuer != pubs[a] || uc.Issuer == v.account {
			t.Errorf("%s: delivered credential issuer %s, want the endpoint's own key %s", a, uc.Issuer, pubs[a])
		}
		if uc.Subject != userKey[a] {
			t.Errorf("%s: delivered credential is for key %s, want the same key %s", a, uc.Subject, userKey[a])
		}
		if uc.IssuedAt <= oldIat[a] {
			t.Errorf("%s: delivered credential issued at %d, not later than the old one at %d", a, uc.IssuedAt, oldIat[a])
		}
		if err := d.migConnectWith(ctx, t, oldCreds[a]); err != nil {
			t.Errorf("%s: the old credential stopped working in step 2: %v", a, err)
		}
	}
	step(t, "credentials, deliver: 3 files, each signed by its endpoint's own key, later than the old credential; the old credentials still connect")

	// ---- 3. receive: design twice, build; deploy not yet
	note("\n#### step 3: receive\n")
	recv := func(a string) result {
		jf := filepath.Join(d.epDir, "delivery", a+".jwt")
		if err := d.ep.putFile(ctx, filepath.Join(out, a+".jwt"), jf, 0o600); err != nil {
			t.Fatal(err)
		}
		return d.ep.run(ctx, nil, d.epPMig, "receive", "-jwt", jf, "-creds", d.epCreds(a), "-account", d.account, "-address", a)
	}
	if r := recv(design); r.RC != 0 || !strings.Contains(r.Out, "replaced; same key, issued at") {
		t.Fatalf("receive for design (exit %d) did not replace its creds file", r.RC)
	}
	// A second receive over the same file. The same delivered credential is not later than the one the file holds now,
	// so receive's own check 5 refuses it and changes nothing; a warning that a file is written over is deliver's
	// (an existing delivered file is written over with a warning), asserted next.
	r := recv(design)
	note("second receive for design: exit %d", r.RC)
	if r.RC == 0 {
		t.Errorf("a second receive of the same credential over the file exited 0, want a check 5 refusal")
	}
	if !strings.Contains(r.Out, "check 5 of 5 failed") || !strings.Contains(r.Out, "nothing was changed") {
		t.Errorf("second receive output does not say check 5 failed and nothing was changed: %q", r.Out)
	}
	r = pm("deliver", "-owner", "acme", "-out", out)
	// one warning per file, each line wraps at 80 columns, so count on the folded output
	if n := strings.Count(strings.Join(strings.Fields(r.Out), " "), "already existed and was written over"); r.RC != 0 || n != len(acmeEndpoints) {
		t.Errorf("deliver over existing files (exit %d) warned %d times that a file was written over, want %d; output:\n%s", r.RC, n, len(acmeEndpoints), r.Out)
	}
	if r := recv(build); r.RC != 0 || !strings.Contains(r.Out, "replaced") {
		t.Fatalf("receive for build (exit %d) failed", r.RC)
	}
	if migSum(d.migCredsOnHost(ctx, t, deploy)) != oldSum[deploy] {
		t.Errorf("deploy's creds file changed before its receive")
	}
	step(t, "receive: design and build on their new credentials; a second receive over the same file is refused by check 5 with nothing changed; deliver over existing files warns it wrote over them; deploy not yet received")

	// ---- 4. revoke before deploy was seen on its new credential
	note("\n#### step 4: revoke with deploy not seen on its new credential\n")
	d.migRestartOnNew(ctx, t, design)
	d.migRestartOnNew(ctx, t, build)
	r = pm("revoke", "-owner", "acme")
	if r.RC == 0 {
		t.Errorf("revoke exited 0 with deploy still on its old credential, want a refusal")
	}
	flatRevoke := strings.Join(strings.Fields(r.Out), " ")
	if !regexp.MustCompile(`(^| )` + regexp.QuoteMeta(deploy) + ` not proved\b`).MatchString(flatRevoke) {
		t.Errorf("revoke does not name %s as not proved: %q", deploy, r.Out)
	}
	for _, a := range []string{design, build} {
		if regexp.MustCompile(`(^| )` + regexp.QuoteMeta(a) + ` not proved\b`).MatchString(flatRevoke) {
			t.Errorf("revoke names %s as not proved though it was proved on its new credential: %q", a, r.Out)
		}
	}
	if !strings.Contains(flatRevoke, "their old credentials still work") {
		t.Errorf("revoke does not say the unproved endpoints' old credentials still work")
	}
	acMid, _ := d.migAccountNow(ctx, t)
	if _, ok := acMid.Revocations[userKey[deploy]]; ok {
		t.Errorf("deploy's key is revoked though it was never seen on its new credential")
	}
	for _, a := range []string{design, build} {
		if at, ok := acMid.Revocations[userKey[a]]; !ok || at != newIat[a]-1 {
			t.Errorf("%s was proved on its new credential: want its old credential revoked at %d, got %d (present %v)", a, newIat[a]-1, at, ok)
		}
	}
	if len(acMid.Revocations) != len(revBefore)+2 {
		t.Errorf("the account JWT holds %d revocations, want %d (design and build only)", len(acMid.Revocations), len(revBefore)+2)
	}
	if err := d.migConnectWith(ctx, t, oldCreds[deploy]); err != nil {
		t.Errorf("deploy's old credential stopped working though revoke refused for it: %v", err)
	}
	step(t, "revoke refused (exit %d) naming %s, not proved; its key is not revoked and its old credential still connects", r.RC, deploy)
	// deploy is named before step 4 also by status
	// the SEEN column (the fourth) is "no" for deploy and "yes" for design
	if r := pm("status", "-owner", "acme"); r.RC != 0 {
		t.Errorf("policymigrate status exited %d", r.RC)
	} else {
		seen := func(a string) string {
			for _, l := range strings.Split(r.Out, "\n") {
				if f := strings.Fields(l); len(f) >= 4 && f[0] == a {
					return f[3]
				}
			}
			return "(no row)"
		}
		if sd, sg := seen(deploy), seen(design); sd != "no" || sg != "yes" {
			t.Errorf("status SEEN column: %s %q, %s %q; want \"no\" and \"yes\"; output:\n%s", deploy, sd, design, sg, r.Out)
		}
	}

	if r := recv(deploy); r.RC != 0 || !strings.Contains(r.Out, "replaced") {
		t.Fatalf("receive for deploy (exit %d) failed", r.RC)
	}
	d.migRestartOnNew(ctx, t, deploy)
	if r := pm("revoke", "-owner", "acme"); r.RC != 0 || !strings.Contains(r.Out, "Done: every old credential is revoked") {
		t.Fatalf("revoke after deploy was seen on its new credential (exit %d) did not finish", r.RC)
	}
	acEnd, _ := d.migAccountNow(ctx, t)
	for _, a := range acmeEndpoints {
		if at := acEnd.Revocations[userKey[a]]; at != newIat[a]-1 {
			t.Errorf("%s: revoked at %d, want %d", a, at, newIat[a]-1)
		}
	}
	step(t, "revoke: after deploy connected on its new credential, exit 0, every old credential revoked")

	// ---- 5. after
	note("\n#### step 5: after\n")
	for _, a := range acmeEndpoints {
		if err := d.migConnectWith(ctx, t, oldCreds[a]); err == nil {
			t.Errorf("%s: the old credential still connects", a)
		} else if !migAuthRefusal(err) {
			t.Errorf("%s: the old credential failed, but not with an authentication refusal: %v", a, err)
		}
		nc, _ := d.natsAs(ctx, t, a)
		if !nc.IsConnected() {
			t.Errorf("%s: the new credential does not connect", a)
		}
	}
	step(t, "old credentials refused with an authentication refusal; new credentials accepted")
	d.expectMail(ctx, t, design, build)
	d.expectMail(ctx, t, build, design)
	d.expectMail(ctx, t, deploy, design)
}
