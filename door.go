package mash

import (
	"context"
	"errors"

	"github.com/bogworks/mash/internal/endpoint"
	"github.com/bogworks/mash/internal/mashdoor"
)

var _ mashdoor.Endpoint = (*Endpoint)(nil)

// errThroughDoor is what a handle that was opened through the door answers to the calls that hold or receive.
var errThroughDoor = errors.New("mash: this Endpoint was opened by a mash command, which holds and receives " +
	"through the core")

func init() {
	mashdoor.Open = openDoor
	mashdoor.Of = func(h mashdoor.Endpoint) mashdoor.Core { return core{h.(*Endpoint).ep} }
}

// core is what Of hands out: the methods of mashdoor.Core, and no way by type assertion to the others of the core's type.
type core struct{ mashdoor.Core }

// openDoor opens for a command: the configuration and the options go to the core as they are (ADR 0308).
func openDoor(ctx context.Context, s mashdoor.Spec) (mashdoor.Endpoint, error) {
	var ep *endpoint.Endpoint
	var err error
	if s.TakeName {
		ep, err = endpoint.OpenSessionWith(ctx, s.Config, s.Session, s.Options)
	} else {
		ep, err = endpoint.OpenClientWith(ctx, s.Config, s.Options)
	}
	if err != nil {
		return nil, err // not a typed nil *Endpoint
	}
	e := wrap(ep, s.Config)
	e.door = true
	return e, nil
}
