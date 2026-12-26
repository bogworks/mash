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
	// Made here, so that a Send that gives up the wait can name it.
	key := o.Key
	if key == "" {
		if key, err = endpoint.NewSendKey(); err != nil {
			return 0, apiErr(err)
		}
	}
	ended := ctx.Err()
	type sent struct {
		n   uint64
		err error
	}
	r, ok := beside(ctx, func() sent {
		// The core publishes nothing once ctx has ended. A publish that had passed that check and then waited for the
		// client can still go out, if the client gets a connection again.
		r, err := e.ep.SendDetailed(ctx, to, text, endpoint.SendOptions{InReplyTo: o.InReplyTo, Via: o.Forwards,
			Urgent: o.Urgent, Kind: kind.Kind(o.Kind), ID: key})
		if err != nil {
			err = e.orGone(ctx, to, err)
		}
		return sent{r.Seq, err}
	})
	switch {
	case !ok && ended != nil:
		return 0, apiErr(ended)
	case !ok:
		return 0, &UncertainError{Key: key, Err: ctx.Err()}
	case r.err != nil:
		return 0, e.sendError(r.err)
	}
	return r.n, nil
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
	if why != nil && saysWhatToDo(why) {
		return apiErr(why)
	}
	why = cmp.Or(why, nats.ErrDisconnected)
	return &apiError{text: "mash: " + cannotReach + ": " + said(why), kind: ErrUnreachable, cause: why}
}

// saysWhatToDo is a reason for a lost connection that names its own remedy: the credentials, their file or TLS is at
// fault.
func saysWhatToDo(err error) bool {
	var file *natsauth.CredsFileError
	return endpoint.IsAuthFailure(err) || endpoint.TLSFailure(err) != nil || errors.Is(err, natsauth.ErrOtherUser) ||
		errors.Is(err, natsauth.ErrNotJWTCreds) || errors.As(err, &file)
}

// sendError is apiErr, and what Open says for a send that found no server because the server refuses the credentials,
// the credentials file cannot be used or has another key, or TLS fails.
func (e *Endpoint) sendError(err error) error {
	out := apiErr(err)
	if !errors.Is(out, ErrUnreachable) {
		return out
	}
	down := e.ep.Disconnected()
	if down != nil && saysWhatToDo(down) {
		return apiErr(down)
	}
	return out
}

// downDuring is the error of a call that failed with err while the connection was down.
func (e *Endpoint) downDuring(err error) error {
	if down := e.ep.Disconnected(); down != nil && saysWhatToDo(down) {
		return apiErr(down)
	}
	return downError(err)
}
