package credswap

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/jwt/v2"
	"github.com/nats-io/nkeys"

	"github.com/bogworks/mash/internal/natsauth"
)

const addr = "alice.dev.laptop"

type world struct {
	acct, signer nkeys.KeyPair
	userPub      string
	seed         []byte
	oldJWT       string
	creds        []byte
}

func fatal(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func str(t *testing.T) func(string, error) string {
	return func(v string, err error) string { t.Helper(); fatal(t, err); return v }
}

func raw(t *testing.T) func([]byte, error) []byte {
	return func(v []byte, err error) []byte { t.Helper(); fatal(t, err); return v }
}

func key(t *testing.T) func(nkeys.KeyPair, error) nkeys.KeyPair {
	return func(v nkeys.KeyPair, err error) nkeys.KeyPair { t.Helper(); fatal(t, err); return v }
}

func ents(t *testing.T) func([]os.DirEntry, error) []os.DirEntry {
	return func(v []os.DirEntry, err error) []os.DirEntry { t.Helper(); fatal(t, err); return v }
}

func stat(t *testing.T) func(os.FileInfo, error) os.FileInfo {
	return func(v os.FileInfo, err error) os.FileInfo { t.Helper(); fatal(t, err); return v }
}

func issue(t *testing.T, signer nkeys.KeyPair, acctPub, userPub, name string, iat int64) string {
	t.Helper()
	uc := jwt.NewUserClaims(userPub)
	uc.Name = name
	if acctPub != "" {
		uc.IssuerAccount = acctPub
	}
	return atTime(t, str(t)(uc.Encode(signer)), signer, iat)
}

// atTime re-signs tok with its issued-at set to iat: Encode stamps the current time and gives a test no way to choose it.
func atTime(t *testing.T, tok string, signer nkeys.KeyPair, iat int64) string {
	t.Helper()
	parts := strings.Split(tok, ".")
	var claims map[string]any
	fatal(t, json.Unmarshal(raw(t)(base64.RawURLEncoding.DecodeString(parts[1])), &claims))
	claims["iat"] = iat
	payload := raw(t)(json.Marshal(claims))
	input := parts[0] + "." + base64.RawURLEncoding.EncodeToString(payload)
	sig := raw(t)(signer.Sign([]byte(input)))
	return input + "." + base64.RawURLEncoding.EncodeToString(sig)
}

func newWorld(t *testing.T) *world {
	t.Helper()
	w := &world{}
	w.acct = key(t)(nkeys.CreateAccount())
	w.signer = key(t)(nkeys.CreateAccount()) // the account's signing key
	user := key(t)(nkeys.CreateUser())
	w.userPub = str(t)(user.PublicKey())
	w.seed = raw(t)(user.Seed())
	acctPub := str(t)(w.acct.PublicKey())
	w.oldJWT = issue(t, w.signer, acctPub, w.userPub, addr, 1000)
	w.creds = raw(t)(jwt.FormatUserConfig(w.oldJWT, w.seed))
	return w
}

func (w *world) file(t *testing.T) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "mash.creds")
	if err := os.WriteFile(p, w.creds, 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func (w *world) newJWT(t *testing.T, name string, iat int64) string {
	return issue(t, w.signer, str(t)(w.acct.PublicKey()), w.userPub, name, iat)
}

func TestGoodResignPassesAndSwapsTheFile(t *testing.T) {
	w := newWorld(t)
	p := w.file(t)
	nj := w.newJWT(t, addr, 2000)
	uc, err := Check(w.creds, nj, Want{Address: addr})
	if err != nil || uc.Subject != w.userPub {
		t.Fatalf("Check = %v, %v", uc, err)
	}
	if err := Swap(p, nj, Want{Address: addr}); err != nil {
		t.Fatal(err)
	}
	got := raw(t)(os.ReadFile(p))
	if err := natsauth.CheckCreds(p, got); err != nil {
		t.Fatal(err)
	}
	if tok := str(t)(nkeys.ParseDecoratedJWT(got)); tok != nj {
		t.Fatal("the file does not hold the delivered JWT")
	}
	kp := key(t)(nkeys.ParseDecoratedNKey(got))
	if s := raw(t)(kp.Seed()); string(s) != string(w.seed) {
		t.Fatal("the seed changed")
	}
	if fi := stat(t)(os.Stat(p)); fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", fi.Mode().Perm())
	}
	if ents := ents(t)(os.ReadDir(filepath.Dir(p))); len(ents) != 1 {
		t.Fatalf("%d files left in the directory", len(ents))
	}
}

func TestChecksRefuseAndReplaceNothing(t *testing.T) {
	other := key(t)(nkeys.CreateUser())
	otherPub := str(t)(other.PublicKey())
	otherAcct := key(t)(nkeys.CreateAccount())
	w := newWorld(t)
	acctPub := str(t)(w.acct.PublicKey())
	tamper := func(tok string) string { // flip a character inside the signature
		i := strings.LastIndex(tok, ".") + 5
		c := byte('A')
		if tok[i] == 'A' {
			c = 'B'
		}
		return tok[:i] + string(c) + tok[i+1:]
	}
	// A JWT whose claims were edited after signing: the payload names another key.
	forged := issue(t, w.signer, acctPub, otherPub, addr, 2000)
	parts := strings.Split(w.newJWT(t, addr, 2000), ".")
	edited := parts[0] + "." + strings.Split(forged, ".")[1] + "." + parts[2]

	cases := []struct {
		name string
		jwt  string
		want error
	}{
		{"tampered signature", tamper(w.newJWT(t, addr, 2000)), ErrBadSignature},
		{"payload swapped under a signature", edited, ErrBadSignature},
		{"wrong account", issue(t, otherAcct, "", w.userPub, addr, 2000), ErrWrongAccount},
		{"wrong account by signing key", issue(t, w.signer, str(t)(otherAcct.PublicKey()), w.userPub, addr, 2000), ErrWrongAccount},
		{"wrong name", w.newJWT(t, "alice.dev.other", 2000), ErrWrongName},
		{"empty name", w.newJWT(t, "", 2000), ErrWrongName},
		{"other public key", issue(t, w.signer, acctPub, otherPub, addr, 2000), ErrWrongKey},
		{"iat equal", w.newJWT(t, addr, 1000), ErrNotNewer},
		{"iat earlier", w.newJWT(t, addr, 999), ErrNotNewer},
		{"not a JWT", "hello", ErrNotJWT},
		{"empty", "", ErrNotJWT},
		{"creds blob with a seed", string(w.creds), ErrSeedDelivered},
		{"bare seed", string(w.seed), ErrSeedDelivered},
		{"JWT then seed", w.newJWT(t, addr, 2000) + "\n" + string(w.seed), ErrSeedDelivered},
	}
	for i := 0; i < len(cases); i++ {
		c := cases[i]
		t.Run(c.name, func(t *testing.T) {
			if _, err := Check(w.creds, c.jwt, Want{Address: addr}); !errors.Is(err, c.want) {
				t.Fatalf("Check = %v, want %v", err, c.want)
			}
			p := w.file(t)
			if err := Swap(p, c.jwt, Want{Address: addr}); !errors.Is(err, c.want) {
				t.Fatalf("Swap = %v, want %v", err, c.want)
			}
			if got := raw(t)(os.ReadFile(p)); string(got) != string(w.creds) {
				t.Fatal("a failed check changed the file")
			}
			if ents := ents(t)(os.ReadDir(filepath.Dir(p))); len(ents) != 1 {
				t.Fatalf("%d files in the directory", len(ents))
			}
		})
	}
}

func TestSubjectIsJudgedAgainstTheSeedNotTheCurrentJWT(t *testing.T) {
	// A creds file whose JWT names another key than its seed: a delivery for the JWT's key must not pass.
	w := newWorld(t)
	other := key(t)(nkeys.CreateUser())
	otherPub := str(t)(other.PublicKey())
	acctPub := str(t)(w.acct.PublicKey())
	otherSeed := raw(t)(other.Seed())
	mismatched := bytes.Replace(raw(t)(jwt.FormatUserConfig(issue(t, w.signer, acctPub, otherPub, addr, 1000), otherSeed)), otherSeed, w.seed, 1)
	nj := issue(t, w.signer, acctPub, otherPub, addr, 2000)
	if _, err := Check(mismatched, nj, Want{Address: addr}); !errors.Is(err, ErrWrongKey) {
		t.Fatalf("Check = %v", err)
	}
}

func TestAccountKeyIssuerPasses(t *testing.T) {
	// The account's identity key signs and names no issuer_account.
	w := newWorld(t)
	creds := raw(t)(jwt.FormatUserConfig(issue(t, w.acct, "", w.userPub, addr, 1000), w.seed))
	if _, err := Check(creds, issue(t, w.acct, "", w.userPub, addr, 1001), Want{Address: addr}); err != nil {
		t.Fatal(err)
	}
}

func TestCurrentCredsMustBeCreds(t *testing.T) {
	w := newWorld(t)
	if _, err := Check([]byte("nope"), w.newJWT(t, addr, 2000), Want{Address: addr}); !errors.Is(err, ErrCurrentCreds) {
		t.Fatal(err)
	}
}

func TestSwapRefusesAFileChangedBetweenReadAndRename(t *testing.T) {
	w := newWorld(t)
	p := w.file(t)
	nj := w.newJWT(t, addr, 2000)
	// Change the file after Check has judged it, through the hook the swap runs before its rename.
	changed := raw(t)(jwt.FormatUserConfig(w.newJWT(t, addr, 3000), w.seed))
	afterCheck = func() {
		if err := os.WriteFile(p, changed, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	defer func() { afterCheck = func() {} }()
	if err := Swap(p, nj, Want{Address: addr}); !errors.Is(err, ErrChanged) {
		t.Fatalf("Swap = %v", err)
	}
	if got := raw(t)(os.ReadFile(p)); string(got) != string(changed) {
		t.Fatal("the swap overwrote a changed file")
	}
}

func TestSwapKeepsAStricterMode(t *testing.T) {
	w := newWorld(t)
	p := w.file(t)
	if err := os.Chmod(p, 0o400); err != nil {
		t.Fatal(err)
	}
	if err := Swap(p, w.newJWT(t, addr, int64(time.Now().Unix())+10), Want{Address: addr}); err != nil {
		t.Fatal(err)
	}
	if fi := stat(t)(os.Stat(p)); fi.Mode().Perm() != 0o400 {
		t.Fatalf("mode %v", fi.Mode().Perm())
	}
}
