package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/micro"

	"github.com/bogworks/mash/internal/cliframe"
	"github.com/bogworks/mash/internal/config"
	"github.com/bogworks/mash/internal/sap"
	"github.com/bogworks/mash/internal/sapsdk"
)

// answeringPeer registers the endpoint name as a prompt target that is discovered like a real one: each prompt goes to
// answer, with the peer's own connection.
func answeringPeer(t *testing.T, w *world, name string, answer func(*nats.Conn, micro.Request)) {
	t.Helper()
	// The command checks each registration (REQ-016), so this one is signed by the peer's own key.
	creds := w.env[name]["MASH_CREDS"]
	target := w.e.ConnAs(t, creds, name)
	subj := mustSubj(tAddr(name)).Prompt
	id, err := sapsdk.IdentityFromCredsAt(creds, mustReadFile(t, creds))
	if err != nil {
		t.Fatal(err)
	}
	a := tAddr(name)
	sig, err := id.IDSig(sap.AgentName, a.Owner, subj)
	if err != nil {
		t.Fatal(err)
	}
	svc, err := micro.AddService(target, micro.Config{
		Name: sap.ServiceName, Version: "0.0.1",
		Metadata: map[string]string{"agent": sap.AgentName, "owner": a.Owner, "group": a.Group,
			"instance": a.Instance, "protocol_version": sap.ProtocolVersion, "user_nkey": id.User,
			"account": id.Account, "id_sig": sig},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = svc.Stop() })
	if err := svc.AddEndpoint("prompt", micro.HandlerFunc(func(r micro.Request) { answer(target, r) }),
		micro.WithEndpointSubject(subj), micro.WithEndpointQueueGroup(sap.QueueGroup)); err != nil {
		t.Fatal(err)
	}
	if err := target.Flush(); err != nil {
		t.Fatal(err)
	}
}

// The goldens live beside the code that builds the line (internal/endpoint, which tests the real service's refusals).
// This runs the real CLI (run, as main does) with `mash prompt` against a target that is discovered like a real one
// and refuses with each code; the actual stdout and stderr are compared with the goldens: stdout is empty and stderr
// is the golden in style A (CHG-17, TO-10, TO-11): the "mash: " prefix of the endpoint's text becomes "error: ", the
// words stay, and no hint follows a refusal by the peer (the plain-text warning line, which is not part of the golden,
// is taken out first).
func TestPromptRefusalReachesStderrInStyleA(t *testing.T) {
	for _, code := range []string{"400", "401", "403"} {
		t.Run(code, func(t *testing.T) {
			want, err := os.ReadFile(filepath.Join("..", "..", "internal", "endpoint", "testdata", "prompt_refused_"+code+".golden"))
			if err != nil {
				t.Fatal(err)
			}
			text := strings.TrimSuffix(strings.TrimPrefix(string(want), "mash: prompt refused: "+code+" "), "\n")
			w := newWorld(t, "alpha", "beta")
			answeringPeer(t, w, "beta", func(target *nats.Conn, r micro.Request) {
				em := nats.NewMsg(r.Reply())
				em.Header.Set("Nats-Service-Error-Code", code)
				em.Header.Set("Nats-Service-Error", text)
				_ = target.PublishMsg(em)
				_ = target.Publish(r.Reply(), nil)
			})

			var stdout, stderr bytes.Buffer
			exit := run([]string{"prompt", tTo("beta"), "hello"}, envFrom(w.env["alpha"]), strings.NewReader(""), &stdout, &stderr)
			if exit == 0 {
				t.Fatalf("exit 0; stdout %q stderr %q", stdout.String(), stderr.String())
			}
			if stdout.Len() != 0 {
				t.Errorf("stdout %q", stdout.String())
			}
			if got, wantA := withoutPlainWarning(stderr.String()), "error: "+strings.TrimPrefix(string(want), "mash: "); got != wantA {
				t.Errorf("stderr %q, want %q", got, wantA)
			}
		})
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
		code := cli(context.Background(), config.Config{}, args, strings.NewReader(""), &stdout, &stderr)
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

// The usage error comes out of run too, ahead of a configuration error: exit 2, not the configuration's exit 1.
func TestPromptUsageBeatsAConfigurationError(t *testing.T) {
	env := func(k string) string {
		if k == "MASH_CALL_TIMEOUT" {
			return "zz" // a configuration error: run reports it as exit 1 before any command runs
		}
		return ""
	}
	for _, args := range [][]string{{"prompt"}, {"prompt", "o.dev.zed"}} {
		var stdout, stderr bytes.Buffer
		code := run(args, env, strings.NewReader(""), &stdout, &stderr)
		want := "error: mash prompt needs <to> and the message text\nhint: mash prompt --help\n"
		if code != 2 || stderr.String() != want || stdout.Len() != 0 {
			t.Errorf("%v: exit %d, stderr %q, stdout %q", args, code, stderr.String(), stdout.String())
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
