package policyapply

import (
	"strings"
	"testing"

	"github.com/nats-io/jwt/v2"
	"github.com/nats-io/nkeys"
)

// resign decodes tok, applies edit and signs it again with the account key.
func (k keys) resign(t *testing.T, tok string, edit func(*jwt.AccountClaims)) string {
	t.Helper()
	claims, err := jwt.DecodeAccountClaims(tok)
	if err != nil {
		t.Fatal(err)
	}
	edit(claims)
	out, err := claims.Encode(k.acct)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func revokeAt(key string, at int64) func(*jwt.AccountClaims) {
	return func(c *jwt.AccountClaims) {
		if c.Revocations == nil {
			c.Revocations = jwt.RevocationList{}
		}
		c.Revocations[key] = at
	}
}

func userKey(t *testing.T) string {
	t.Helper()
	kp, _ := nkeys.CreateUser()
	pub, _ := kp.PublicKey()
	return pub
}

func TestHoldsCommitted(t *testing.T) {
	k := newKeys(t)
	c := compile(t, set1())
	r1 := userKey(t)
	committed := k.resign(t, k.build(t, c), revokeAt(r1, 2000))
	var scoped string // the role of an endpoint's scoped key
	for r := range k.signers {
		scoped = r
	}
	other := newKeys(t)
	extraKP, _ := nkeys.CreateAccount()
	extraPub, _ := extraKP.PublicKey()

	for name, tc := range map[string]struct {
		held, committed string
		want            bool
		reason          string
	}{
		"exact JWT":                    {committed, committed, true, ""},
		"a later revocation":           {k.resign(t, committed, revokeAt(userKey(t), 3000)), committed, true, ""},
		"re-signed, same claims":       {k.resign(t, committed, func(*jwt.AccountClaims) {}), committed, true, ""},
		"a committed revocation later": {k.resign(t, committed, revokeAt(r1, 2500)), committed, true, ""},
		"missing committed revocation": {k.build(t, c), committed, false, "keep the revocations"},
		"earlier committed revocation": {k.resign(t, committed, revokeAt(r1, 1000)), committed, false, "keep the revocations"},
		"changed account limit":        {k.resign(t, committed, func(a *jwt.AccountClaims) { a.Limits.Conn = 7 }), committed, false, "claims other than revocations differ"},
		"extra plain signing key":      {k.resign(t, committed, func(a *jwt.AccountClaims) { a.SigningKeys.Add(extraPub) }), committed, false, "claims other than revocations differ"},
		"other scoped signing key": {k.resign(t, committed, func(a *jwt.AccountClaims) {
			sc := jwt.NewUserScope()
			sc.Key, sc.Role = extraPub, scoped
			a.SigningKeys.AddScopedSigner(sc)
		}), committed, false, "claims other than revocations differ"},
		"other permissions on scoped key": {k.resign(t, committed, func(a *jwt.AccountClaims) { setScopePub(a, scoped, "other.>") }), committed, false, "claims other than revocations differ"},
		"a different issuer":              {other.build(t, c), committed, false, "claims other than revocations differ"},
		"empty committed":                 {committed, "", false, "no committed JWT"},
		"a garbage held token":            {"not-a-jwt", committed, false, "does not decode"},
	} {
		got, reason := HoldsCommitted(tc.held, tc.committed, nil)
		if got != tc.want || (tc.want && reason != "") || (!tc.want && !strings.Contains(reason, tc.reason)) {
			t.Errorf("%s: HoldsCommitted = %v, %q; want %v, %q", name, got, reason, tc.want, tc.reason)
		}
	}
}

// setScopePub sets the publish allow list of the scoped key with role to one subject.
func setScopePub(a *jwt.AccountClaims, role, subject string) {
	for _, key := range a.SigningKeys.Keys() {
		sc, _ := a.SigningKeys.GetScope(key)
		if us, ok := sc.(*jwt.UserScope); ok && us.Role == role {
			us.Template.Permissions.Pub.Allow = jwt.StringList{subject}
			a.SigningKeys.AddScopedSigner(us)
		}
	}
}
