package main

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
)

type recvEnv struct {
	dir      string
	creds    string
	jwtFile  string
	account  string
	address  string
	user     nkeys.KeyPair
	userPub  string
	scoped   nkeys.KeyPair
	acctPub  string
	oldIat   int64
	oldBytes []byte
}

// newRecv makes a creds file for alice.home.laptop with an old credential (iat in the past) and the pieces to make a
// delivery.
func newRecv(t *testing.T) *recvEnv {
	t.Helper()
	e := &recvEnv{dir: t.TempDir(), address: "alice.home.laptop"}
	acct, _ := nkeys.CreateAccount()
	e.acctPub, _ = acct.PublicKey()
	e.account = e.acctPub
	e.user, _ = nkeys.CreateUser()
	e.userPub, _ = e.user.PublicKey()
	e.scoped, _ = nkeys.CreateAccount()

	old := jwt.NewUserClaims(e.userPub)
	old.Name = e.address
	old.IssuerAccount = e.acctPub
	e.oldIat = time.Now().Unix() - 100
	tok := patchIAT(t, old, e.scoped, e.oldIat)
	seed, _ := e.user.Seed()
	raw, err := jwt.FormatUserConfig(tok, seed)
	if err != nil {
		t.Fatal(err)
	}
	e.creds = filepath.Join(e.dir, "mash.creds")
	if err := os.WriteFile(e.creds, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	e.oldBytes = raw
	e.jwtFile = filepath.Join(e.dir, "new.jwt")
	return e
}

func decode(t *testing.T, tok string) *jwt.UserClaims {
	t.Helper()
	uc, err := jwt.DecodeUserClaims(tok)
	if err != nil {
		t.Fatal(err)
	}
	return uc
}

// patchIAT signs uc with kp and gives the token the issue time at: the library stamps the time of the call, so the
// payload is changed and signed again.
func patchIAT(t *testing.T, uc *jwt.UserClaims, kp nkeys.KeyPair, at int64) string {
	t.Helper()
	tok, err := uc.Encode(kp)
	if err != nil {
		t.Fatal(err)
	}
	ch := strings.Split(tok, ".")
	raw, err := base64.RawURLEncoding.DecodeString(ch[1])
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	m["iat"] = at
	raw, _ = json.Marshal(m)
	signed := ch[0] + "." + base64.RawURLEncoding.EncodeToString(raw)
	sig, err := kp.Sign([]byte(signed))
	if err != nil {
		t.Fatal(err)
	}
	return signed + "." + base64.RawURLEncoding.EncodeToString(sig)
}

// delivery makes a delivered credential for the env's key and writes it to the delivered file.
func (e *recvEnv) deliver(t *testing.T, mod func(uc *jwt.UserClaims), signer nkeys.KeyPair) {
	t.Helper()
	uc := jwt.NewUserClaims(e.userPub)
	uc.SetScoped(true)
	uc.Name = e.address
	uc.IssuerAccount = e.acctPub
	if mod != nil {
		mod(uc)
	}
	if signer == nil {
		signer = e.scoped
	}
	tok, err := uc.Encode(signer)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(e.jwtFile, []byte(tok+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func (e *recvEnv) run() (string, error) {
	var out bytes.Buffer
	err := Receive{JWTFile: e.jwtFile, CredsFile: e.creds, Account: e.account, Address: e.address, Out: &out}.Run()
	return out.String(), err
}

func (e *recvEnv) unchanged(t *testing.T) {
	t.Helper()
	got, _ := os.ReadFile(e.creds)
	if !bytes.Equal(got, e.oldBytes) {
		t.Error("the creds file was changed by a refused delivery")
	}
}

func TestReceiveReplacesAndKeepsTheSeed(t *testing.T) {
	e := newRecv(t)
	e.deliver(t, nil, nil)
	out, err := e.run()
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(e.creds)
	kp, err := nkeys.ParseDecoratedNKey(raw)
	if err != nil {
		t.Fatal(err)
	}
	if p, _ := kp.PublicKey(); p != e.userPub {
		t.Error("the seed was not kept")
	}
	tok, _ := jwt.ParseDecoratedJWT(raw)
	uc := decode(t, tok)
	if uc.IssuedAt <= e.oldIat || uc.Issuer == "" || !uc.HasEmptyPermissions() {
		t.Errorf("not the delivered credential: %+v", uc.ClaimsData)
	}
	fi, _ := os.Stat(e.creds)
	if fi.Mode().Perm() != 0o600 {
		t.Errorf("mode %o", fi.Mode().Perm())
	}
	if strings.Contains(out, tok) || strings.Contains(out, "SU") {
		t.Error("a credential or seed was printed")
	}
	if _, err := e.run(); err == nil {
		t.Error("the same delivery twice was accepted (iat not later than the current)")
	}
}

func TestReceiveEveryCheckRefusesAndReplacesNothing(t *testing.T) {
	otherAcct, _ := nkeys.CreateAccount()
	otherAcctPub, _ := otherAcct.PublicKey()
	otherUser, _ := nkeys.CreateUser()
	otherUserPub, _ := otherUser.PublicKey()
	cases := []struct {
		name  string
		check int
		prep  func(t *testing.T, e *recvEnv)
	}{
		{"bad signature", 1, func(t *testing.T, e *recvEnv) {
			e.deliver(t, nil, nil)
			b, _ := os.ReadFile(e.jwtFile)
			tok := strings.TrimSpace(string(b))
			i := strings.LastIndex(tok, ".") + 5
			c := byte('A')
			if tok[i] == 'A' {
				c = 'B'
			}
			tok = tok[:i] + string(c) + tok[i+1:]
			os.WriteFile(e.jwtFile, []byte(tok), 0o600)
		}},
		{"not a JWT", 1, func(t *testing.T, e *recvEnv) { os.WriteFile(e.jwtFile, []byte("hello"), 0o600) }},
		{"wrong account", 2, func(t *testing.T, e *recvEnv) {
			e.deliver(t, func(uc *jwt.UserClaims) { uc.IssuerAccount = otherAcctPub }, nil)
		}},
		{"wrong name", 3, func(t *testing.T, e *recvEnv) {
			e.deliver(t, func(uc *jwt.UserClaims) { uc.Name = "alice.home.phone" }, nil)
		}},
		{"key differs from the local seed", 4, func(t *testing.T, e *recvEnv) {
			e.deliver(t, func(uc *jwt.UserClaims) { uc.Subject = otherUserPub }, nil)
		}},
		{"older iat", 5, func(t *testing.T, e *recvEnv) {
			e.deliver(t, nil, nil)
			b, _ := os.ReadFile(e.jwtFile)
			uc := decode(t, strings.TrimSpace(string(b)))
			os.WriteFile(e.jwtFile, []byte(patchIAT(t, uc, e.scoped, e.oldIat-10)), 0o600)
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := newRecv(t)
			c.prep(t, e)
			_, err := e.run()
			var ce *checkError
			if !errors.As(err, &ce) {
				t.Fatalf("want a failed check, got %v", err)
			}
			if ce.n != c.check || !strings.Contains(ce.Error(), "nothing was changed") {
				t.Errorf("check %d (%v), want %d", ce.n, err, c.check)
			}
			e.unchanged(t)
		})
	}
}
