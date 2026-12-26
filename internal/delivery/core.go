package delivery

import "context"

// Delivered is a message as delivered, which can be acknowledged and the acknowledgement confirmed by the server.
type Delivered interface {
	DoubleAck(context.Context) error
}

// Core is what delivery asks of the core about mail it does not keep, and to confirm mail it has handed over.
type Core interface {
	// Refuse says that message seq from sender is refused for reason. The core logs it, and records it unless the
	// program keeps no files. On an error the message must be left unacknowledged.
	Refuse(seq uint64, sender, reason string) error
	// Drop says that message seq from sender is to be acknowledged without being shown, for reason. It is logged,
	// recorded and may fail as for Refuse.
	Drop(seq uint64, sender, reason string) error
	// Confirm acknowledges m and waits for the server to confirm it. It fails, leaving m unacknowledged, unless the
	// endpoint holds its name.
	Confirm(ctx context.Context, m Delivered) error
}
