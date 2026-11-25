package main

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bogworks/mash/internal/cliframe"
	"github.com/bogworks/mash/internal/config"
)

// cli.go reports a failed prompt in style A (CHG-17, TO-10, TO-11) once framedIn has let it through unchanged: the
// "mash: " prefix of the endpoint's text (the goldens in internal/endpoint) becomes "error: ", the words stay, and no
// hint follows a refusal by the peer.
func TestPromptRefusalReachesStderrInStyleA(t *testing.T) {
	for _, code := range []string{"400", "401", "403"} {
		b, err := os.ReadFile(filepath.Join("..", "..", "internal", "endpoint", "testdata", "prompt_refused_"+code+".golden"))
		if err != nil {
			t.Fatal(err)
		}
		in := errors.New(string(bytes.TrimSuffix(b, []byte("\n"))))
		got := framedIn(config.Config{}, "o.dev.alice", in)
		if got != in {
			t.Fatalf("%s: framedIn changed the refusal: %v", code, got)
		}
		var stdout, stderr bytes.Buffer
		if c := cliframe.Report(&stdout, &stderr, promptFailure(got), false); c != 1 {
			t.Errorf("%s: exit %d, want 1", code, c)
		}
		if want := "error: " + strings.TrimPrefix(string(b), "mash: "); stderr.String() != want || stdout.Len() != 0 {
			t.Errorf("%s: stderr %q, stdout %q, want stderr %q", code, stderr.String(), stdout.String(), want)
		}
	}
}

// CHG-17: every error line of mash prompt, with its hint and exit code.
func TestPromptErrorLinesAreStyleA(t *testing.T) {
	for _, tc := range []struct{ name, in, want string }{
		{"malformed", "mash: prompt refused: 400 malformed Agent-Sender header", "error: prompt refused: 400 malformed Agent-Sender header\n"},
		{"cap", "mash: prompt refused: 401 too many recent prompts: try again shortly", "error: prompt refused: 401 too many recent prompts: try again shortly\n"},
		{"too large", "mash: prompt refused: 413 prompt too large (this one is 9)", "error: prompt refused: 413 prompt too large (this one is 9)\n"},
		{"not online", "mash: o.dev.zed is not online (no SAP registration answered)", "error: o.dev.zed is not online (no SAP registration answered)\nhint: mash who\n"},
		{"connect", "mash: connect nats://h:4222: refused", "error: connect nats://h:4222: refused\nhint: mash doctor\n"},
		{"credentials", "mash: credentials: no such file", "error: credentials: no such file\nhint: mash doctor\n"},
		{"not sent", "not sent: could not sign: your name is too long", "error: not sent: could not sign: your name is too long\n"},
	} {
		var stdout, stderr bytes.Buffer
		if c := cliframe.Report(&stdout, &stderr, promptFailure(errors.New(tc.in)), false); c != 1 {
			t.Errorf("%s: exit %d, want 1", tc.name, c)
		}
		if stderr.String() != tc.want || stdout.Len() != 0 {
			t.Errorf("%s: stderr %q stdout %q, want stderr %q", tc.name, stderr.String(), stdout.String(), tc.want)
		}
		if strings.HasPrefix(stderr.String(), "mash: ") || strings.HasPrefix(stderr.String(), "usage:") {
			t.Errorf("%s: old style: %q", tc.name, stderr.String())
		}
	}
}

// The usage line is style A, exit 2, and comes before anything is opened (no endpoint is configured here).
func TestPromptUsageIsStyleAExit2(t *testing.T) {
	for _, args := range [][]string{{"prompt"}, {"prompt", "o.dev.zed"}} {
		var stdout, stderr bytes.Buffer
		code := cli(config.Config{}, args, strings.NewReader(""), &stdout, &stderr)
		want := "error: mash prompt needs <to> and the message text\nhint: mash prompt --help\n"
		if code != 2 || stderr.String() != want || stdout.Len() != 0 {
			t.Errorf("%v: exit %d, stderr %q, stdout %q", args, code, stderr.String(), stdout.String())
		}
	}
}

// A refused plaintext NATS URL is a configuration error: promptFailure keeps the exit code 2 the open failure carries,
// wrapped or not, and still words it in style A.
type codedOpenError struct{}

func (codedOpenError) Error() string { return "mash: connect nats://h:4222: plaintext refused" }
func (codedOpenError) ExitCode() int { return 2 }

func TestPromptFailureKeepsConfigExitCode(t *testing.T) {
	for name, in := range map[string]error{
		"bare":    codedOpenError{},
		"wrapped": fmt.Errorf("mash: connect nats://h:4222: %w", codedOpenError{}),
	} {
		var stdout, stderr bytes.Buffer
		if c := cliframe.Report(&stdout, &stderr, promptFailure(in), false); c != 2 {
			t.Errorf("%s: exit %d, want 2", name, c)
		}
		if !strings.HasPrefix(stderr.String(), "error: connect nats://h:4222: ") || stdout.Len() != 0 {
			t.Errorf("%s: stderr %q stdout %q", name, stderr.String(), stdout.String())
		}
	}
}

// TO-8: a prompt that signing refuses is the spec's one line in style A, with no hint, exit 1 (CHG-8, CHG-17).
func TestPromptSigningRefusalMatchesSpec(t *testing.T) {
	c, ok := specCases(t, "prompt")["A prompt that signing refuses"]
	if !ok {
		t.Fatal("spec/mash.json has no 'A prompt that signing refuses' case for prompt")
	}
	var stdout, stderr bytes.Buffer
	code := cliframe.Report(&stdout, &stderr, promptFailure(errors.New("not sent: could not sign: your name is too long")), false)
	c.check(t, ran{code: code, out: stdout.String(), errs: stderr.String()})
}

// TO-10 and TO-11: a prompt the peer refuses, and one past a nonce cap, are the spec's lines in style A, with no hint, exit 1
// (CHG-5 to CHG-7, CHG-17).
func TestPromptPeerRefusalsMatchSpec(t *testing.T) {
	for name, in := range map[string]string{
		"A prompt a peer refuses":        "mash: prompt refused: 400 malformed Agent-Sender header",
		"A live prompt past a nonce cap": "mash: prompt refused: 401 too many recent prompts: try again shortly",
	} {
		c, ok := specCases(t, "prompt")[name]
		if !ok {
			t.Fatalf("spec/mash.json has no %q case for prompt", name)
		}
		var stdout, stderr bytes.Buffer
		code := cliframe.Report(&stdout, &stderr, promptFailure(errors.New(in)), false)
		c.check(t, ran{code: code, out: stdout.String(), errs: stderr.String()})
	}
}
