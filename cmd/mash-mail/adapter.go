package main

// This file is the only one that touches mash: it opens the endpoint as
// `mash serve` does, and makes it a mailmode.Mailbox.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/bogworks/mash/internal/cliframe"
	"github.com/bogworks/mash/internal/cmdcore"
	"github.com/bogworks/mash/internal/cmdcore/cmds"
	"github.com/bogworks/mash/internal/config"
	"github.com/bogworks/mash/internal/endpoint"
	"github.com/bogworks/mash/internal/kind"
	"github.com/bogworks/mash/internal/mailmode"
	_ "github.com/bogworks/mash/internal/mash" // fills mashdoor
	"github.com/bogworks/mash/internal/mashdoor"
	"github.com/bogworks/mash/internal/render"
	"github.com/bogworks/mash/internal/sap"
)

// holdWait is how long deliver waits for the person to take a batch. The
// consumer's ack wait is 30 s and nothing extends it on this path, so a batch
// held longer would be redelivered while still shown; after holdWait it is
// withdrawn and mash offers it again.
const holdWait = 20 * time.Second

// Batch states: offered and not yet taken, taken by the loop, withdrawn.
const (
	pending int32 = iota
	taken
	withdrawn
)

// listLimit is how many headers a first listing shows.
const listLimit = 20

// lookup is the environment as mash-mail reads it. MASH_LAUNCH_TOKEN names the
// launch of an agent; this is not one.
func lookup(k string) (string, bool) {
	if k == "MASH_LAUNCH_TOKEN" {
		return "", false
	}
	return os.LookupEnv(k)
}

// warnSkipEncryption says on stderr when encryption is switched off. main calls
// it first, so it is said once per run, whatever the arguments.
func warnSkipEncryption(stderr io.Writer) { config.WarnSkipEncryption(lookup, stderr) }

// openMailbox loads the configuration the way mash does, takes the endpoint's
// lease and returns it as a mailbox. When it
// cannot, it says why on stderr and the second result is the exit status.
func openMailbox(ctx context.Context, stderr io.Writer) (mailmode.Mailbox, int) {
	env := os.Getenv
	home := config.HomeDir(env)
	if se := config.CheckSkipEncryption(lookup, home); se != nil {
		return fail(stderr, se.Msg())
	}
	cfg, err := config.Load(lookup, home)
	var several *config.SeveralEndpointsError
	switch {
	case errors.As(err, &several):
		e := cmdcore.NoEndpoint(cmdcore.SeveralInstalled, "inbox", several.Addresses)
		return failHint(stderr, e.Msg, "set MASH_ENDPOINT=<address> and run mash-mail again")
	case err != nil:
		return fail(stderr, strings.TrimPrefix(err.Error(), "mash: "))
	case cfg.Inert():
		return failCmd(stderr, cmdcore.NoEndpoint(cmdcore.NoneInstalled, "inbox", nil))
	}
	if _, err := endpoint.EndpointTLS(cfg); err != nil {
		return fail(stderr, strings.TrimPrefix(err.Error(), "mash: "))
	}
	openCtx, cancel := context.WithTimeout(ctx, cfg.OpenTimeout)
	// This program is never a session's own newer serve: it opens with no session
	// identity, so a name that is held is always refused, never taken over.
	reports, plainReports := loggers(cfg)
	h, err := mashdoor.Open(openCtx, mashdoor.Spec{Config: cfg, TakeName: true,
		Options: endpoint.ClientOptions{Log: reports, PlainLog: plainReports}})
	cancel()
	if err != nil {
		var held *endpoint.LeaseHeldError
		var cm *endpoint.CredsMissingError
		switch {
		case errors.As(err, &held):
			return fail(stderr, fmt.Sprintf("%s is in use by another session (host %s, pid %s)", cfg.DisplayName(), held.Host, held.PID))
		case errors.As(err, &cm):
			return failCmd(stderr, cmdcore.NoCredentials(cfg.DisplayName(), config.TildeIn(cm.Path, cfg.Home)))
		case endpoint.IsAuthFailure(err):
			return failCmd(stderr, cmdcore.NotSignedIn(cfg.DisplayName()))
		case down(err):
			return failCmd(stderr, cmdcore.ServerNotAnswering(config.ShownURL(cfg.URL)))
		}
		return fail(stderr, strings.TrimPrefix(err.Error(), "mash: "))
	}
	return newBox(ctx, h, cfg.Owner), 0
}

// loggers are the loggers the endpoint is opened with. The core prints nothing by itself: its reports go to standard
// error, with these prefixes.
func loggers(cfg config.Config) (reports, plainReports *log.Logger) {
	return log.New(os.Stderr, "mash["+cfg.DisplayName()+"]: ", 0), log.New(os.Stderr, "mash: ", 0)
}

func fail(stderr io.Writer, msg string) (mailmode.Mailbox, int) { return failHint(stderr, msg, "") }

// failCmd is fail for one of mash's own errors: its message, and its hint on a
// line of its own.
func failCmd(stderr io.Writer, e *cliframe.Error) (mailmode.Mailbox, int) {
	return failHint(stderr, e.Msg, e.Hint)
}

func failHint(stderr io.Writer, msg, hint string) (mailmode.Mailbox, int) {
	fmt.Fprint(stderr, startupLines(msg, hint))
	return nil, 1
}

// startupLines is the failure text: "mash-mail: " and msg broken at 80 columns,
// then hint, if any, on a line of its own.
func startupLines(msg, hint string) string {
	var b strings.Builder
	text := "mash-mail: " + msg
	if hint != "" {
		text += "\n" + hint
	}
	for _, l := range mailmode.Wrap(text) {
		b.WriteString(l + "\n")
	}
	return b.String()
}

// down is whether err means the server could not be reached.
func down(err error) bool {
	var ne net.Error
	return errors.Is(err, context.DeadlineExceeded) || errors.Is(err, syscall.ECONNREFUSED) ||
		errors.Is(err, syscall.ECONNRESET) || errors.Is(err, io.EOF) || errors.As(err, &ne) ||
		strings.Contains(err.Error(), "no servers available") || strings.Contains(err.Error(), "timeout")
}

// box is an open endpoint as a mailbox.
type box struct {
	ep       mashdoor.Core
	read     func(context.Context, endpoint.MsgRef) (render.Mail, error)            // ep.ReadRef; a seam for tests
	inbox    func(context.Context, endpoint.InboxQuery) (endpoint.InboxRead, error) // ep.ReadInbox; the same
	lease    func(context.Context) (endpoint.LeaseInfo, bool)                       // ep.OwnLease; the same
	release  func()                                                                 // closes the handle; the same
	owner    string
	ctx      context.Context
	cancel   context.CancelFunc
	arrivals chan mailmode.Batch
	failed   chan error    // holds the reason Run ended with an error
	ran      chan struct{} // closed when Run has returned

	mu      sync.Mutex
	arrived map[int]bool // by number: true came through Run and is not yet displayed, false has been displayed
	closed  sync.Once
}

func newBox(parent context.Context, h mashdoor.Endpoint, owner string) *box {
	ep := mashdoor.Of(h)
	ctx, cancel := context.WithCancel(parent)
	b := &box{ep: ep, read: ep.ReadRef, inbox: ep.ReadInbox, lease: ep.OwnLease, release: func() { _ = h.Close() }, owner: owner, ctx: ctx, cancel: cancel, arrivals: make(chan mailmode.Batch), failed: make(chan error, 1),
		ran: make(chan struct{}), arrived: map[int]bool{}}
	go func() {
		defer close(b.ran)
		defer close(b.arrivals)
		if err := ep.Run(ctx, b.deliver); err != nil && ctx.Err() == nil {
			// Sent before arrivals closes, so the loop finds it there.
			b.failed <- errors.New("mail is no longer received (" + plain(err).Error() + ")")
		}
	}()
	return b
}

// closeWait is how long Close waits for Run before it gives the mailbox back all the same.
const closeWait = 3 * time.Second

// deliver is the endpoint's Deliverer. It returns only after the terminal write
// has been reported, so mash acks after display and a failed write is redelivered.
// A message the endpoint classified as deliverable but that is refused when read
// again (its sender's state changed in between) makes deliver return an error, so
// the batch is nak'd and nothing in it is acked: on redelivery the endpoint's own
// classifier refuses that message, records the refusal and acks it (ADR 0174: an
// unrecorded refusal is never acked), and List then shows it as a refused row.
// The rest of the batch is delivered then. A message that is gone is skipped.
func (b *box) deliver(_ string, meta map[string]string) error {
	var hs []mailmode.Header
	for _, f := range strings.Split(meta["seqs"], ",") {
		n, err := strconv.Atoi(f)
		if err != nil {
			continue
		}
		m, err := b.read(b.ctx, endpoint.MsgRef{Seq: uint64(n)})
		var nm *endpoint.NoMessageError
		switch {
		case errors.As(err, &nm):
			continue // gone: nothing to announce
		case err != nil:
			// Not announced, so not acked: it comes again. A refused re-read is one such error: the endpoint
			// has not recorded the refusal yet, and records it when the message comes again.
			return err
		}
		hs = append(hs, b.header(m, true))
	}
	if len(hs) == 0 {
		return nil
	}
	b.markNew(hs)
	// Marked again when the loop takes the batch: a message may be displayed while the batch waits.
	return offer(b.ctx, b.arrivals, hs, holdWait, func() { b.markNew(hs) })
}

// markNew marks as new each of hs that has not been displayed in this run. One that has stays unmarked however often
// it is delivered (#2730).
func (b *box) markNew(hs []mailmode.Header) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for i := range hs {
		n := hs[i].Number
		if _, known := b.arrived[n]; !known {
			b.arrived[n] = true
		}
		hs[i].New = b.arrived[n]
	}
}

// offer hands hs to the loop and waits for its terminal write to be reported.
// One wait covers the hand-over and the display. When it runs out and the loop
// has not taken the batch, the batch is withdrawn (a loop that still holds it
// drops it unseen) and the error makes mash nak it, so it comes again once the
// person is back at the prompt. A batch the loop took is waited for: it is
// being printed, and Done follows at once, unless the terminal blocks the
// write; the end of ctx ends that wait too. onTake is called when the loop
// takes the batch, before it reads the headers.
func offer(ctx context.Context, to chan<- mailmode.Batch, hs []mailmode.Header, wait time.Duration, onTake func()) error {
	done := make(chan error, 1)
	var state atomic.Int32
	batch := mailmode.Batch{Headers: hs, Done: func(err error) { done <- err },
		Take: func() bool {
			if !state.CompareAndSwap(pending, taken) {
				return false
			}
			onTake()
			return true
		}}
	withdraw := func() error {
		if state.CompareAndSwap(pending, withdrawn) {
			return errors.New("not shown within the wait: offered again later")
		}
		select {
		case err := <-done:
			return err
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	t := time.NewTimer(wait)
	defer t.Stop()
	select {
	case to <- batch:
	case <-t.C:
		return withdraw()
	case <-ctx.Done():
		state.Store(withdrawn)
		return ctx.Err()
	}
	select {
	case err := <-done:
		return err
	case <-t.C:
		return withdraw()
	case <-ctx.Done():
		state.Store(withdrawn)
		return ctx.Err()
	}
}

func (b *box) header(m render.Mail, isNew bool) mailmode.Header {
	h := mailmode.Header{Number: toInt(m.Seq), At: m.At}
	if m.Refused != "" { // no sender and no body: the class is the whole row, as mash inbox shows it
		h.From, h.Trust, h.Kind, h.Preview = "?", "refused", "-", m.Refused
		if m.Claimed != "" {
			h.From = "says: " + m.Claimed
		}
		h.New = isNew
		return h
	}
	h.From, h.Trust, h.Kind, h.Urgent = render.Sender(b.owner, m), string(m.Trust), m.Kind.String(), m.Urgent
	h.Preview = render.Preview(m.Body)
	h.New = isNew
	return h
}

// List is the headers above after, or the last listLimit. A message is new when
// mash has not told the session of it, or it came through Run in this run.
func (b *box) List(after int) ([]mailmode.Header, error) {
	q := endpoint.InboxQuery{After: uint64(max(after, 0)), Limit: listLimit}
	if after == mailmode.FromStart {
		q.After = 1 // from number 2 up; number 1 is looked at below
	}
	r, err := b.inbox(b.ctx, q)
	if err != nil {
		return nil, plain(err)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]mailmode.Header, 0, len(r.Mail))
	for _, m := range r.Mail {
		undelivered := r.State.Waiting > 0 && m.Seq > r.State.AckFloor
		out = append(out, b.header(m, b.isNew(toInt(m.Seq), undelivered)))
	}
	if after == mailmode.FromStart {
		// ReadInbox lists above a number, so number 1 is read on its own.
		if m, err := b.read(b.ctx, endpoint.MsgRef{Seq: 1}); err == nil {
			out = append([]mailmode.Header{b.header(m, b.isNew(1, r.State.Waiting > 0 && r.State.AckFloor < 1))}, out...)
		}
		if len(out) > listLimit {
			out = out[:listLimit]
		}
	}
	return out, nil
}

// isNew is the new mark of message n: what this run knows of it, else whether it is still undelivered. So a message
// displayed in this run stays unmarked though it is not yet acknowledged. b.mu is held.
func (b *box) isNew(n int, undelivered bool) bool {
	if isNew, known := b.arrived[n]; known {
		return isNew
	}
	return undelivered
}

// Read is one message in full.
func (b *box) Read(n int) (mailmode.Message, error) {
	m, err := b.read(b.ctx, endpoint.MsgRef{Seq: uint64(n)})
	var nm *endpoint.NoMessageError
	var rf *endpoint.RefusedMessageError
	switch {
	case errors.As(err, &nm):
		return mailmode.Message{}, fmt.Errorf("no message %d", n)
	case errors.As(err, &rf):
		return mailmode.Message{}, errors.New(cmdcore.RefusedFor(toInt(rf.Seq), rf.Class).Msg)
	case err != nil:
		return mailmode.Message{}, plain(err)
	}
	b.mu.Lock()
	isNew := b.arrived[n]
	b.mu.Unlock()
	msg := mailmode.Message{Header: b.header(m, isNew), ReplyTo: toInt(m.ReplyTo), Body: render.Plain(m.Body)}
	msg.Relay = relayDisplay(m.Via)
	// Reading is not displaying: a reply reads the message only for its sender.
	msg.Shown = func() { b.displayed(n) }
	return msg, nil
}

// displayed takes the new mark off message n: once it has been shown, neither a later list nor a
// later delivery marks it N (#2528, #2730).
func (b *box) displayed(n int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.arrived[n] = false
}

// toInt is a sequence number as an int, held at the largest int when it does not fit.
func toInt(u uint64) int {
	if u > math.MaxInt {
		return math.MaxInt
	}
	return int(u)
}

// relayDisplay is a relayed message's "origin #number" with the origin in its
// dotted form, as mash read shows it.
func relayDisplay(via string) string {
	if origin, n, ok := strings.Cut(via, " #"); ok {
		return sap.Display(origin) + " #" + n
	}
	return via
}

// Send mails text as the endpoint does for `mash send`: the same kind check,
// the same retagging of a short reply to a question, the same receipt.
func (b *box) Send(to, text, kindName string, replyTo int) (mailmode.Receipt, error) {
	// A lease another process holds is not ours, though the name is the same.
	if l, ok := b.lease(b.ctx); !ok || !l.Ours {
		return mailmode.Receipt{}, &mailmode.GoneError{Reason: "this endpoint's lease is no longer held"}
	}
	k, err := kind.Parse(kindName)
	if err != nil {
		return mailmode.Receipt{}, err
	}
	k, retagged := kind.Tag(k, uint64(replyTo), text)
	res, err := b.ep.SendDetailed(b.ctx, to, text, endpoint.SendOptions{InReplyTo: uint64(replyTo), Kind: k})
	if err != nil {
		var ne *endpoint.NoEndpointError
		var rs *endpoint.RecipientSuspendedError
		switch {
		case errors.As(err, &ne):
			return mailmode.Receipt{}, errors.New(cmdcore.NoSuchEndpoint(to).Msg)
		case errors.As(err, &rs):
			return mailmode.Receipt{}, errors.New(cmdcore.RecipientSuspended(to).Msg)
		}
		return mailmode.Receipt{}, plain(err)
	}
	r := cmds.SendResult{To: to, Number: toInt(res.Seq), Kind: k.String(), Duplicate: res.Duplicate, Retagged: retagged}
	return mailmode.Receipt{Text: r.Text(cmdcore.Opts{})}, nil
}

// ValidKind is nil for a kind mash accepts; an empty one is the default.
func (b *box) ValidKind(name string) error {
	if _, err := kind.Parse(name); err != nil {
		return plain(err)
	}
	return nil
}

// Waiting is whether mash holds mail it has not yet delivered to this session.
func (b *box) Waiting() bool {
	r, err := b.inbox(b.ctx, endpoint.InboxQuery{Limit: 1})
	return err == nil && r.State.Waiting > 0
}

// Arrivals is the mail that comes while the program is open.
func (b *box) Arrivals() <-chan mailmode.Batch { return b.arrivals }

// Failed is the reason mail can no longer be received, once.
func (b *box) Failed() <-chan error { return b.failed }

// Close stops taking mail and gives the endpoint back.
func (b *box) Close() {
	b.closed.Do(func() {
		b.cancel()
		// Run may be stuck in a log line on a terminal that blocks, so it is not waited for without limit: the
		// mailbox is given back either way.
		select {
		case <-b.ran:
		case <-time.After(closeWait):
		}
		b.release()
	})
}

// plain is err without mash's prefix, as one line.
func plain(err error) error {
	return errors.New(strings.TrimPrefix(strings.Join(strings.Fields(err.Error()), " "), "mash: "))
}
