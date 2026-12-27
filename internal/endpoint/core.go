package endpoint

import (
	"context"
	"fmt"
	"log"
	"maps"
	"time"

	"github.com/bogworks/mash/internal/delivery"
)

var _ delivery.Core = (*Endpoint)(nil)

// Refuse records that message seq from sender is refused (not with NoRecords) and writes it to the log. An error means
// the refusal is not recorded.
func (e *Endpoint) Refuse(seq uint64, sender, reason string) error {
	var err error
	if !e.noRecords {
		_, err = e.recordRefusal(seq)
	}
	e.logUnshown("refused", "refusal", seq, sender, reason, err)
	return err
}

// Drop records that message seq from sender is acknowledged without being shown (not with NoRecords) and writes it to
// the log. An error means the drop is not recorded.
func (e *Endpoint) Drop(seq uint64, sender, reason string) error {
	var err error
	if !e.noRecords {
		err = e.recordDropped(seq)
	}
	e.logUnshown("dropped", "drop", seq, sender, reason, err)
	return err
}

// routine is where a report about something that worked goes: routineLog, or log without one.
func (e *Endpoint) routine() *log.Logger {
	if e.routineLog != nil {
		return e.routineLog
	}
	return e.log
}

// logUnshown writes the one log line of a message that is not shown. sender is what the message claims.
func (e *Endpoint) logUnshown(done, record string, seq uint64, sender, reason string, err error) {
	line := fmt.Sprintf("%s message %d from %s: %s", done, seq, refusedSender(sender), oneLine(reason))
	if err != nil {
		line += fmt.Sprintf("; the %s could not be recorded: %v", record, err)
	}
	e.log.Print(line)
}

// Confirm acknowledges m once the lease is confirmed held. An endpoint that never took its name confirms nothing: the
// lease check of the commands' own acknowledgements lets such an endpoint through, so it is not enough here.
// Giving the lease up waits for a Confirm in progress (awaitConfirms).
func (e *Endpoint) Confirm(ctx context.Context, m delivery.Delivered) error {
	kv, held, _ := e.heldLease() // the lease this call may acknowledge for, and no later one
	if kv == nil || held == nil {
		return fmt.Errorf("mash: %s does not hold its name; the message is not acknowledged", e.Display())
	}
	// Listed before the check: a Confirm that passes it is one stopLease sees, or one that sees the lease given up.
	done := make(chan struct{})
	e.confirmMu.Lock()
	if e.confirms == nil {
		e.confirms = map[chan struct{}]context.Context{}
	}
	e.confirms[done] = ctx
	e.confirmMu.Unlock()
	defer func() {
		e.confirmMu.Lock()
		delete(e.confirms, done)
		e.confirmMu.Unlock()
		close(done)
	}()
	stillHeld := func() bool {
		kv, done, _ := e.heldLease()
		return kv != nil && done == held && !e.givenUpLease(done)
	}
	// Asked again after mayAck: its read of the lease can outlast the wait of the one giving the lease up.
	if !stillHeld() || !e.mayAck(delivery.Pending{}) || !stillHeld() {
		return fmt.Errorf("mash: %s's name is not confirmed held; the message is not acknowledged", e.Display())
	}
	return m.DoubleAck(ctx)
}

// awaitConfirms waits for the Confirms in progress, each until it returns or its context ends, and ackTimeout in all.
func (e *Endpoint) awaitConfirms() {
	e.confirmMu.Lock()
	waiting := maps.Clone(e.confirms)
	e.confirmMu.Unlock()
	if len(waiting) == 0 {
		return
	}
	limit := time.After(ackTimeout)
	for done, ctx := range waiting {
		select {
		case <-done:
		case <-ctx.Done():
		case <-limit:
			return
		}
	}
}

// givenUpLease reports whether stopLease has given up the lease whose channel is lease.
func (e *Endpoint) givenUpLease(lease chan struct{}) bool {
	done := e.givenUp.Load()
	return done != nil && *done == lease
}
