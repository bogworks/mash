package credswap

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/nats-io/jwt/v2"
	"github.com/nats-io/nkeys"

	"github.com/bogworks/mash/internal/natsauth"
	"github.com/bogworks/mash/internal/policy"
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

// issueWindow is issue with an exp and nbf set (0 leaves one out).
func issueWindow(t *testing.T, signer nkeys.KeyPair, acctPub, userPub, name string, iat, exp, nbf int64) string {
	t.Helper()
	uc := jwt.NewUserClaims(userPub)
	uc.Name = name
	uc.IssuerAccount = acctPub
	uc.Expires = exp
	uc.NotBefore = nbf
	return atTime(t, str(t)(uc.Encode(signer)), signer, iat)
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

func TestGoodRenewalPassesAndSwapsTheFile(t *testing.T) {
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
	if ents := ents(t)(os.ReadDir(filepath.Dir(p))); len(ents) != 2 { // the creds file and its lock
		t.Fatalf("%d files left in the directory", len(ents))
	}
}

func TestChecksRefuseAndReplaceNothing(t *testing.T) {
	other := key(t)(nkeys.CreateUser())
	otherPub := str(t)(other.PublicKey())
	otherAcct := key(t)(nkeys.CreateAccount())
	otherSigner := key(t)(nkeys.CreateAccount())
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

	bearerClaims := jwt.NewUserClaims(w.userPub)
	bearerClaims.Name = addr
	bearerClaims.IssuerAccount = acctPub
	bearerClaims.BearerToken = true
	bearer := atTime(t, str(t)(bearerClaims.Encode(w.signer)), w.signer, 2000)
	bigClaims := jwt.NewUserClaims(w.userPub)
	bigClaims.Name = addr
	bigClaims.IssuerAccount = acctPub
	for i := 0; i < 200; i++ {
		bigClaims.Tags.Add(strings.Repeat("t", 30) + fmt.Sprint(i))
	}
	oversize := atTime(t, str(t)(bigClaims.Encode(w.signer)), w.signer, 2000)
	if len(oversize) <= policy.UserJWTLimit {
		t.Fatalf("the padded JWT is %d bytes, not over %d", len(oversize), policy.UserJWTLimit)
	}

	cases := []struct {
		name string
		jwt  string
		want error
	}{
		{"tampered signature", tamper(w.newJWT(t, addr, 2000)), ErrBadSignature},
		{"payload swapped under a signature", edited, ErrBadSignature},
		{"wrong account", issue(t, otherAcct, "", w.userPub, addr, 2000), ErrWrongAccount},
		{"wrong account by signing key", issue(t, w.signer, str(t)(otherAcct.PublicKey()), w.userPub, addr, 2000), ErrWrongAccount},
		{"unrelated key claiming the account", issue(t, otherAcct, acctPub, w.userPub, addr, 2000), ErrWrongSigner},
		{"other signing key of the account", issue(t, otherSigner, acctPub, w.userPub, addr, 2000), ErrWrongSigner},
		{"expired", issueWindow(t, w.signer, acctPub, w.userPub, addr, 2000, 3000, 0), ErrNotValidNow},
		{"not yet valid", issueWindow(t, w.signer, acctPub, w.userPub, addr, 2000, 0, time.Now().Unix()+3600), ErrNotValidNow},
		{"issued an hour ahead", w.newJWT(t, addr, time.Now().Unix()+3600), ErrIssuedInFuture},
		{"wrong name", w.newJWT(t, "alice.dev.other", 2000), ErrWrongName},
		{"empty name", w.newJWT(t, "", 2000), ErrWrongName},
		{"other public key", issue(t, w.signer, acctPub, otherPub, addr, 2000), ErrWrongKey},
		{"iat equal", w.newJWT(t, addr, 1000), ErrNotNewer},
		{"iat earlier", w.newJWT(t, addr, 999), ErrNotNewer},
		{"bearer token", bearer, ErrBearerToken},
		{"larger than the budget", oversize, ErrTooLarge},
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
			if ents := ents(t)(os.ReadDir(filepath.Dir(p))); len(ents) != 2 { // the creds file and its lock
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
	if err := Swap(p, w.newJWT(t, addr, 2000), Want{Address: addr}); err != nil {
		t.Fatal(err)
	}
	if fi := stat(t)(os.Stat(p)); fi.Mode().Perm() != 0o400 {
		t.Fatalf("mode %v", fi.Mode().Perm())
	}
}

func TestSignerIsTheAccountKeyOrTheCurrentSigningKey(t *testing.T) {
	w := newWorld(t)
	acctPub := str(t)(w.acct.PublicKey())
	// The current credential is signed by w.signer. The account key signing directly passes, so does w.signer again.
	for name, nj := range map[string]string{
		"account key directly":     issue(t, w.acct, "", w.userPub, addr, 2000),
		"account key with its own": issue(t, w.acct, acctPub, w.userPub, addr, 2000),
		"current signing key":      issue(t, w.signer, acctPub, w.userPub, addr, 2000),
	} {
		if _, err := Check(w.creds, nj, Want{Address: addr}); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
}

func TestExpiryZeroMeansNoExpiry(t *testing.T) {
	w := newWorld(t)
	acctPub := str(t)(w.acct.PublicKey())
	now := time.Now().Unix()
	nj := issueWindow(t, w.signer, acctPub, w.userPub, addr, 2000, now+3600, now-60)
	if _, err := Check(w.creds, nj, Want{Address: addr}); err != nil {
		t.Fatal(err)
	}
}

func TestIssuedWithinClockSkewPasses(t *testing.T) {
	w := newWorld(t)
	nj := w.newJWT(t, addr, time.Now().Unix()+60)
	if _, err := Check(w.creds, nj, Want{Address: addr}); err != nil {
		t.Fatal(err)
	}
}

func TestConcurrentSwapsKeepTheNewest(t *testing.T) {
	for i := 0; i < 50; i++ {
		w := newWorld(t)
		p := w.file(t)
		older, newer := w.newJWT(t, addr, 2000), w.newJWT(t, addr, 3000)
		var wg sync.WaitGroup
		for _, nj := range []string{older, newer} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if err := Swap(p, nj, Want{Address: addr}); err != nil && !errors.Is(err, ErrNotNewer) {
					t.Error(err)
				}
			}()
		}
		wg.Wait()
		if tok := str(t)(nkeys.ParseDecoratedJWT(raw(t)(os.ReadFile(p)))); tok != newer {
			t.Fatalf("round %d: the file does not hold the newest credential", i)
		}
	}
}

func TestConcurrentSwapsThroughASymlinkAndItsTargetKeepTheNewest(t *testing.T) {
	defer func() { afterCheck = func() {} }()
	for i := 0; i < 100; i++ {
		w := newWorld(t)
		target := w.file(t)
		link := filepath.Join(t.TempDir(), "link.creds")
		fatal(t, os.Symlink(target, link))
		older, newer := w.newJWT(t, addr, 2000), w.newJWT(t, addr, 3000)
		// Hold the first swap to reach the hook until the second does, or briefly, so both re-read together when
		// nothing serializes them.
		var mu sync.Mutex
		var arrived int
		both := make(chan struct{})
		afterCheck = func() {
			mu.Lock()
			arrived++
			if arrived == 2 {
				close(both)
			}
			mu.Unlock()
			select {
			case <-both:
			case <-time.After(20 * time.Millisecond):
			}
		}
		var wg sync.WaitGroup
		for _, c := range []struct{ via, jwt string }{{link, older}, {target, newer}} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				err := Swap(c.via, c.jwt, Want{Address: addr})
				if err != nil && !errors.Is(err, ErrNotNewer) && !errors.Is(err, ErrChanged) {
					t.Error(err)
				}
			}()
		}
		wg.Wait()
		if tok := str(t)(nkeys.ParseDecoratedJWT(raw(t)(os.ReadFile(target)))); tok != newer {
			t.Fatalf("round %d: the file does not hold the newest credential", i)
		}
	}
}

func TestLockFileStaysAndABusyLockReplacesNothing(t *testing.T) {
	w := newWorld(t)
	p := w.file(t)
	if err := Swap(p, w.newJWT(t, addr, 2000), Want{Address: addr}); err != nil {
		t.Fatal(err)
	}
	if fi := stat(t)(os.Stat(p + ".lock")); fi.Mode().Perm() != 0o600 {
		t.Fatalf("lock mode %v", fi.Mode().Perm())
	}
	_, unlock, err := lockFile(context.Background(), p)
	fatal(t, err)
	old := lockWait
	lockWait = 50 * time.Millisecond
	defer func() { lockWait = old }()
	before := raw(t)(os.ReadFile(p))
	if err := Swap(p, w.newJWT(t, addr, 3000), Want{Address: addr}); !errors.Is(err, ErrLockTimeout) {
		t.Fatalf("Swap = %v", err)
	}
	unlock()
	if string(raw(t)(os.ReadFile(p))) != string(before) {
		t.Fatal("a refused swap changed the file")
	}
	if _, err := os.Stat(p + ".lock"); err != nil {
		t.Fatal("the lock file was removed")
	}
}

func TestSwapThroughASymlinkReplacesTheTarget(t *testing.T) {
	w := newWorld(t)
	target := w.file(t)
	link := filepath.Join(t.TempDir(), "link.creds")
	fatal(t, os.Symlink(target, link))
	nj := w.newJWT(t, addr, 2000)
	if err := Swap(link, nj, Want{Address: addr}); err != nil {
		t.Fatal(err)
	}
	if fi := stat(t)(os.Lstat(link)); fi.Mode()&os.ModeSymlink == 0 {
		t.Fatal("the link was replaced by a file")
	}
	if tok := str(t)(nkeys.ParseDecoratedJWT(raw(t)(os.ReadFile(target)))); tok != nj {
		t.Fatal("the target does not hold the delivered JWT")
	}
}

func TestSwapContextEndsTheLockWaitWhenTheContextIsDone(t *testing.T) {
	defer SetLockWaitForTest(time.Minute)()
	w := newWorld(t)
	for _, tc := range []struct {
		name string
		hold func(t *testing.T, p string) string // returns the path to swap through
	}{
		{"plain path", func(t *testing.T, p string) string {
			_, unlock, err := lockFile(context.Background(), p)
			fatal(t, err)
			t.Cleanup(unlock)
			return p
		}},
		{"symlink, resolved lock held", func(t *testing.T, p string) string {
			link := filepath.Join(t.TempDir(), "link.creds")
			fatal(t, os.Symlink(p, link))
			_, unlock, err := lockFile(context.Background(), p)
			fatal(t, err)
			t.Cleanup(unlock)
			return link
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := w.file(t)
			before := raw(t)(os.ReadFile(p))
			path := tc.hold(t, p)
			ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
			defer cancel()
			start := time.Now()
			err := SwapContext(ctx, path, w.newJWT(t, addr, 2000), Want{Address: addr})
			if !errors.Is(err, ErrLockTimeout) {
				t.Fatalf("SwapContext = %v", err)
			}
			if el := time.Since(start); el > 2*time.Second {
				t.Fatalf("waited %v, the context ended at 100ms", el)
			}
			if string(raw(t)(os.ReadFile(p))) != string(before) {
				t.Fatal("a refused swap changed the file")
			}
		})
	}
}

// A symlinked folder on the way gives the lock file two names: Swap must not wait for its own lock.
func TestSwapThroughASymlinkedFolderTakesTheLockOnce(t *testing.T) {
	defer SetLockWaitForTest(200 * time.Millisecond)()
	defer func() { afterCheck = func() {} }()
	w := newWorld(t)
	target := w.file(t)
	dir := filepath.Join(t.TempDir(), "dir")
	fatal(t, os.Symlink(filepath.Dir(target), dir))
	held := false
	afterCheck = func() {
		f, err := os.Open(target + ".lock")
		fatal(t, err)
		defer f.Close()
		held = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) == syscall.EWOULDBLOCK
	}
	nj := w.newJWT(t, addr, 2000)
	fatal(t, Swap(filepath.Join(dir, filepath.Base(target)), nj, Want{Address: addr}))
	if !held {
		t.Fatal("the lock was not held during the swap")
	}
	if tok := str(t)(nkeys.ParseDecoratedJWT(raw(t)(os.ReadFile(target)))); tok != nj {
		t.Fatal("the file does not hold the delivered JWT")
	}
}
