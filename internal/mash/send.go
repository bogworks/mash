package mash

import (
	"context"
	"errors"
	"fmt"

	"github.com/bogworks/mash/internal/echo"
	"github.com/bogworks/mash/internal/endpoint"
	"github.com/bogworks/mash/internal/kind"
	"github.com/bogworks/mash/internal/natsauth"
	"github.com/bogworks/mash/internal/sap"
)

var errClosed = errors.New("mash: this Endpoint is closed; Open a new one")

func (e *Endpoint) send(ctx context.Context, to, text string, o SendOptions) (uint64, error) {
	if e.closed.Load() {
		return 0, errClosed
	}
	// The core words these for the mash command; here they name the argument or the field.
	if _, err := sap.AddressFromFlat(sap.KeyOf(to)); err != nil {
		return 0, fmt.Errorf("mash: the argument to (%s) is not an endpoint address: write owner.group.name",
			echo.Quote(to))
	}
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
	// Not sent at all: a publish would wait for a connection that cannot come back while the file has another key, and
	// the mail would be uncertain for no reason.
	if down := e.ep.Disconnected(); errors.Is(down, natsauth.ErrOtherUser) {
		return 0, apiErr(down)
	}
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, e.callTimeout)
		defer cancel()
	}
	r, err := e.ep.SendDetailed(ctx, to, text, endpoint.SendOptions{InReplyTo: o.InReplyTo, Via: o.Forwards,
		Urgent: o.Urgent, Kind: kind.Kind(o.Kind), ID: o.Key})
	if err != nil {
		return 0, e.sendError(err)
	}
	return r.Seq, nil
}

// sendError is apiErr, and ErrCredentials for a send that found no server because the server refuses the credentials
// or the credentials file has another key.
func (e *Endpoint) sendError(err error) error {
	out := apiErr(err)
	if !errors.Is(out, ErrUnreachable) {
		return out
	}
	down := e.ep.Disconnected()
	if down != nil && (endpoint.IsAuthFailure(down) || errors.Is(down, natsauth.ErrOtherUser)) {
		return apiErr(down)
	}
	return out
}
