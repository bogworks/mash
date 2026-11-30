package apply

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nats-io/jwt/v2"
	"github.com/nats-io/nkeys"
)

func scopedClaims(t *testing.T, keys ...string) *jwt.AccountClaims {
	t.Helper()
	acct, _ := nkeys.CreateAccount()
	pub, _ := acct.PublicKey()
	cl := jwt.NewAccountClaims(pub)
	for _, k := range keys {
		sc := jwt.NewUserScope()
		sc.Key = k
		sc.Role = "r"
		sc.Template.Permissions.Sub.Allow.Add(zoneLine)
		cl.SigningKeys.AddScopedSigner(sc)
	}
	return cl
}

func newPub(t *testing.T) string {
	t.Helper()
	kp, _ := nkeys.CreateAccount()
	p, _ := kp.PublicKey()
	return p
}

func TestHasZoneScopeExemptsOwnerGroupSigners(t *testing.T) {
	group, zone := newPub(t), newPub(t)
	groups := map[string]bool{group: true}
	if HasZoneScope(scopedClaims(t, group), groups) {
		t.Fatal("an owner group signer alone is not a zone policy")
	}
	if !HasZoneScope(scopedClaims(t, zone), groups) {
		t.Fatal("an unknown scoped signer is a zone key")
	}
	if !HasZoneScope(scopedClaims(t, group, zone), groups) {
		t.Fatal("a zone key beside a group signer is still a zone policy")
	}
	if HasZoneScope(nil, groups) {
		t.Fatal("no JWT has no policy")
	}
}

// AppliedZonePolicy checks every server's copy of the account JWT, not only the newest (ADR 0091).
func TestAppliedZonePolicyChecksEveryCopy(t *testing.T) {
	ks, op, acct := baseEnv(t)
	zone := newPub(t)
	zoned := tokenAt(t, op, scopedClaims2(acct, zone), 1000)
	clean := tokenAt(t, op, jwt.NewAccountClaims(acct), 2000)
	two := ServerSet{Names: []string{"s1", "s2"}, Expected: 2}
	ask := func(fk *fake) (bool, error) { return AppliedZonePolicy(context.Background(), fk, ks, 2) }

	if got, err := ask(&fake{servers: two, all: []string{clean, zoned}}); err != nil || !got {
		t.Fatalf("older copy with a zone scope: %v %v", got, err)
	}
	if got, err := ask(&fake{servers: two, all: []string{clean, clean}}); err != nil || got {
		t.Fatalf("clean copies: %v %v", got, err)
	}
	if got, err := ask(&fake{servers: two, all: []string{clean, ""}}); err != nil || got {
		t.Fatalf("an empty reply is fine: %v %v", got, err)
	}
	foreign, _ := nkeys.CreateOperator()
	bad := tokenAt(t, foreign, jwt.NewAccountClaims(acct), 1)
	if got, err := ask(&fake{servers: two, all: []string{clean, bad}}); err == nil || got {
		t.Fatalf("an unverifiable copy: %v %v", got, err)
	}
	if got, err := ask(&fake{servers: two, all: []string{zoned}}); err == nil || got || !strings.Contains(err.Error(), "only 1 of 2 servers answered: a server may be down (bring it back and run the command again), or the server count is wrong (list every server under `servers` in the setup file and run mashctl init --config)") {
		t.Fatalf("fewer replies than servers: %v %v", got, err)
	}
	if err := RefuseZonePolicy(context.Background(), &fake{servers: two, all: []string{zoned}}, ks, 2, errors.New("applied")); err == nil || strings.Contains(err.Error(), "zone") || !strings.HasPrefix(err.Error(), "only 1 of 2 servers answered: ") {
		t.Fatalf("the refusal names zones or the wrong fix: %v", err)
	}
	if got, err := ask(&fake{servers: two, serversErr: errors.New("boom"), all: []string{zoned, zoned}}); err == nil || got {
		t.Fatalf("servers error: %v %v", got, err)
	}
	// an owner group signer alone is not a zone policy
	kp, err := ks.GroupKey("foo.c", true)
	if err != nil {
		t.Fatal(err)
	}
	grp := tokenAt(t, op, scopedClaims2(acct, pubOf(t, kp)), 3000)
	kp.Wipe()
	if got, err := ask(&fake{servers: two, all: []string{grp, grp}}); err != nil || got {
		t.Fatalf("group-key-only copy: %v %v", got, err)
	}
}

func scopedClaims2(acct string, keys ...string) *jwt.AccountClaims {
	cl := jwt.NewAccountClaims(acct)
	for _, k := range keys {
		sc := jwt.NewUserScope()
		sc.Key, sc.Role = k, "r"
		sc.Template.Permissions.Sub.Allow.Add(zoneLine)
		cl.SigningKeys.AddScopedSigner(sc)
	}
	return cl
}

// zoneLine is the old zone form agents.mail.*.<owner>.<zone>.<name>, which only an older release's zone compiler issued.
const zoneLine = "agents.mail.*.acme.ops.{{name()}}"

func scopeWith(role string, sub ...string) *jwt.UserScope {
	sc := jwt.NewUserScope()
	sc.Role = role
	for _, s := range sub {
		sc.Template.Permissions.Sub.Allow.Add(s)
	}
	return sc
}

func TestIsZoneScope(t *testing.T) {
	var nilScope *jwt.UserScope
	denyOnly := jwt.NewUserScope()
	denyOnly.Template.Permissions.Pub.Deny.Add("agents.mail.*.b.c.{{name()}}")
	for _, tc := range []struct {
		name string
		sc   jwt.Scope
		want bool
	}{
		{"zone line", scopeWith("z", zoneLine), true},
		{"zone line in a deny list", denyOnly, true},
		{"foreign other.tool", scopeWith("other-tool", "other.tool.>"), false},
		{"five tokens", scopeWith("other-tool", "agents.mail.x.y.z"), false},
		{"seven tokens", scopeWith("other-tool", "agents.mail.a.b.c.d.e"), false},
		{"six tokens, not mail", scopeWith("other-tool", "agents.inbox.a.b.c.d"), false},
		{"six tokens, agent slot is not *", scopeWith("other-tool", "agents.mail.cc.acme.ops.bob"), false},
		{"empty template", scopeWith("other-tool"), false},
		{"nil scope", nil, false},
		{"typed nil scope", nilScope, false},
		{"historical no-wildcard zone key", historicalZoneScope(false), true},
		{"historical zone key with deny lines", historicalZoneScope(true), true},
		{"0.6.0 four-token templates", scopeWith("g", "agents.mail.alice.{{tag(allow)}}", "agents.hb.alice.{{tag(allow)}}"), false},
		{"foreign orders and inbox", scopeWith("orders", "orders.>", "_INBOX.>"), false},
		{"five tokens, slot is not *", scopeWith("x", "agents.mail.bob.alice.{{tag(allow)}}"), false},
		{"five tokens, other tag", scopeWith("x", "agents.mail.*.alice.{{tag(other)}}"), false},
		{"hb is not a zone verb", scopeWith("x", "agents.hb.*.alice.{{tag(allow)}}"), false},
	} {
		if got := IsZoneScope(tc.sc); got != tc.want {
			t.Errorf("%s: IsZoneScope = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// historicalZoneScope is the scope of a zone key as the old zone compiler (ZonePermissions, ZonePermissionsWithDeny,
// removed with ADR 0091) built it for a zone with no wildcard grants: no six-token line, only the tag lines.
func historicalZoneScope(withDeny bool) *jwt.UserScope {
	sc := jwt.NewUserScope()
	sc.Role = "legacy"
	p := &sc.Template.Permissions
	p.Pub.Allow.Add("agents.mail.*.alice.{{tag(allow)}}", "agents.prompt.*.alice.{{tag(allow)}}", "agents.status.*.alice.{{tag(allow)}}")
	if withDeny {
		p.Pub.Deny.Add("agents.mail.*.alice.{{tag(deny)}}", "agents.prompt.*.alice.{{tag(deny)}}", "agents.status.*.alice.{{tag(deny)}}")
	}
	p.Sub.Allow.Add("_INBOX.{{name()}}.>", "agents.prompt.cc.alice.ops.{{name()}}", "agents.status.cc.alice.ops.{{name()}}", "$SRV.>", "agents.hb.*.alice.*")
	return sc
}

func foreignScopedClaims(acct string, key string) *jwt.AccountClaims {
	cl := jwt.NewAccountClaims(acct)
	sc := scopeWith("other-tool", "other.tool.>", "agents.mail.x.y.z")
	sc.Key = key
	cl.SigningKeys.AddScopedSigner(sc)
	return cl
}

func TestHasZoneScopeIgnoresForeignScopedKeys(t *testing.T) {
	group, foreign, zone := newPub(t), newPub(t), newPub(t)
	groups := map[string]bool{group: true}
	if HasZoneScope(foreignScopedClaims(newPub(t), foreign), groups) {
		t.Fatal("another tool's scoped key is not a zone key")
	}
	if !HasZoneScope(scopedClaims(t, foreign, zone), groups) {
		t.Fatal("a zone-shaped key is a zone key")
	}
	// A group signer in groupKeys stays excluded even when its template is zone-shaped.
	if HasZoneScope(scopedClaims(t, group), groups) {
		t.Fatal("a group signer is excluded")
	}
	if HasZoneScope(nil, groups) {
		t.Fatal("nil claims")
	}
}

// A foreign scoped key alone is neither a zone policy nor a finding; a zone-shaped one is both.
func TestForeignScopedKeyIsNoZoneAndNoDrift(t *testing.T) {
	ks, fk := setup(t)
	op, _, _ := ks.Operator()
	foreign := newPub(t)
	resolverToken(t, fk, ks, op, func(cl *jwt.AccountClaims) {
		sc := scopeWith("other-tool", "other.tool.>")
		sc.Key = foreign
		cl.SigningKeys.AddScopedSigner(sc)
	})
	ctx := context.Background()
	fs, err := AccountFindings(ctx, fk, ks, 0)
	if err != nil || len(fs) != 0 {
		t.Fatalf("a foreign scoped key produced findings: %+v %v", fs, err)
	}
	if applied, err := AppliedZonePolicy(ctx, fk, ks, 0); err != nil || applied {
		t.Fatalf("a foreign scoped key reads as a zone policy: %v %v", applied, err)
	}
	if err := RefuseZonePolicy(ctx, fk, ks, 0, errZoneApplied); err != nil {
		t.Fatalf("RefuseZonePolicy: %v", err)
	}

	zone := newPub(t)
	resolverToken(t, fk, ks, op, func(cl *jwt.AccountClaims) {
		sc := scopeWith("legacy", zoneLine)
		sc.Key = zone
		cl.SigningKeys.AddScopedSigner(sc)
	})
	fs, err = AccountFindings(ctx, fk, ks, 0)
	if err != nil || len(fs) != 1 || fs[0].Kind != KindZonePolicyApplied || fs[0].Subject != zone {
		t.Fatalf("a zone key beside a foreign scoped key: %+v %v", fs, err)
	}
	if applied, err := AppliedZonePolicy(ctx, fk, ks, 0); err != nil || !applied {
		t.Fatalf("a zone key is a zone policy: %v %v", applied, err)
	}
	// Revoke refuses on the zone key, names it and not the foreign one, and says it is a zone key.
	_, err = RevokeUsers(ctx, RevokeParams{Keys: ks, Resolver: fk}, []string{userKey(t)})
	if err == nil || !strings.Contains(err.Error(), zone) || strings.Contains(err.Error(), foreign) || !strings.Contains(err.Error(), "zone keys of a zone policy from an older release") {
		t.Fatalf("revoke over a zone key: %v", err)
	}
	if fk.pushes != 0 {
		t.Fatal("pushed")
	}
}

// A foreign scoped key is carried unchanged by a revoke, like a plain one.
func TestRevokeCarriesForeignScopedSigningKeys(t *testing.T) {
	ks, fk := setup(t)
	op, _, _ := ks.Operator()
	foreign := newPub(t)
	resolverToken(t, fk, ks, op, func(cl *jwt.AccountClaims) {
		sc := scopeWith("other-tool", "other.tool.>")
		sc.Key = foreign
		cl.SigningKeys.AddScopedSigner(sc)
	})
	fk.acks, fk.applyPush = []ServerAck{{Server: "s1", Code: 200}}, true
	u := userKey(t)
	if _, err := RevokeUsers(context.Background(), RevokeParams{Keys: ks, Resolver: fk}, []string{u}); err != nil {
		t.Fatal(err)
	}
	if fk.pushes == 0 || !revokedIn(t, fk.token, u) {
		t.Fatal("not revoked")
	}
	got, err := jwt.DecodeAccountClaims(fk.token)
	if err != nil {
		t.Fatal(err)
	}
	sc, ok := got.SigningKeys.GetScope(foreign)
	us, isUser := sc.(*jwt.UserScope)
	if !ok || !isUser || us.Role != "other-tool" || len(us.Template.Permissions.Sub.Allow) != 1 || us.Template.Permissions.Sub.Allow[0] != "other.tool.>" {
		t.Fatalf("the foreign scoped key was dropped or changed: %+v", sc)
	}
}

// The historical no-wildcard zone key (only tag lines) is a zone key to every reader, like the six-token fixture.
func TestHistoricalNoWildcardZoneKeyIsAZoneKey(t *testing.T) {
	for _, withDeny := range []bool{false, true} {
		ks, fk := setup(t)
		op, _, _ := ks.Operator()
		zone := newPub(t)
		resolverToken(t, fk, ks, op, func(cl *jwt.AccountClaims) {
			sc := historicalZoneScope(withDeny)
			sc.Key = zone
			cl.SigningKeys.AddScopedSigner(sc)
		})
		ctx := context.Background()
		fs, err := AccountFindings(ctx, fk, ks, 0)
		if err != nil || len(fs) != 1 || fs[0].Kind != KindZonePolicyApplied || fs[0].Subject != zone {
			t.Fatalf("deny=%v findings: %+v %v", withDeny, fs, err)
		}
		if applied, err := AppliedZonePolicy(ctx, fk, ks, 0); err != nil || !applied {
			t.Fatalf("deny=%v AppliedZonePolicy: %v %v", withDeny, applied, err)
		}
		if err := RefuseZonePolicy(ctx, fk, ks, 0, errZoneApplied); err != errZoneApplied {
			t.Fatalf("deny=%v RefuseZonePolicy: %v", withDeny, err)
		}
		_, err = RevokeUsers(ctx, RevokeParams{Keys: ks, Resolver: fk}, []string{userKey(t)})
		if err == nil || !strings.Contains(err.Error(), zone) || !strings.Contains(err.Error(), "zone keys of a zone policy from an older release") {
			t.Fatalf("deny=%v revoke: %v", withDeny, err)
		}
		if fk.pushes != 0 {
			t.Fatal("pushed")
		}
	}
}

// A configured signing_key that is scoped with a non-zone template is reported by drift, and revoke refuses.
func TestDriftReportsAScopedConfiguredSigningKey(t *testing.T) {
	ks, fk := setup(t)
	op, _, _ := ks.Operator()
	sk, _ := nkeys.CreateAccount()
	seed, _ := sk.Seed()
	src := filepath.Join(t.TempDir(), "sk")
	if err := os.WriteFile(src, append(seed, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ks.ImportSigning(src); err != nil {
		t.Fatal(err)
	}
	signer := pubOf(t, sk)
	resolverToken(t, fk, ks, op, func(cl *jwt.AccountClaims) {
		sc := scopeWith("other-tool", "other.tool.>")
		sc.Key = signer
		cl.SigningKeys.AddScopedSigner(sc)
	})
	ctx := context.Background()
	fs, err := AccountFindings(ctx, fk, ks, 0)
	if err != nil || len(fs) != 1 || fs[0].Kind != KindUnknownKey || fs[0].Subject != signer ||
		!strings.Contains(fs[0].Detail, "configured signing_key") || !strings.Contains(fs[0].Detail, "scoped signing key") {
		t.Fatalf("findings: %+v %v", fs, err)
	}
	_, err = RevokeUsers(ctx, RevokeParams{Keys: ks, Resolver: fk}, []string{userKey(t)})
	if err == nil || !strings.Contains(err.Error(), "is a scoped signing key") {
		t.Fatalf("revoke: %v", err)
	}
	if fk.pushes != 0 {
		t.Fatal("pushed")
	}
}
