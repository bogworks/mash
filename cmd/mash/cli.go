package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/bogworks/mash/internal/cliframe"
	"github.com/bogworks/mash/internal/cmdcore"
	"github.com/bogworks/mash/internal/config"
	"github.com/bogworks/mash/internal/endpoint"
	_ "github.com/bogworks/mash/internal/mash" // fills mashdoor
	"github.com/bogworks/mash/internal/mashdoor"
)

// What mash prompt says of an answer when the connection was lost during the prompt: its end came, or it did not. In the
// second case the prompt itself may have gone with the connection.
const (
	answerGapped  = "the connection was lost while the answer came in; part of it may be missing. The other side has the prompt and may have acted on it"
	answerStopped = "the connection was lost and no more of the answer came; part of it may be missing. The other side may have the prompt and may have acted on it"
)

// What mash prompt says when a signal ends it, before the prompt was sent and after.
const (
	interruptedUnsent = "interrupted; the prompt was not sent"
	interruptedSent   = "interrupted; the other side may still work on the prompt"
)

// cli runs the one-shot commands that are not on the command table (prompt) as the endpoint (MASH_ENDPOINT, owner.group.name), without taking its lease.
// sig is done when a signal asks the program to stop.
func cli(sig context.Context, cfg config.Config, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if args[0] == "prompt" && len(args) < 3 { // before anything is opened, as send's usage errors are
		return cliframe.Report(stdout, stderr, cliframe.Usagef("mash prompt needs <to> and the message text").WithHint("mash prompt --help"), false)
	}
	if args[0] == "prompt" && len(args) >= 3 { // an address is owner.group.name; the flat form is refused, nothing is attempted
		if _, err := cmdcore.ParseAddress(args[1], "mash prompt --help"); err != nil {
			return cliframe.Report(stdout, stderr, err, false)
		}
	}
	if cfg.Inert() {
		return cliframe.Report(stdout, stderr, cmdcore.NoEndpoint(cmdcore.NoneInstalled, args[0], nil), false)
	}
	ctx, cancel := context.WithTimeout(sig, cliDeadline(cfg))
	defer cancel()
	openCtx, openCancel := context.WithTimeout(ctx, cfg.OpenTimeout)
	handle, err := mashdoor.Open(openCtx, mashdoor.Spec{Config: cfg, Options: commandOptions(cfg, endpoint.ClientOptions{EndDiscoveryWithContext: true})})
	openCancel()
	prompted := false // ep.Prompt was called: an error from here on may have come after the publish
	fail := func(err error) int {
		if sig.Err() != nil {
			var sent *endpoint.PromptSilentError   // published, and the wait for the answer ended
			var unsent *endpoint.PromptUnsentError // not published
			switch {
			case errors.As(err, &sent):
				return cliframe.Report(stdout, stderr, cliframe.Failf("%s", interruptedSent), false)
			case !prompted || errors.As(err, &unsent):
				return cliframe.Report(stdout, stderr, cliframe.Failf("%s", interruptedUnsent), false)
			}
			// any other failure says what it is: "not sent" could be false
		}
		if f := framedIn(cfg, cfg.DisplayName(), err); f != err {
			return cliframe.Report(stdout, stderr, f, false)
		}
		return cliframe.Report(stdout, stderr, promptFailure(err), false)
	}
	if err != nil {
		return fail(err)
	}
	defer func() { _ = handle.Close() }()
	ep := mashdoor.Of(handle)
	short := func() (context.Context, context.CancelFunc) { return context.WithTimeout(ctx, cfg.CallTimeout) }

	switch args[0] {
	case "prompt":
		c, cc := short()
		subj, err := ep.DiscoverRecipient(c, args[1])
		cc()
		// A call_timeout under the 2 s of the look can end it: that is not "not online".
		var offline *endpoint.NotOnlineError
		if errors.As(err, &offline) && errors.Is(offline.Cause, context.DeadlineExceeded) && ctx.Err() == nil {
			return fail(errors.New("mash: the time (call_timeout) ran out while looking for the recipient"))
		}
		if err != nil {
			return fail(err)
		}
		// Once a signal has come the client is not asked for its state (it holds its lock while it connects).
		var was uint64
		if sig.Err() == nil {
			_, was = ep.ClientState()
		}
		if sig.Err() != nil { // nothing is sent once a signal has come
			return fail(sig.Err())
		}
		prompted = true
		err = ep.Prompt(ctx, subj, strings.Join(args[2:], " "), stdout)
		var silent *endpoint.PromptSilentError
		if err != nil && !errors.As(err, &silent) {
			return fail(err)
		}
		if err != nil && sig.Err() != nil { // the signal ended the wait: the client is not asked
			return fail(err)
		}
		// Pieces of the answer can go with a lost connection, its end too or not. No second prompt.
		_, now := ep.ClientState()
		if err != nil && now == was {
			return fail(err)
		}
		fmt.Fprintln(stdout)
		switch {
		case err != nil && sig.Err() != nil: // the signal came while the client was asked
			return fail(err)
		case err != nil:
			return fail(errors.New(answerStopped))
		case now != was:
			return fail(errors.New(answerGapped))
		}
	}
	return 0
}

// promptFailure is err in style A (CHG-17): the "mash: " prefix of the endpoint's text is dropped and the words after it
// stay. A hint is added only where it names a command that shows more: mash who for an endpoint that is not online,
// mash doctor for a failed connect or credentials. None follows a refusal by the peer or a signing refusal.
func promptFailure(err error) *cliframe.Error {
	msg := strings.TrimPrefix(err.Error(), "mash: ")
	e := cliframe.Failf("%s", msg)
	var xc interface{ ExitCode() int } // an error that carries its own code (a refused plain NATS URL is 2)
	if errors.As(err, &xc) && xc.ExitCode() == 2 {
		e.Code = 2
	}
	switch {
	case strings.HasSuffix(msg, " is not online (no SAP registration answered)"):
		return e.WithHint("mash who")
	case strings.HasPrefix(msg, "connect "), strings.HasPrefix(msg, "credentials: "):
		return e.WithHint("mash doctor")
	}
	return e
}

// cliDeadline is the total deadline of one command: cli_timeout, else 15 minutes.
func cliDeadline(cfg config.Config) time.Duration {
	if cfg.CLITimeout > 0 {
		return cfg.CLITimeout
	}
	return config.DefaultCLITimeout
}
