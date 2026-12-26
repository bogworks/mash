package mash

import (
	"cmp"
	"context"
	"errors"
	"fmt"

	"github.com/nats-io/nats.go"

	"github.com/bogworks/mash/internal/endpoint"
	"github.com/bogworks/mash/internal/kind"
	"github.com/bogworks/mash/internal/natsauth"
)

var errClosed = errors.New("mash: this Endpoint is closed; Open a new one")

func (e *Endpoint) send(ctx context.Context, to, text string, o SendOptions) (n uint64, err error) {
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
	// A send that Close cut short says so. An UncertainError is neither of the two and stays: the mail may be stored.
	defer func() {
		if e.closed.Load() && (errors.Is(err, ErrUnreachable) || errors.Is(err, ErrCredentials)) {
			err = errClosed
		}
	}()
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, e.callTimeout)
		defer cancel()
	}
	// While the connection is down nothing can be sent. The core is not asked: it could wait for the NATS client.
	if e.ep.Down() {
		if err := e.ep.CheckRecipient(to); err != nil {
			return 0, apiErr(err)
		}
		return 0, downError(e.ep.Disconnected())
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

// downError is why nothing is sent while the connection is down.
func downError(why error) error {
	if why != nil && refusesCredentials(why) {
		return apiErr(why)
	}
	why = cmp.Or(why, nats.ErrDisconnected)
	return &apiError{text: "mash: " + cannotReach + ": " + said(why), kind: ErrUnreachable, cause: why}
}

// refusesCredentials is a reason that the credentials, or their file, are at fault.
func refusesCredentials(err error) bool {
	var file *natsauth.CredsFileError
	return endpoint.IsAuthFailure(err) || errors.Is(err, natsauth.ErrOtherUser) ||
		errors.Is(err, natsauth.ErrNotJWTCreds) || errors.As(err, &file)
}

// sendError is apiErr, and ErrCredentials for a send that found no server because the server refuses the credentials
// or the credentials file cannot be used or has another key.
func (e *Endpoint) sendError(err error) error {
	out := apiErr(err)
	if !errors.Is(out, ErrUnreachable) {
		return out
	}
	down := e.ep.Disconnected()
	if down != nil && refusesCredentials(down) {
		return apiErr(down)
	}
	return out
}

// downDuring is the error of a call that failed with err while the connection was down.
func (e *Endpoint) downDuring(err error) error {
	if down := e.ep.Disconnected(); down != nil && refusesCredentials(down) {
		return apiErr(down)
	}
	return downError(err)
}
