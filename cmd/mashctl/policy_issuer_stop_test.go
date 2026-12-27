//go:build policy

package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/nats-io/jwt/v2"
	"github.com/nats-io/nkeys"

	"github.com/bogworks/mash/internal/apply"
	"github.com/bogworks/mash/internal/cliframe"
	"github.com/bogworks/mash/internal/config"
	"github.com/bogworks/mash/internal/policy/engine"
	"github.com/bogworks/mash/internal/policyapply"
	"github.com/bogworks/mash/internal/sap"
)

// issuerErr is the refusal of the issuer check itself, for an account record signed by a key the trust does not accept.
func issuerErr(t *testing.T) error {
	t.Helper()
	pub := func(create func() (nkeys.KeyPair, error)) (nkeys.KeyPair, string) {
		kp, err := create()
		if err != nil {
			t.Fatal(err)
		}
		p, err := kp.PublicKey()
		if err != nil {
			t.Fatal(err)
		}
		return kp, p
	}
	_, account := pub(nkeys.CreateAccount)
	signer, _ := pub(nkeys.CreateOperator)
	_, accepted := pub(nkeys.CreateOperator)
	tok, err := jwt.NewAccountClaims(account).Encode(signer)
	if err != nil {
		t.Fatal(err)
	}
	trust, err := apply.NewTrust(accepted, "")
	if err != nil {
		t.Fatal(err)
	}
	_, err = apply.VerifyAccountJWT(tok, account, trust)
	if !errors.Is(err, apply.ErrIssuerNotAccepted) {
		t.Fatalf("the issuer check gave %v", err)
	}
	return fmt.Errorf("the applied account record fails the local check: %w", err)
}

const repairWords = "with the operator key\nhint: "

// repairCommand is the command the hint of text output gives, its continued lines joined.
func repairCommand(t *testing.T, stderr string) string {
	t.Helper()
	_, after, ok := strings.Cut(stderr, repairWords)
	if !ok || !strings.Contains(stderr, "repair: replace the key in") || !strings.Contains(stderr, "operator.nk") {
		t.Fatalf("no repair hint:\n%s", stderr)
	}
	return strings.Join(strings.Fields(strings.ReplaceAll(after, "\\\n", " ")), " ")
}

// narrow fails for a line of over 80 columns that could have been folded: one with more than one word of it past the
// indent and no path that alone is that long.
func narrow(t *testing.T, stderr string) {
	t.Helper()
	for _, l := range strings.Split(stderr, "\n") {
		long := false
		for _, w := range strings.Fields(l) {
			long = long || utf8.RuneCountInString(w) > 50
		}
		if utf8.RuneCountInString(l) > 80 && !long {
			t.Errorf("line over 80 columns: %q", l)
		}
	}
}

// flat80 is text with its folding undone.
func flat80(text string) string { return strings.Join(strings.Fields(text), " ") }

func hintOf(t *testing.T, stdout string) (msg, hint string) {
	t.Helper()
	var got struct{ Error, Hint string }
	if err := json.Unmarshal([]byte(stdout), &got); err != nil {
		t.Fatalf("%v: %q", err, stdout)
	}
	if !strings.Contains(got.Error, "not an accepted issuer") || strings.Contains(got.Error, "restart") ||
		!strings.Contains(got.Error, "operator.nk with the operator key") || !strings.HasPrefix(got.Hint, "mashctl ") ||
		strings.ContainsAny(got.Hint, "\n\\") {
		t.Errorf("json %+v", got)
	}
	return got.Error, got.Hint
}

func TestApplyIssuerRefusalGivesTheRepair(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"file", []string{"policy.json"}, "mashctl policy apply policy.json"},
		{"flags", []string{"policy.json", "--block-recent-senders", "--expect-generation", "1", "--detail"},
			"mashctl policy apply policy.json --block-recent-senders --expect-generation 1 --detail"},
		{"finish", []string{"--finish"}, "mashctl policy apply --finish"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := applyFixture(t)
			useEngine(t, &fakeEngine{err: fmt.Errorf("sign generation 2: %w", issuerErr(t))})
			args := append([]string{"policy", "apply"}, tc.args...)
			_, errb, code := p.run(args...)
			if code != 1 || !strings.Contains(errb, "apply failed: sign generation 2") || strings.Contains(errb, "restart") {
				t.Fatalf("exit %d:\n%s", code, errb)
			}
			if got := repairCommand(t, errb); got != tc.want {
				t.Errorf("command %q, want %q", got, tc.want)
			}
			narrow(t, errb)
			out, _, code := p.run(append(args, "--json")...)
			if code != 1 {
				t.Errorf("exit %d", code)
			}
			if _, hint := hintOf(t, out); !strings.HasSuffix(hint, tc.want+" --json") {
				t.Errorf("hint %q", hint)
			}
		})
	}
}

// The global flags the person gave stay; a server URL with a user before the host, and a key, are not shown.
func TestRunAgainKeepsGlobalFlags(t *testing.T) {
	g := cliframe.Global{ConfigDir: "/c/my dir", Creds: "/c/admin.creds", CA: "/c/ca.pem", Endpoint: "o.dev.a", Detail: true,
		Servers: []string{"tls://bob:hunter2@nats2:4222", "tls://nats1:4222"},
		Set:     map[string]bool{"--config-dir": true, "--server": true, "--creds": true, "--ca": true, "--endpoint": true, "--no-color": true}}
	got := runAgain(g, true, "mashctl policy apply", "policy.json")
	want := []string{"mashctl policy apply", "policy.json", "--config-dir '/c/my dir'", "--server URL",
		"--server tls://nats1:4222", "--creds /c/admin.creds", "--ca /c/ca.pem", "--endpoint o.dev.a", "--detail", "--json", "--no-color"}
	if !slices.Equal(got, want) {
		t.Errorf("got %q", got)
	}
	lines := commandLines(got)
	narrow(t, lines)
	if joined := strings.Join(strings.Fields(strings.ReplaceAll(lines, "\\\n", " ")), " "); joined != strings.Join(want, " ") {
		t.Errorf("lines %q", lines)
	}
}

func TestApplyOtherFailureHasNoRepair(t *testing.T) {
	p := applyFixture(t)
	useEngine(t, &fakeEngine{err: errors.New("the ledger is gone")})
	_, errb, code := p.run("policy", "apply", "policy.json")
	if code != 1 || strings.Contains(errb, "operator.nk") || !strings.Contains(errb, "apply failed: the ledger is gone") {
		t.Errorf("exit %d:\n%s", code, errb)
	}
}

func TestCreateIssuerRefusalGivesTheRepair(t *testing.T) {
	rawErr(t)
	s := newShowEnv(t, true)
	s.state(3, 0, policyapply.StateApplied)
	fake := useFakeCreate(t, s)
	fake.err = fmt.Errorf("read the account JWT: %w", issuerErr(t))
	out := t.TempDir()
	_, file, _ := epKey(t, out, "k")
	join := filepath.Join(out, "k.join")
	addr := testenvOwnerAddr("dev", "ni")
	for _, tc := range []struct {
		args []string
		want string
	}{
		{nil, "mashctl endpoint create " + addr},
		{[]string{"--out", join, "--public-key", file},
			"mashctl endpoint create " + addr + " --out " + join + " --public-key " + file},
	} {
		args := append([]string{"endpoint", "create", addr}, tc.args...)
		_, errb, code := s.run(args...)
		if code != 1 || !strings.Contains(flat80(errb), "not an accepted issuer") || strings.Contains(errb, "restart") {
			t.Fatalf("exit %d:\n%s", code, errb)
		}
		if got := repairCommand(t, errb); got != tc.want {
			t.Errorf("command %q, want %q", got, tc.want)
		}
		narrow(t, errb)
		so, _, code := s.run(append(args, "--json")...)
		if code != 1 {
			t.Errorf("exit %d", code)
		}
		if _, hint := hintOf(t, so); !strings.HasSuffix(hint, tc.want+" --json") {
			t.Errorf("hint %q", hint)
		}
	}
}

// With --public-key the revocation read verifies the account record first, and refuses it the same way.
func TestCreateIssuerRefusalOfTheRevocationRead(t *testing.T) {
	rawErr(t)
	s := newShowEnv(t, true)
	s.state(3, 0, policyapply.StateApplied)
	useFakeCreate(t, s)
	refusal := issuerErr(t)
	fakeKeyRevoked(t, func(string) (bool, error) { return false, refusal })
	out := t.TempDir()
	_, file, _ := epKey(t, out, "k")
	join := filepath.Join(out, "k.join")
	addr := testenvOwnerAddr("dev", "nr")
	_, errb, code := s.run("endpoint", "create", addr, "--out", join, "--public-key", file, "--dry-run")
	if code != 1 || !strings.Contains(errb, "cannot tell whether the public key") {
		t.Fatalf("exit %d:\n%s", code, errb)
	}
	want := "mashctl endpoint create " + addr + " --out " + join + " --public-key " + file + " --dry-run"
	if got := repairCommand(t, errb); got != want {
		t.Errorf("command %q, want %q", got, want)
	}
}

// A .pending file kept by a create that the issuer check stops is named.
func TestCreateIssuerRefusalNamesTheKeptPendingFile(t *testing.T) {
	rawErr(t)
	s := newShowEnv(t, true)
	s.state(3, 0, policyapply.StateApplied)
	useFakeCreate(t, s)
	refusal := issuerErr(t)
	fakeKeyRevoked(t, func(string) (bool, error) { return false, refusal })
	out := t.TempDir()
	pub, file, _ := epKey(t, out, "k")
	join := filepath.Join(out, "k.join")
	addr := testenvOwnerAddr("dev", "nk")
	a, err := sap.ParseAddress(addr)
	if err != nil {
		t.Fatal(err)
	}
	mustWrite(t, join+".pending", epMarker(pub, a, false))
	args := []string{"endpoint", "create", addr, "--out", join, "--public-key", file}
	_, errb, code := s.run(args...)
	if code != 1 || !strings.Contains(squeezed(errb), squeezed(join+".pending was kept")) {
		t.Fatalf("exit %d:\n%s", code, errb)
	}
	narrow(t, errb)
	so, _, _ := s.run(append(args, "--json")...)
	if msg, _ := hintOf(t, so); !strings.Contains(msg, join+".pending was kept") {
		t.Errorf("json %q", msg)
	}
}

// A write that may be on a server is not that refusal: something was pushed.
func TestCreateAfterAPushHasNoIssuerRepair(t *testing.T) {
	rawErr(t)
	s := newShowEnv(t, true)
	s.state(3, 0, policyapply.StateApplied)
	fake := useFakeCreate(t, s)
	fake.err = &engine.CreateMayBeWrittenError{Err: fmt.Errorf("the write could not be proved: %w", issuerErr(t))}
	_, errb, code := s.run("endpoint", "create", testenvOwnerAddr("dev", "mb"))
	if code != 1 || strings.Contains(errb, "operator.nk") {
		t.Errorf("exit %d:\n%s", code, errb)
	}
}

// With no policy in force the repair is not added: the output is what it was without one (ADR 0214).
func TestCreateIssuerRefusalWithNoPolicyHasNoRepair(t *testing.T) {
	for _, staged := range []bool{false, true} {
		t.Run(map[bool]string{false: "public key", true: "staged key"}[staged], func(t *testing.T) {
			rawErr(t)
			s := newShowEnv(t, true)
			useFakeCreate(t, s)
			refusal := issuerErr(t)
			fakeKeyRevoked(t, func(string) (bool, error) { return false, refusal })
			out := t.TempDir()
			join := filepath.Join(out, "k.join")
			args := []string{"endpoint", "create", testenvOwnerAddr("dev", "np"), "--out", join}
			want := "cannot tell whether the staged key"
			if staged {
				if _, _, _, err := epStageKey(join + ".pending"); err != nil {
					t.Fatal(err)
				}
			} else {
				_, file, _ := epKey(t, out, "k")
				args = append(args, "--public-key", file, "--dry-run")
				want = "cannot tell whether the public key"
			}
			so, errb, code := s.run(args...)
			if code != 1 || !strings.Contains(flat80(errb), want) {
				t.Fatalf("exit %d:\n%s", code, errb)
			}
			js, _, _ := s.run(append(args, "--json")...)
			if all := so + errb + js; strings.Contains(all, "operator.nk") || strings.Contains(all, "replace the key") {
				t.Errorf("a repair hint with no policy in force:\n%s\n%s", errb, js)
			}
		})
	}
}

// A path longer than a message is cut at stays whole in the command to run again, and a user in it is still not shown.
func TestRunAgainKeepsALongPath(t *testing.T) {
	long := "/c/" + strings.Repeat("d", 2*config.CleanMax)
	g := cliframe.Global{ConfigDir: long, Creds: long + "/tls://bob:hunter2@nats2:4222",
		Set: map[string]bool{"--config-dir": true, "--creds": true}}
	got := runAgain(g, false, "mashctl policy apply")
	want := []string{"mashctl policy apply", "--config-dir " + long, "--creds PATH"}
	if !slices.Equal(got, want) {
		t.Errorf("got %q", got)
	}
}

// A value that begins with a dash is taken only as --flag=value, and is given back in that form.
func TestRunAgainKeepsADashValueJoined(t *testing.T) {
	g := cliframe.Global{ConfigDir: "-my dir", CA: "-ca.pem", Set: map[string]bool{"--config-dir": true, "--ca": true}}
	got := runAgain(g, false, "mashctl policy apply")
	want := []string{"mashctl policy apply", "--config-dir='-my dir'", "--ca=-ca.pem"}
	if !slices.Equal(got, want) {
		t.Errorf("got %q", got)
	}
}

func TestCreateIssuerRefusalKeepsADashValueJoined(t *testing.T) {
	rawErr(t)
	s := newShowEnv(t, true)
	s.state(3, 0, policyapply.StateApplied)
	fake := useFakeCreate(t, s)
	fake.err = fmt.Errorf("read the account JWT: %w", issuerErr(t))
	out := t.TempDir()
	_, file, _ := epKey(t, out, "k")
	raw, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	t.Chdir(out)
	if err := os.WriteFile("-k.pub", raw, 0o600); err != nil {
		t.Fatal(err)
	}
	addr := testenvOwnerAddr("dev", "nd")
	_, errb, code := s.run("endpoint", "create", addr, "--out=-k.join", "--public-key=-k.pub")
	if code != 1 {
		t.Fatalf("exit %d:\n%s", code, errb)
	}
	want := "mashctl endpoint create " + addr + " --out=-k.join --public-key=-k.pub"
	if got := repairCommand(t, errb); got != want {
		t.Errorf("command %q, want %q", got, want)
	}
}
