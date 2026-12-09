package main

// This file is the only one that touches mash: it opens the endpoint as
// `mash serve` does, and makes it a mailmode.Mailbox.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"syscall"

	"github.com/bogworks/mash/internal/cmdcore"
	"github.com/bogworks/mash/internal/cmdcore/cmds"
	"github.com/bogworks/mash/internal/config"
	"github.com/bogworks/mash/internal/endpoint"
	"github.com/bogworks/mash/internal/kind"
	"github.com/bogworks/mash/internal/mailmode"
	"github.com/bogworks/mash/internal/render"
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
	// This program is never a Claude session's own newer serve: no parent and no
	// session id, so a name that is held is always refused, never taken over.
	endpoint.OurSession = func() endpoint.SessionIdent { return endpoint.SessionIdent{} }

	env := os.Getenv
	home := config.HomeDir(env)
	if se := config.CheckSkipEncryption(lookup, home); se != nil {
		return fail(stderr, se.Msg())
	}
	cfg, err := config.Load(lookup, home)
	var several *config.SeveralEndpointsError
	switch {
	case errors.As(err, &several):
		return fail(stderr, cmdcore.NoEndpoint(cmdcore.SeveralInstalled, "inbox", several.Addresses).Msg)
	case err != nil:
		return fail(stderr, strings.TrimPrefix(err.Error(), "mash: "))
	case cfg.Inert():
		return fail(stderr, cmdcore.NoEndpoint(cmdcore.NoneInstalled, "inbox", nil).Msg)
	}
	if _, err := endpoint.EndpointTLS(cfg); err != nil {
		return fail(stderr, strings.TrimPrefix(err.Error(), "mash: "))
	}
	openCtx, cancel := context.WithTimeout(ctx, cfg.OpenTimeout)
	ep, err := endpoint.Open(openCtx, cfg)
	cancel()
	if err != nil {
		var held *endpoint.LeaseHeldError
		var cm *endpoint.CredsMissingError
		switch {
		case errors.As(err, &held):
			return fail(stderr, fmt.Sprintf("%s is in use by another session (host %s, pid %s)", cfg.DisplayName(), held.Host, held.PID))
		case errors.As(err, &cm):
			return fail(stderr, cmdcore.NoCredentials(cfg.DisplayName(), config.TildeIn(cm.Path, cfg.Home)).Msg)
		case endpoint.IsAuthFailure(err):
			return fail(stderr, cmdcore.NotSignedIn(cfg.DisplayName()).Msg)
		case down(err):
			return fail(stderr, cmdcore.ServerNotAnswering(config.RedactURL(cfg.URL)).Msg)
		}
		return fail(stderr, strings.TrimPrefix(err.Error(), "mash: "))
	}
	return newBox(ctx, ep, cfg.Owner), 0
}

func fail(stderr io.Writer, msg string) (mailmode.Mailbox, int) {
	fmt.Fprintln(stderr, "mash-mail: "+msg)
	return nil, 1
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
	ep       *endpoint.Endpoint
	owner    string
	ctx      context.Context
	cancel   context.CancelFunc
	arrivals chan mailmode.Batch
	failed   chan error    // holds the reason Run ended with an error
	ran      chan struct{} // closed when Run has returned

	mu      sync.Mutex
	arrived map[int]bool // numbers that came through Run in this run
	closed  sync.Once
}

func newBox(parent context.Context, ep *endpoint.Endpoint, owner string) *box {
	ctx, cancel := context.WithCancel(parent)
	b := &box{ep: ep, owner: owner, ctx: ctx, cancel: cancel, arrivals: make(chan mailmode.Batch), failed: make(chan error, 1),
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

// deliver is the endpoint's Deliverer. It returns only after the terminal write
// has been reported, so mash acks after display and a failed write is redelivered.
func (b *box) deliver(_ string, meta map[string]string) error {
	var hs []mailmode.Header
	for _, f := range strings.Split(meta["seqs"], ",") {
		n, err := strconv.Atoi(f)
		if err != nil {
			continue
		}
		m, err := b.ep.ReadRef(b.ctx, endpoint.MsgRef{Seq: uint64(n)})
		var nm *endpoint.NoMessageError
		var rf *endpoint.RefusedMessageError
		switch {
		case errors.As(err, &nm), errors.As(err, &rf):
			continue // gone, or refused: nothing to announce
		case err != nil:
			return err // not announced, so not acked: it comes again
		}
		hs = append(hs, b.header(m, true))
	}
	if len(hs) == 0 {
		return nil
	}
	b.mu.Lock()
	for _, h := range hs {
		b.arrived[h.Number] = true
	}
	b.mu.Unlock()
	done := make(chan error, 1)
	select {
	case b.arrivals <- mailmode.Batch{Headers: hs, Done: func(err error) { done <- err }}:
	case <-b.ctx.Done():
		return b.ctx.Err()
	}
	select {
	case err := <-done:
		return err
	case <-b.ctx.Done():
		return b.ctx.Err()
	}
}

func (b *box) header(m render.Mail, isNew bool) mailmode.Header {
	h := mailmode.Header{Number: int(m.Seq), At: m.At}
	if m.Refused != "" { // no sender and no body: the class is the whole row, as mash inbox shows it
		h.From, h.Trust, h.Kind, h.Preview = "?", "refused", "-", m.Refused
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
	r, err := b.ep.ReadInbox(b.ctx, endpoint.InboxQuery{After: uint64(max(after, 0)), Limit: listLimit})
	if err != nil {
		return nil, plain(err)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]mailmode.Header, 0, len(r.Mail))
	for _, m := range r.Mail {
		undelivered := r.State.Waiting > 0 && m.Seq > r.State.AckFloor
		out = append(out, b.header(m, undelivered || b.arrived[int(m.Seq)]))
	}
	return out, nil
}

// Read is one message in full.
func (b *box) Read(n int) (mailmode.Message, error) {
	m, err := b.ep.ReadRef(b.ctx, endpoint.MsgRef{Seq: uint64(n)})
	var nm *endpoint.NoMessageError
	var rf *endpoint.RefusedMessageError
	switch {
	case errors.As(err, &nm):
		return mailmode.Message{}, fmt.Errorf("no message %d", n)
	case errors.As(err, &rf):
		return mailmode.Message{}, errors.New(cmdcore.RefusedFor(int(rf.Seq), rf.Class).Msg)
	case err != nil:
		return mailmode.Message{}, plain(err)
	}
	b.mu.Lock()
	isNew := b.arrived[n]
	b.mu.Unlock()
	msg := mailmode.Message{Header: b.header(m, isNew), ReplyTo: int(m.ReplyTo), Body: render.Plain(m.Body)}
	msg.Relay = m.Via
	return msg, nil
}

// Send mails text as the endpoint does for `mash send`: the same kind check,
// the same retagging of a short reply to a question, the same receipt.
func (b *box) Send(to, text, kindName string, replyTo int) (mailmode.Receipt, error) {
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
	r := cmds.SendResult{To: to, Number: int(res.Seq), Kind: k.String(), Duplicate: res.Duplicate, Retagged: retagged}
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
	r, err := b.ep.ReadInbox(b.ctx, endpoint.InboxQuery{Limit: 1})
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
		<-b.ran
		b.ep.Close()
	})
}

// plain is err without mash's prefix, as one line.
func plain(err error) error {
	return errors.New(strings.TrimPrefix(strings.Join(strings.Fields(err.Error()), " "), "mash: "))
}
