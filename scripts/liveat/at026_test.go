package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/jwt/v2"
	"github.com/nats-io/nkeys"

	"github.com/bogworks/mash/internal/credswap"
)

// at26Fixture is an endpoint's creds file signed by an account key, and the account key.
type at26Fixture struct {
	acct nkeys.KeyPair
	user nkeys.KeyPair
	pub  string
	path string
	self credTarget
}

func newAT26Fixture(t *testing.T) at26Fixture {
	t.Helper()
	acct, _ := nkeys.CreateAccount()
	user, _ := nkeys.CreateUser()
	pub, _ := user.PublicKey()
	seed, _ := user.Seed()
	uc := jwt.NewUserClaims(pub)
	uc.Name = "alice.dev.bob"
	tok, err := uc.Encode(acct)
	if err != nil {
		t.Fatal(err)
	}
	b, err := jwt.FormatUserConfig(tok, seed)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "bob.creds")
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
	return at26Fixture{acct: acct, user: user, pub: pub, path: path, self: credTarget{Address: "alice.dev.bob", Pub: pub}}
}

func other26(t *testing.T) credTarget {
	t.Helper()
	k, _ := nkeys.CreateUser()
	pub, _ := k.PublicKey()
	return credTarget{Address: "alice.dev.carol", Pub: pub}
}

// Each forged delivery is refused by the receiver's own checks, for the reason the harness expects, and a real renewal
// made the same way is not: the forged ones fail for the one protection they break and no other.
func TestForgedCredentialsAreRefusedForTheirOwnReason(t *testing.T) {
	f := newAT26Fixture(t)
	time.Sleep(1100 * time.Millisecond) // the forged iat is later than the creds file's
	cur, _ := os.ReadFile(f.path)
	other := other26(t)
	fc, err := forgedCredentials(f.acct, f.self, other)
	if err != nil || len(fc) != 4 {
		t.Fatalf("%d credentials, %v", len(fc), err)
	}
	want := map[string]error{
		"another endpoint":         credswap.ErrWrongName,
		"another account":          credswap.ErrWrongAccount,
		"bad signature":            credswap.ErrBadSignature,
		"key not the local seed's": credswap.ErrWrongKey,
	}
	for _, c := range fc {
		_, err := credswap.Check(cur, c.JWT, credswap.Want{Address: "alice.dev.bob"})
		if !errors.Is(err, want[c.Case]) {
			t.Errorf("%s: %v, want %v", c.Case, err, want[c.Case])
		}
		if err != nil && !strings.Contains(err.Error(), c.Want) {
			t.Errorf("%s: the refusal %q lacks the harness's expected text %q", c.Case, err, c.Want)
		}
	}
	// the control: the same builder without a flaw passes the check
	uc := jwt.NewUserClaims(f.pub)
	uc.Name = "alice.dev.bob"
	good, _ := uc.Encode(f.acct)
	if _, err := credswap.Check(cur, good, credswap.Want{Address: "alice.dev.bob"}); err != nil {
		t.Errorf("an unflawed renewal is refused: %v", err)
	}
}

func TestCorruptSignatureKeepsTheShapeAndBreaksTheSignature(t *testing.T) {
	f := newAT26Fixture(t)
	uc := jwt.NewUserClaims(f.pub)
	tok, _ := uc.Encode(f.acct)
	bad := corruptSignature(tok)
	if bad == tok || len(bad) != len(tok) || strings.Count(bad, ".") != 2 {
		t.Fatal("the token changed shape or did not change")
	}
	if _, err := jwt.DecodeUserClaims(tok); err != nil {
		t.Fatal(err)
	}
	if _, err := jwt.DecodeUserClaims(bad); err == nil {
		t.Error("the corrupted token still verifies")
	}
	if got := corruptSignature("short"); got != "short" {
		t.Errorf("a string with no signature changed: %q", got)
	}
}

func TestReadCredsStateAndSameKeyNewer(t *testing.T) {
	f := newAT26Fixture(t)
	before, err := readCredsState(f.path)
	if err != nil || before.Key != f.pub || before.Seed != f.pub || before.Name != "alice.dev.bob" || before.Sum == "" {
		t.Fatalf("%+v %v", before, err)
	}
	time.Sleep(1100 * time.Millisecond)
	// the same key renewed
	uc := jwt.NewUserClaims(f.pub)
	uc.Name = "alice.dev.bob"
	tok, _ := uc.Encode(f.acct)
	seed, _ := f.user.Seed()
	b, _ := jwt.FormatUserConfig(tok, seed)
	re := filepath.Join(t.TempDir(), "renewed.creds")
	os.WriteFile(re, b, 0o600)
	after, err := readCredsState(re)
	if err != nil || !sameKeyNewer(before, after) || after.Sum == before.Sum {
		t.Fatalf("%+v %v", after, err)
	}
	// not the same: older, another key, another seed, another name
	if sameKeyNewer(after, before) {
		t.Error("an older credential counts as newer")
	}
	for name, mod := range map[string]func(*credsState){
		"key":  func(c *credsState) { c.Key = "UOTHER" },
		"seed": func(c *credsState) { c.Seed = "UOTHER" },
		"name": func(c *credsState) { c.Name = "alice.dev.carol" },
	} {
		c := after
		mod(&c)
		if sameKeyNewer(before, c) {
			t.Errorf("a changed %s counts as the same credential", name)
		}
	}
	if _, err := readCredsState(filepath.Join(t.TempDir(), "none")); err == nil {
		t.Error("a missing file reads")
	}
	bad := filepath.Join(t.TempDir(), "bad.creds")
	os.WriteFile(bad, []byte("not creds"), 0o600)
	if _, err := readCredsState(bad); err == nil {
		t.Error("a file that is no creds file reads")
	}
}

func TestPolicyFiles(t *testing.T) {
	dir := t.TempDir()
	if got := policyFiles(dir); len(got) != 0 {
		t.Fatalf("an empty directory has %v", got)
	}
	os.MkdirAll(filepath.Join(dir, "config"), 0o700)
	os.WriteFile(filepath.Join(dir, "config", "alice.dev.bob.creds"), []byte("x"), 0o600)
	if got := policyFiles(dir); len(got) != 0 {
		t.Fatalf("no policy file, found %v", got)
	}
	os.WriteFile(filepath.Join(dir, "config", "Policy.yaml"), []byte("x"), 0o600)
	os.WriteFile(filepath.Join(dir, "mash-policy.json"), []byte("x"), 0o600)
	if got := policyFiles(dir); len(got) != 2 {
		t.Fatalf("found %v", got)
	}
}

func TestIsAuthViolationAndRefusalReports(t *testing.T) {
	if !isAuthViolation(errors.New("nats: Authorization Violation")) {
		t.Error("an authorization violation is not recognized")
	}
	for _, err := range []error{nil, errors.New("nats: no servers available for connection"), errors.New("x509: certificate signed by unknown authority"), errors.New("i/o timeout")} {
		if isAuthViolation(err) {
			t.Errorf("%v is not a refusal of the credentials", err)
		}
	}
	two := "mash refused a credential delivery: a; nothing was replaced\nmash refused a credential delivery: b; nothing was replaced\n"
	if refusalReports(two) != 2 || refusalReports(tookText) != 0 {
		t.Error("the refusal reports are miscounted")
	}
}

func TestInboxNumberOf(t *testing.T) {
	list := "#\tfrom\tage\n3       alice.dev.bob  2s ago  new  no  fyi  hello at026-x\n4  mash  1s ago  new  no  fyi  credential taken\n"
	if n, ok := inboxNumberOf(list, "at026-x"); !ok || n != 3 {
		t.Errorf("%d %v", n, ok)
	}
	if _, ok := inboxNumberOf(list, "absent"); ok {
		t.Error("found a marker that is not there")
	}
	if n, ok := inboxNumberOf("#7 x marker\n", "marker"); !ok || n != 7 {
		t.Errorf("%d %v", n, ok)
	}
}

func TestReadTrust(t *testing.T) {
	out := "from:     alice.dev.bob\ntrust:    verified\nkind:     task\n"
	if got := readTrust(out); got != "verified" {
		t.Errorf("%q", got)
	}
	if readTrust("trust is verified\n") != "" || readTrust("") != "" {
		t.Error("a line that is not the trust line was read")
	}
}
