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
	// "another endpoint" has one fault, the name: its key is this endpoint's own
	uo, err := jwt.DecodeUserClaims(fc[0].JWT)
	if err != nil || fc[0].Case != "another endpoint" || uo.Name != other.Address || uo.Subject != f.pub {
		t.Errorf("another endpoint: %+v %v", uo, err)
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

func TestInstalledFirstRuns(t *testing.T) {
	before := credsState{Key: "UK", Seed: "UK", Name: "alice.dev.dave", Iat: 5}
	after := before
	after.Iat = 7
	if !installedFirstRuns(before, after, 7) {
		t.Error("the first run's credential is not seen")
	}
	if installedFirstRuns(before, after, 6) {
		t.Error("a credential signed after the first run's counts as the first run's")
	}
	other := after
	other.Name = "alice.dev.carol"
	if installedFirstRuns(before, other, 7) {
		t.Error("another name with the first run's iat counts")
	}
}

func TestPolicyFiles(t *testing.T) {
	dir := t.TempDir()
	find := func() []string {
		t.Helper()
		got, err := policyFiles(dir)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	if got := find(); len(got) != 0 {
		t.Fatalf("an empty directory has %v", got)
	}
	os.MkdirAll(filepath.Join(dir, "config"), 0o700)
	os.WriteFile(filepath.Join(dir, "config", "alice.dev.bob.creds"), []byte("x"), 0o600)
	if got := find(); len(got) != 0 {
		t.Fatalf("no policy file, found %v", got)
	}
	os.WriteFile(filepath.Join(dir, "config", "Policy.yaml"), []byte("x"), 0o600)
	os.WriteFile(filepath.Join(dir, "mash-policy.json"), []byte("x"), 0o600)
	if got := find(); len(got) != 2 {
		t.Fatalf("found %v", got)
	}
	if _, err := policyFiles(filepath.Join(dir, "none")); err == nil {
		t.Error("a folder that cannot be read counts as holding no policy file")
	}
	locked := filepath.Join(dir, "locked")
	os.MkdirAll(locked, 0o700)
	os.Chmod(locked, 0)
	t.Cleanup(func() { os.Chmod(locked, 0o700) })
	if _, err := os.ReadDir(locked); err != nil { // root reads it all the same
		if _, err := policyFiles(dir); err == nil {
			t.Error("an unreadable folder is passed over")
		}
	}
}

func TestHoldCredsLockHoldsOffASwap(t *testing.T) {
	f := newAT26Fixture(t)
	time.Sleep(1100 * time.Millisecond) // the delivery is newer than the creds file's
	uc := jwt.NewUserClaims(f.pub)
	uc.Name = "alice.dev.bob"
	tok, _ := uc.Encode(f.acct)
	defer credswap.SetLockWaitForTest(50 * time.Millisecond)()
	release, err := holdCredsLock(f.path)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	want := credswap.Want{Address: "alice.dev.bob"}
	err = credswap.Swap(f.path, tok, want)
	if !errors.Is(err, credswap.ErrLockTimeout) || !strings.Contains(err.Error(), lockedText) {
		t.Fatalf("a swap while the lock is held: %v", err)
	}
	release()
	release()
	if err := credswap.Swap(f.path, tok, want); err != nil {
		t.Errorf("a swap after release: %v", err)
	}
}

func TestHeldOff(t *testing.T) {
	line := "mash[bob]: " + heldText + " in 5s: credswap: the creds file is " + lockedText + ": x\n"
	if !heldOff("other\n" + line) {
		t.Error("the line of a held swap is not seen")
	}
	if heldOff(heldText+" in 5s: a write failed\n"+lockedText+"\n") || heldOff("") {
		t.Error("another failure reads as a held swap")
	}
}

func TestFinishedFirst(t *testing.T) {
	good := `{"iat":7,"signed":false,"proved":true,"revoked_at":"1970-01-01T00:00:06Z"}`
	if !finishedFirst(good, 7) {
		t.Fatal("a finishing run is not seen")
	}
	for name, out := range map[string]string{
		"signed anew":               strings.Replace(good, `"signed":false`, `"signed":true`, 1),
		"no signed":                 strings.Replace(good, `"signed":false,`, "", 1),
		"another iat":               strings.Replace(good, `"iat":7`, `"iat":8`, 1),
		"not proved":                strings.Replace(good, `"proved":true`, `"proved":false`, 1),
		"not cancelled":             strings.Replace(good, `"1970-01-01T00:00:06Z"`, "null", 1),
		"cancelled at the iat":      strings.Replace(good, "00:06Z", "00:07Z", 1),
		"cancelled too early":       strings.Replace(good, "00:06Z", "00:05Z", 1),
		"cancelled at no time":      strings.Replace(good, `1970-01-01T00:00:06Z`, "now", 1),
		"cancelled a fraction late": strings.Replace(good, "00:06Z", "00:06.5Z", 1),
		"not JSON":                  "Renewed alice.dev.bob",
	} {
		if finishedFirst(out, 7) {
			t.Errorf("%s counts as finishing the first run", name)
		}
	}
}

func TestUnprovedRun(t *testing.T) {
	good := `{"iat":7,"signed":false,"proved":false,"revoked_at":null,"error":"x"}`
	if iat, ok := unprovedRun(good, false); !ok || iat != 7 {
		t.Fatalf("an unproved run is not seen: %d %v", iat, ok)
	}
	if _, ok := unprovedRun(strings.Replace(good, `"signed":false`, `"signed":true`, 1), true); !ok {
		t.Error("an unproved run that signed is not seen")
	}
	for name, out := range map[string]string{
		"signed anew": strings.Replace(good, `"signed":false`, `"signed":true`, 1),
		"no signed":   strings.Replace(good, `"signed":false,`, "", 1),
		"no iat":      strings.Replace(good, `"iat":7`, `"iat":null`, 1),
		"proved":      strings.Replace(good, `"proved":false`, `"proved":true`, 1),
		"no proved":   strings.Replace(good, `"proved":false,`, "", 1),
		"cancelled":   strings.Replace(good, "null", `"1970-01-01T00:00:06Z"`, 1),
		"not JSON":    "alice.dev.bob has not been seen",
	} {
		if _, ok := unprovedRun(out, false); ok {
			t.Errorf("%s counts as an unproved run", name)
		}
	}
}

func TestOnlyCommandsThatOverlapTheProofWaitCount(t *testing.T) {
	at := func(s int) time.Time { return time.Unix(int64(s), 0) }
	outside := []span{{at(1), at(2)}, {at(8), at(10)}, {at(20), at(21)}, {at(22), at(23)}}
	if n := overlapping(outside, at(10), at(20)); n != 0 {
		t.Errorf("%d commands outside the wait count", n)
	}
	inside := []span{{at(9), at(11)}, {at(12), at(13)}, {at(19), at(25)}, {at(5), at(30)}}
	if n := overlapping(append(outside, inside...), at(10), at(20)); n != 4 {
		t.Errorf("%d commands overlap the wait, want 4", n)
	}
	if overlapping(inside, time.Time{}, at(20)) != 0 || overlapping(inside, at(10), time.Time{}) != 0 {
		t.Error("a command counts for a wait not seen")
	}
	writes := []time.Time{at(1), at(12), at(14)}
	if got := firstAfter(writes, at(10)); !got.Equal(at(12)) {
		t.Errorf("the wait ends at %v", got)
	}
	if !firstAfter(writes, at(15)).IsZero() || !firstAfter(writes, time.Time{}).IsZero() {
		t.Error("an end is seen for a wait with none")
	}
}

func TestRunWithinSetsOneCommandsLimit(t *testing.T) {
	out := t.TempDir()
	r := &Runner{Out: out, Cwd: out, Timeout: 100 * time.Millisecond}
	args := []string{"sleep", "0.5"}
	if res := r.RunWithin(10*time.Second, out, "long", args, nil, ""); res.Code != 0 {
		t.Errorf("a command within its own limit: exit %d %s", res.Code, res.Stderr)
	}
	if res := r.Run("short", args, nil, ""); res.Code == 0 {
		t.Error("the runner's own limit changed for another command")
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

func TestChannelTextIsOnlyTheChannelNotifications(t *testing.T) {
	stdout := `{"jsonrpc":"2.0","id":1,"result":{"content":"a reply"}}` + "\n" +
		"mash[bob]: a log line\n" +
		`{"jsonrpc":"2.0","method":"notifications/claude/channel","params":{"content":"one"}}` + "\n" +
		`{"jsonrpc":"2.0","method":"notifications/message","params":{"content":"a log notice"}}` + "\n" +
		`{"jsonrpc":"2.0","method":"notifications/claude/channel","params":{"content":"two"}}` + "\n" +
		`{"method":"notifications/claude/channel","params":{"content":"no version"}}` + "\n" +
		`{"jsonrpc":"1.0","method":"notifications/claude/channel","params":{"content":"old version"}}` + "\n" +
		`{"jsonrpc":"2.0","id":2,"method":"notifications/claude/channel","params":{"content":"a request"}}` + "\n" +
		`{"jsonrpc":"2.0","id":null,"method":"notifications/claude/channel","params":{"content":"a null id"}}` + "\n" +
		`{"jsonrpc":"2.0","method":"notifications/claude/channel","params":{"content":"cut sh`
	if got := channelText(stdout); got != "one\ntwo" {
		t.Errorf("%q", got)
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
