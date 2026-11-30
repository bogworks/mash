package apply

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/nats-io/jwt/v2"
	"github.com/nats-io/nkeys"

	"github.com/bogworks/mash/internal/ctlkeys"
)

func pubOf(t *testing.T, kp nkeys.KeyPair) string {
	t.Helper()
	p, err := kp.PublicKey()
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// resolverToken sets the fake's JWT to claims after mutate, signed by signer.
func resolverToken(t *testing.T, fk *fake, ks *ctlkeys.Authority, signer nkeys.KeyPair, mutate func(*jwt.AccountClaims)) {
	t.Helper()
	cl, err := jwt.DecodeAccountClaims(fk.token)
	if err != nil {
		t.Fatal(err)
	}
	if mutate != nil {
		mutate(cl)
	}
	if fk.token, err = cl.Encode(signer); err != nil {
		t.Fatal(err)
	}
}

// refusedEverywhere runs every reader of the account JWT: AccountFindings, AppliedZonePolicy and RevokeUsers must each
// refuse (an error), push nothing and create nothing.
func refusedEverywhere(t *testing.T, ks *ctlkeys.Authority, fk *fake, want string) {
	t.Helper()
	ctx := context.Background()
	if _, err := AccountFindings(ctx, fk, ks, 0); err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("AccountFindings: %v, want an error containing %q", err, want)
	}
	if _, err := AppliedZonePolicy(ctx, fk, ks, 0); err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("AppliedZonePolicy: %v, want an error containing %q", err, want)
	}
	if _, err := RevokeUsers(ctx, RevokeParams{Keys: ks, Resolver: fk}, []string{userKey(t)}); err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("RevokeUsers: %v, want an error containing %q", err, want)
	}
	if fk.pushes != 0 {
		t.Fatal("something was pushed")
	}
}

func TestReadersRefuseForeignIssuer(t *testing.T) {
	ks, fk := setup(t)
	foreign, _ := nkeys.CreateOperator()
	resolverToken(t, fk, ks, foreign, nil)
	refusedEverywhere(t, ks, fk, "not an accepted issuer")
	_, err := AccountFindings(context.Background(), fk, ks, 0)
	if err == nil || !strings.Contains(err.Error(), pubOf(t, foreign)) {
		t.Fatalf("the refusal does not name the issuer: %v", err)
	}
}

func TestReadersRefuseForeignSubject(t *testing.T) {
	ks, fk := setup(t)
	op, _, _ := ks.Operator()
	other, _ := nkeys.CreateAccount()
	tok, err := jwt.NewAccountClaims(pubOf(t, other)).Encode(op)
	if err != nil {
		t.Fatal(err)
	}
	fk.token = tok
	refusedEverywhere(t, ks, fk, "is for account")
}

func TestReadersRefuseTamperedJWT(t *testing.T) {
	ks, fk := setup(t)
	parts := strings.Split(fk.token, ".")
	sig := []byte(parts[2])
	i := len(sig) / 2
	if sig[i] == 'A' {
		sig[i] = 'B'
	} else {
		sig[i] = 'A'
	}
	fk.token = strings.Join([]string{parts[0], parts[1], string(sig)}, ".")
	refusedEverywhere(t, ks, fk, "valid signature")
}

func operatorJWT(t *testing.T, ks *ctlkeys.Authority, signing ...string) string {
	t.Helper()
	op, opPub, _ := ks.Operator()
	oc := jwt.NewOperatorClaims(opPub)
	oc.SigningKeys.Add(signing...)
	tok, err := oc.Encode(op)
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

func TestIssuerMayBeAnOperatorSigningKey(t *testing.T) {
	ks, fk := setup(t)
	sk, _ := nkeys.CreateOperator()
	skPub := pubOf(t, sk)
	resolverToken(t, fk, ks, sk, nil)
	// without the operator JWT the signing key is not an accepted issuer
	if _, err := AccountFindings(context.Background(), fk, ks, 0); err == nil {
		t.Fatal("a signing key that the operator JWT does not list was accepted")
	}
	if _, err := ks.InstallOperatorJWT(operatorJWT(t, ks, skPub)); err != nil {
		t.Fatal(err)
	}
	if _, err := AccountFindings(context.Background(), fk, ks, 0); err != nil {
		t.Fatalf("a listed operator signing key was refused: %v", err)
	}
}

func TestOperatorJWTWithoutOurKeyIsRefused(t *testing.T) {
	ks, fk := setup(t)
	other, _ := nkeys.CreateOperator()
	oc := jwt.NewOperatorClaims(pubOf(t, other))
	tok, err := oc.Encode(other)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ks.InstallOperatorJWT(tok); err != nil {
		t.Fatal(err)
	}
	refusedEverywhere(t, ks, fk, "do not belong together")
}

func TestVerifyAccountJWT(t *testing.T) {
	op, _ := nkeys.CreateOperator()
	opPub := pubOf(t, op)
	acct, _ := nkeys.CreateAccount()
	acctPub := pubOf(t, acct)
	tok, err := jwt.NewAccountClaims(acctPub).Encode(op)
	if err != nil {
		t.Fatal(err)
	}
	trust, err := NewTrust(opPub, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := VerifyAccountJWT(tok, acctPub, trust); err != nil {
		t.Fatal(err)
	}
	if _, err := VerifyAccountJWT(tok, opPub, trust); err == nil {
		t.Fatal("a different subject was accepted")
	}
	if _, err := VerifyAccountJWT("not.a.jwt", acctPub, trust); err == nil {
		t.Fatal("garbage was accepted")
	}
	otherTrust, _ := NewTrust(pubOf(t, func() nkeys.KeyPair { k, _ := nkeys.CreateOperator(); return k }()), "")
	if _, err := VerifyAccountJWT(tok, acctPub, otherTrust); err == nil || !strings.Contains(err.Error(), opPub) {
		t.Fatalf("a foreign issuer was accepted or not named: %v", err)
	}
}

// TestRevokeRefusesUnknownSigningKeys: RevokeUsers does not carry a scoped signing key mashctl did not create (a zone
// policy of an older release) and names it; a plain one beside it is not the reason for the refusal.
func TestRevokeRefusesUnknownSigningKeys(t *testing.T) {
	ks, fk := setup(t)
	op, _, _ := ks.Operator()
	sk, _ := nkeys.CreateAccount()
	pk, _ := nkeys.CreateAccount()
	scoped, plain := pubOf(t, sk), pubOf(t, pk)
	resolverToken(t, fk, ks, op, func(cl *jwt.AccountClaims) {
		sc := jwt.NewUserScope()
		sc.Key, sc.Role = scoped, "legacy"
		sc.Template.Permissions.Sub.Allow.Add(zoneLine)
		cl.SigningKeys.AddScopedSigner(sc)
		cl.SigningKeys.Add(plain)
	})
	fk.acks, fk.applyPush = []ServerAck{{Server: "s1", Code: 200}}, true
	_, err := RevokeUsers(context.Background(), RevokeParams{Keys: ks, Resolver: fk}, []string{userKey(t)})
	if err == nil {
		t.Fatal("revoked over unknown signing keys")
	}
	for _, w := range []string{scoped, "role legacy", "is a zone key of a zone policy from an older release", "ADR 0091"} {
		if !strings.Contains(err.Error(), w) {
			t.Fatalf("missing %q: %v", w, err)
		}
	}
	if strings.Contains(err.Error(), plain) {
		t.Fatalf("a plain signing key is named in the refusal: %v", err)
	}
	if fk.pushes != 0 {
		t.Fatal("pushed")
	}
	fs, err := AccountFindings(context.Background(), fk, ks, 0)
	if err != nil {
		t.Fatal(err)
	}
	kinds := map[string]int{}
	for _, f := range fs {
		kinds[f.Kind]++
	}
	if kinds[KindZonePolicyApplied] != 1 || kinds[KindUnknownKey] != 1 {
		t.Fatalf("findings %+v", fs)
	}
}

// A scoped signing key with an empty role is scoped, not plain: drift and revoke agree (a zone finding, and a refusal).
func TestScopedKeyWithEmptyRoleIsNotPlain(t *testing.T) {
	ks, fk := setup(t)
	op, _, _ := ks.Operator()
	sk, _ := nkeys.CreateAccount()
	scoped := pubOf(t, sk)
	resolverToken(t, fk, ks, op, func(cl *jwt.AccountClaims) {
		sc := jwt.NewUserScope()
		sc.Key = scoped
		sc.Template.Permissions.Sub.Allow.Add(zoneLine)
		cl.SigningKeys.AddScopedSigner(sc)
	})
	fk.acks, fk.applyPush = []ServerAck{{Server: "s1", Code: 200}}, true
	if _, err := RevokeUsers(context.Background(), RevokeParams{Keys: ks, Resolver: fk}, []string{userKey(t)}); err == nil || !strings.Contains(err.Error(), "scoped signing key") {
		t.Fatalf("revoke: %v", err)
	}
	fs, err := AccountFindings(context.Background(), fk, ks, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(fs) != 1 || fs[0].Kind != KindZonePolicyApplied || !strings.Contains(fs[0].Detail, "scoped signing key") {
		t.Fatalf("findings %+v", fs)
	}
}

// A plain signing key mashctl did not create (another tool's, or the operator's own) is carried unchanged when
// the revocation rewrites the account JWT.
func TestRevokeCarriesForeignPlainSigningKeys(t *testing.T) {
	ks, fk := setup(t)
	op, _, _ := ks.Operator()
	pk, _ := nkeys.CreateAccount()
	plain := pubOf(t, pk)
	resolverToken(t, fk, ks, op, func(cl *jwt.AccountClaims) { cl.SigningKeys.Add(plain) })
	fk.acks, fk.applyPush = []ServerAck{{Server: "s1", Code: 200}}, true
	u := userKey(t)
	if _, err := RevokeUsers(context.Background(), RevokeParams{Keys: ks, Resolver: fk}, []string{u}); err != nil {
		t.Fatal(err)
	}
	if fk.pushes == 0 || !revokedIn(t, fk.token, u) {
		t.Fatal("not revoked")
	}
	_, acct, _ := ks.Account()
	got, err := jwt.DecodeAccountClaims(fk.token)
	if err != nil || got.Subject != acct {
		t.Fatalf("pushed token: %v", err)
	}
	if !got.SigningKeys.Contains(plain) {
		t.Fatal("the foreign plain signing key was dropped by the rewrite")
	}
	if sc, _ := got.SigningKeys.GetScope(plain); sc != nil {
		t.Fatal("the plain signing key became scoped")
	}
}

// The configured signing key (signing.nk) counts as known: no finding, and a revocation goes through with it listed.
func TestConfiguredSigningKeyIsKnown(t *testing.T) {
	ks, fk := setup(t)
	op, _, _ := ks.Operator()
	sk, _ := nkeys.CreateAccount()
	dir := t.TempDir()
	seed, _ := sk.Seed()
	path := dir + "/signing.seed"
	if err := os.WriteFile(path, append(seed, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	pub, _, err := ks.ImportSigning(path)
	if err != nil {
		t.Fatal(err)
	}
	resolverToken(t, fk, ks, op, func(cl *jwt.AccountClaims) { cl.SigningKeys.Add(pub) })
	fk.acks, fk.applyPush = []ServerAck{{Server: "s1", Code: 200}}, true
	fs, err := AccountFindings(context.Background(), fk, ks, 0)
	if err != nil || len(fs) != 0 {
		t.Fatalf("findings %+v %v", fs, err)
	}
	u := userKey(t)
	if _, err := RevokeUsers(context.Background(), RevokeParams{Keys: ks, Resolver: fk}, []string{u}); err != nil {
		t.Fatal(err)
	}
	got, _ := jwt.DecodeAccountClaims(fk.token)
	if !got.SigningKeys.Contains(pub) || !revokedIn(t, fk.token, u) {
		t.Fatal("signing key lost or user not revoked")
	}
}

// groupSignerSetup registers an owner group signer in the key store and publishes it in the resolver's JWT as a
// scoped signer, as an issuing signer is.
func groupSignerSetup(t *testing.T) (ks *ctlkeys.Authority, fk *fake, pub string) {
	t.Helper()
	ks, fk = setup(t)
	kp, err := ks.GroupKey("foo.c", true)
	if err != nil {
		t.Fatal(err)
	}
	pub = pubOf(t, kp)
	kp.Wipe()
	op, _, _ := ks.Operator()
	resolverToken(t, fk, ks, op, func(cl *jwt.AccountClaims) {
		sc := jwt.NewUserScope()
		sc.Key, sc.Role = pub, "foo.c"
		sc.Template.Permissions.Pub.Allow.Add("foo.c.>")
		cl.SigningKeys.AddScopedSigner(sc)
	})
	fk.acks, fk.applyPush = []ServerAck{{Server: "s1", Code: 200}}, true
	return ks, fk, pub
}

func TestGroupPublicsListsRegisteredGroupSigners(t *testing.T) {
	ks, _, pub := groupSignerSetup(t)
	got, err := ks.GroupPublics()
	if err != nil || len(got) != 1 || got["foo.c"] != pub {
		t.Fatalf("%v %v", got, err)
	}
}

// A scoped signer that matches no key-store file stays unknown even when a group signer is registered.
func TestGroupSignerRegistrationDoesNotExcuseOtherKeys(t *testing.T) {
	ks, fk, _ := groupSignerSetup(t)
	other, _ := nkeys.CreateAccount()
	op, _, _ := ks.Operator()
	resolverToken(t, fk, ks, op, func(cl *jwt.AccountClaims) {
		sc := jwt.NewUserScope()
		sc.Key, sc.Role = pubOf(t, other), "foo.c"
		sc.Template.Permissions.Sub.Allow.Add(zoneLine)
		cl.SigningKeys.AddScopedSigner(sc)
	})
	_, err := RevokeUsers(context.Background(), RevokeParams{Keys: ks, Resolver: fk}, []string{userKey(t)})
	if err == nil || !strings.Contains(err.Error(), pubOf(t, other)) {
		t.Fatalf("revoke: %v", err)
	}
}

// Revocation works with a registered group signer in the account JWT.
func TestRevokeUsersAcceptsARegisteredGroupSigner(t *testing.T) {
	ks, fk, pub := groupSignerSetup(t)
	u := userKey(t)
	if _, err := RevokeUsers(context.Background(), RevokeParams{Keys: ks, Resolver: fk}, []string{u}); err != nil {
		t.Fatal(err)
	}
	if !revokedIn(t, fk.token, u) {
		t.Fatal("not revoked")
	}
	cl, _ := jwt.DecodeAccountClaims(fk.token)
	if _, ok := cl.SigningKeys.GetScope(pub); !ok {
		t.Fatal("the group signer was dropped")
	}
}
