package mash

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/nats-io/nats.go"

	"github.com/bogworks/mash/internal/config"
	"github.com/bogworks/mash/internal/echo"
	"github.com/bogworks/mash/internal/endpoint"
	"github.com/bogworks/mash/internal/sap"
)

// mayHaveIt ends the text of an Ask that failed after the prompt was published.
const mayHaveIt = "; the other side may have got the prompt"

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
	if len(text) > endpoint.MaxPromptBytes {
		return "", &apiError{text: fmt.Sprintf("mash: the text is too long: it is %d bytes and a live prompt is at most "+
			"%d; send it as mail (Send)", len(text), endpoint.MaxPromptBytes), kind: ErrTooLarge,
			cause: errors.New("prompt too large")}
	}
	var answer strings.Builder
	err := e.prompt(ctx, sap.KeyOf(to), text, &answer)
	if err != nil {
		err = e.askError(ctx, sap.Display(sap.KeyOf(to)), err)
	}
	return answer.String(), err
}

func (e *Endpoint) prompt(ctx context.Context, key, text string, answer *strings.Builder) error {
	// The record is read first: an address that is not there is not waited for, and one whose key was replaced since
	// this Endpoint last read it is judged by the new one. When the read fails, nothing is sent: the record held may name
	// a former key.
	read, cancel := ctx, context.CancelFunc(func() {})
	if _, ok := ctx.Deadline(); !ok {
		read, cancel = context.WithTimeout(ctx, e.callTimeout)
	}
	err := e.ep.ReloadRecipient(read, key)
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
	subject, err := e.ep.DiscoverRecipient(ctx, key)
	if err != nil {
		return err
	}
	return e.ep.Prompt(ctx, subject, text, answer)
}

// askError is err, from the core's discovery or prompt of to, as Ask returns it.
func (e *Endpoint) askError(ctx context.Context, to string, err error) error {
	var silent *endpoint.PromptSilentError
	var refused *endpoint.PromptRefusedError
	var offline *endpoint.NotOnlineError
	var unread *unreadError
	var unsent *endpoint.PromptUnsentError
	sent := ""
	errors.As(err, &offline)
	if errors.As(err, &silent) {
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
	case !e.ep.Conn().IsConnected():
		out := e.downError(err)
		if a, ok := out.(*apiError); ok {
			a.text += sent
		}
		return out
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
