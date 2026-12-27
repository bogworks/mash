package delivery

import (
	"context"
	"time"
)

// Handle settles one message the server delivered and that is not yet acknowledged: what holding, settling and waking
// do to it, and no more. What they read of the message is taken from it when it arrives (see WireSize).
type Handle interface {
	// Ack acknowledges without waiting for the server.
	Ack() error
	// DoubleAck acknowledges and waits for the server to confirm it.
	DoubleAck(context.Context) error
	// Nak asks for redelivery at once.
	Nak() error
	// NakWithDelay asks for redelivery after delay.
	NakWithDelay(delay time.Duration) error
	// InProgress restarts the wait before the server redelivers.
	InProgress() error
}

// WireSize is what a message's subject and headers count in the inbox stream, about: the body comes on top.
func WireSize(subject string, headers map[string][]string) int {
	n := len(subject)
	for k, vs := range headers {
		for _, v := range vs {
			n += len(k) + len(v) + 4 // "k: v\r\n"
		}
	}
	return n
}
