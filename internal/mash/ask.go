package mash

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	agents "github.com/bogworks/synadia-agents.go"
	"github.com/nats-io/nats.go"

	"github.com/bogworks/mash/internal/config"
	"github.com/bogworks/mash/internal/echo"
	"github.com/bogworks/mash/internal/endpoint"
	"github.com/bogworks/mash/internal/sap"
)

// mayHaveIt ends the text of an Ask that failed after the prompt was published.
const mayHaveIt = "; the other side may have got the prompt"

// lostError is a discovery whose answers were lost with the connection; why says why it was not asked again.
type lostError struct {
	why string
	err error
}

func (e *lostError) Error() string { return e.err.Error() }
func (e *lostError) Unwrap() error { return e.err }

// cutError is a published prompt during which the connection was lost, or, with unsure, may have been: the client did
// not say. err is what Prompt returned, nil included.
type cutError struct {
	err    error
	unsure bool
}

func (e *cutError) Error() string {
	if e.unsure {
		return "the connection may have been lost during the prompt"
	}
	return "the connection was lost during the prompt"
}

func (e *cutError) Unwrap() error { return e.err }

// unreadError is a directory record of the recipient that could not be read: nothing was published.
type unreadError struct{ err error }

func (e *unreadError) Error() string { return e.err.Error() }
func (e *unreadError) Unwrap() error { return e.err }

// checkTo refuses a to that is not an endpoint address. The core words this for the mash command; here it names the
// argument.
func checkTo(to string) error {
	if _, err := sap.AddressFromFlat(sap.KeyOf(to)); err != nil {
		return fmt.Errorf("mash: the argument to (%s) is not an endpoint address: write owner.group.name", echo.Quote(to))
	}
	return nil
}

func (e *Endpoint) ask(ctx context.Context, to, text string) (string, error) {
	if e.closed.Load() {
		return "", errClosed
	}
	if err := checkTo(to); err != nil {
		return "", err
	}
	if text == "" {
		return "", errors.New("mash: the argument text is empty")
	}
	// Before anything that needs the server: the refusal stays the same while the connection is down.
	if err := e.ep.CheckPrompt(to); err != nil {
		return "", apiErr(err)
	}
	payload, err := promptPayload(text)
	if err != nil {
		return "", err
	}
	var answer partial
	err = e.prompt(ctx, sap.KeyOf(to), payload, &answer)
	if err != nil {
		err = e.askError(ctx, sap.Display(sap.KeyOf(to)), err)
	}
	return answer.take(), err
}

// promptPayload is what Ask publishes for text. A receiver reads a text that starts with '{', after white space, as
// SAP's envelope (SAP section 5.3), so such a text goes inside one. The limit counts what is published.
func promptPayload(text string) (string, error) {
	payload, wrapped := text, ""
	if strings.HasPrefix(strings.TrimLeft(text, "\t\n\r "), "{") {
		b, err := agents.Envelope{Prompt: text}.Encode()
		if err != nil {
			return "", fmt.Errorf("mash: the argument text: %w", err)
		}
		payload, wrapped = string(b), " as it is sent (a text that starts with { goes inside SAP's JSON envelope)"
	}
	if len(payload) > endpoint.MaxPromptBytes {
		return "", &apiError{text: fmt.Sprintf("mash: the text is too long: it is %d bytes%s and a live prompt is at "+
			"most %d; send it as mail (Send)", len(payload), wrapped, endpoint.MaxPromptBytes), kind: ErrTooLarge,
			cause: errors.New("prompt too large")}
	}
	return payload, nil
}

func (e *Endpoint) prompt(ctx context.Context, key, text string, answer *partial) error {
	// The record is read first: an address that is not there is not waited for, and one whose key was replaced since
	// this Endpoint last read it is judged by the new one. When the read fails, nothing is sent: the record held may name
	// a former key.
	read, cancel := ctx, context.CancelFunc(func() {})
	if _, ok := ctx.Deadline(); !ok {
		read, cancel = context.WithTimeout(ctx, e.callTimeout)
	}
	err, ok := beside(read, func() error { return e.ep.ReloadRecipient(read, key) })
	if !ok {
		err = read.Err()
	}
	cancel()
	var unknown *endpoint.NoEndpointError
	if errors.As(err, &unknown) {
		return err
	}
	if err != nil {
		if end := ctx.Err(); end != nil && !errors.Is(err, end) {
			err = fmt.Errorf("%w: %w", err, end)
		}
		return &unreadError{err}
	}
	type found struct {
		subject string
		lost    string
		err     error
	}
	r, ok := beside(ctx, func() found {
		var subject string
		lost, err := e.askAnew(ctx, func() (bool, error) {
			var err error
			subject, err = e.ep.DiscoverRecipient(ctx, key)
			var offline *endpoint.NotOnlineError
			return !errors.As(err, &offline), err // an answer that came is good whatever the connection did
		})
		return found{subject, lost, err}
	})
	if !ok {
		return &endpoint.PromptUnsentError{Err: ctx.Err()}
	}
	if r.lost != "" && !errors.Is(ctx.Err(), context.Canceled) {
		return &lostError{r.lost, r.err}
	}
	if r.err != nil {
		return r.err
	}
	ended := ctx.Err()
	type prompted struct {
		was uint64
		err error
	}
	_, before := e.ep.ConnState()
	// The client is asked, as the count of ConnState can lag behind: its callbacks may be held up in a log line.
	p, ok := beside(ctx, func() prompted {
		_, was := e.ep.ClientState()
		return prompted{was, e.ep.Prompt(ctx, r.subject, text, answer)}
	})
	err = p.err
	var cut, unsure bool
	switch {
	case !ok && ended != nil:
		return &endpoint.PromptUnsentError{Err: ended}
	case !ok:
		// Whether the prompt was published is not known.
		err = &endpoint.PromptSilentError{Err: ctx.Err(), Ctx: ctx.Err()}
		down, after := e.ep.ConnState()
		cut = down || after != before
	default:
		cut, unsure = e.cutSince(ctx, p.was, err)
		if unsure { // the callbacks may still have told of a loss
			down, after := e.ep.ConnState()
			unsure = !down && after == before
		}
	}
	// Prompt returns nil or a PromptSilentError once it has published. Pieces of the answer may have gone with a lost
	// connection, also when Prompt saw the end. No second prompt. A whole answer after whose last piece the connection
	// was made anew at once cannot be told apart from one with a piece missing, and neither can one after which the
	// client does not say. The client also counts a new connection before the server has accepted it, so a whole answer
	// followed by a loss and a refused attempt looks cut too. With no new connection counted, an end that Prompt saw means
	// every piece came, although the connection may be down by now.
	var silent *endpoint.PromptSilentError
	if cut && (err == nil || errors.As(err, &silent)) {
		return &cutError{err, unsure}
	}
	return err
}

// askedAfterWait is how long the NATS client has to say, after a prompt, whether the connection was lost during it.
const askedAfterWait = 2 * time.Second

// cutSince is whether the connection was lost during a prompt that ended with err; was is the count of ClientState from
// before it, and unsure that the client did not say, so that it only counts as lost. The client is asked apart from the
// prompt, and not for long: it holds its lock while it dials, and what Prompt returned must not be lost with that wait.
// When it does not answer, the prompt counts as cut: the count of ConnState can lag behind, so an unchanged one does
// not show that the connection held.
func (e *Endpoint) cutSince(ctx context.Context, was uint64, err error) (cut, unsure bool) {
	ctx, cancel := context.WithTimeout(ctx, askedAfterWait)
	defer cancel()
	type state struct {
		up  bool
		now uint64
	}
	s, ok := beside(ctx, func() state {
		if e.beforeAskedAfter != nil {
			e.beforeAskedAfter()
		}
		up, now := e.ep.ClientState()
		return state{up, now}
	})
	// No answer, or the connection was made anew, or it is down and the prompt failed.
	return !ok || s.now != was || !s.up && err != nil, !ok
}

// askError is err, from the core's discovery or prompt of to, as Ask returns it.
func (e *Endpoint) askError(ctx context.Context, to string, err error) error {
	var silent *endpoint.PromptSilentError
	var refused *endpoint.PromptRefusedError
	var offline *endpoint.NotOnlineError
	var unread *unreadError
	var unsent *endpoint.PromptUnsentError
	var lost *lostError
	var cut *cutError
	sent := ""
	errors.As(err, &offline)
	errors.As(err, &cut) // by itself: a cutError may wrap a PromptSilentError, and both are looked for
	if errors.As(err, &silent) || cut != nil {
		sent = mayHaveIt
	}
	switch {
	case e.closed.Load():
		return fmt.Errorf("%w%s", errClosed, sent)
	case errors.As(err, &refused):
		var kind error
		if refused.Code == endpoint.PromptTooLargeCode {
			kind = ErrTooLarge
		}
		return &apiError{text: "mash: " + to + " refused the prompt: " + config.Clean(refused.Code) + " " +
			config.Clean(refused.Desc), kind: kind, cause: err}
	case cut != nil:
		missing := "; part of the answer may be missing" + sent
		cause := errors.Join(err, ctx.Err(), nats.ErrDisconnected)
		if why := e.ep.Disconnected(); why != nil && saysWhatToDo(why) {
			out := apiErr(why)
			if a, ok := out.(*apiError); ok {
				a.text, a.cause = a.text+missing, errors.Join(a.cause, cause)
			}
			return out
		}
		text := "mash: " + cannotReach + ": the connection was lost while Ask waited for the answer of " + to
		if cut.unsure {
			text = "mash: the connection may have been lost while Ask waited for the answer of " + to +
				": the NATS client did not say"
		}
		return &apiError{text: text + missing, kind: ErrUnreachable, cause: cause}
	case e.ep.Down():
		out := e.downDuring(err)
		if a, ok := out.(*apiError); ok {
			a.text += sent
		}
		return out
	case errors.As(err, &lost):
		return &apiError{text: "mash: " + cannotReach + ": the connection was lost while Ask looked for " + to +
			", and " + lost.why, kind: ErrUnreachable,
			cause: errors.Join(err, ctx.Err(), nats.ErrDisconnected)}
	case ctx.Err() != nil && (silent != nil || offline != nil || errors.As(err, &unread) || errors.As(err, &unsent)):
		what := "the context ended while Ask looked for " + to
		switch {
		case silent != nil:
			what = "the context ended before the whole answer came from " + to
		case unsent != nil:
			what = "the context ended before Ask sent the prompt to " + to
		}
		return &apiError{text: "mash: " + what + sent + ": " + ctx.Err().Error(), cause: err}
	// As Who says it. Before the next case: a read that nothing answered does not show that to is offline.
	case errors.As(err, &unread):
		return apiErr(fmt.Errorf("mash: reading the directory: %w", err))
	case offline != nil, errors.Is(err, nats.ErrNoResponders):
		return &apiError{text: "mash: " + to + " is not online: it may be offline, or run a program that takes no " +
			"prompts; mail works either way (Send)", kind: ErrNotOnline, cause: err}
	case silent != nil && errors.Is(err, nats.ErrTimeout):
		return &apiError{text: "mash: no more came from " + to + " for 60 seconds" + sent, cause: err}
	case errors.Is(err, nats.ErrMaxPayload):
		return &apiError{text: "mash: the text is too long for this server; send it as mail (Send)",
			kind: ErrTooLarge, cause: err}
	}
	out := apiErr(err)
	if a, ok := out.(*apiError); ok {
		a.text += sent
	}
	return out
}
