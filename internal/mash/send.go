package mash

import (
	"context"
	"errors"
	"fmt"

	"github.com/bogworks/mash/internal/endpoint"
	"github.com/bogworks/mash/internal/kind"
)

var errClosed = errors.New("mash: this Endpoint is closed; Open a new one")

func (e *Endpoint) send(ctx context.Context, to, text string, o SendOptions) (uint64, error) {
	if e.closed.Load() {
		return 0, errClosed
	}
	if err := checkTo(to); err != nil {
		return 0, err
	}
	// The core words these for the mash command; here they name the argument or the field.
	if o.Key != "" && endpoint.ValidateSendID(o.Key) != nil {
		return 0, fmt.Errorf("mash: SendOptions.Key: use 1 to %d printable ASCII characters without spaces",
			endpoint.MaxSendIDLen)
	}
	if _, err := kind.Parse(string(o.Kind)); err != nil {
		return 0, fmt.Errorf("mash: SendOptions.Kind: %w", err)
	}
	if text == "" {
		return 0, errors.New("mash: the argument text is empty")
	}
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, e.callTimeout)
		defer cancel()
	}
	r, err := e.ep.SendDetailed(ctx, to, text, endpoint.SendOptions{InReplyTo: o.InReplyTo, Via: o.Forwards,
		Urgent: o.Urgent, Kind: kind.Kind(o.Kind), ID: o.Key})
	if err != nil {
		return 0, e.sendError(e.orGone(ctx, to, err))
	}
	return r.Seq, nil
}

// orGone is err, or a *endpoint.NoEndpointError when a mailbox that took nothing is that of an endpoint removed since the
// directory was last read. It reads the record again, and publishes nothing.
func (e *Endpoint) orGone(ctx context.Context, to string, err error) error {
	var suspended *endpoint.RecipientSuspendedError
	var gone *endpoint.NoEndpointError
	if errors.As(err, &suspended) {
		if read := e.ep.ReloadRecipient(ctx, to); errors.As(read, &gone) {
			return read
		}
	}
	return err
}

// sendError is apiErr, and ErrCredentials for a send that found no server because the server refuses the credentials.
func (e *Endpoint) sendError(err error) error {
	out := apiErr(err)
	if errors.Is(out, ErrUnreachable) {
		if refused := e.refusedCredentials(); refused != nil {
			return refused
		}
	}
	return out
}

// refusedCredentials is ErrCredentials when the connection is down because the server refuses them, else nil.
func (e *Endpoint) refusedCredentials() error {
	if down := e.ep.Disconnected(); down != nil && endpoint.IsAuthFailure(down) {
		return apiErr(down)
	}
	return nil
}

// downError is the error of a call that failed with err while the connection was down.
func (e *Endpoint) downError(err error) error {
	if refused := e.refusedCredentials(); refused != nil {
		return refused
	}
	return &apiError{text: "mash: " + cannotReach + ": " + said(err), kind: ErrUnreachable, cause: err}
}
