// Package mash gives a Go program a mash mailbox of its own: it sends and receives mail, asks and answers live
// prompts, and sees who is there.
//
// In a function that returns an error, with a ctx that ends when the program is to stop, and save to keep a mail:
//
//	opts, err := mash.OptionsFromEnv()
//	if err != nil {
//		return err
//	}
//	opts.Log = slog.Default() // without it nobody learns of refused mail
//	me, err := mash.Open(ctx, opts)
//	if err != nil {
//		return err
//	}
//	defer me.Close()
//	if err := me.Hold(ctx); err != nil { // from here on the mail of this address comes to this program
//		return err
//	}
//	for {
//		m, err := me.Receive(ctx)
//		if errors.Is(err, mash.ErrUnreachable) {
//			time.Sleep(2 * time.Second)
//			continue
//		}
//		if err != nil {
//			return err
//		}
//		if err := save(m); err != nil {
//			return err // not confirmed, so it comes again
//		}
//		// Not with ctx: a saved mail is confirmed also when the program is being stopped.
//		err = me.Confirm(context.WithoutCancel(ctx), m)
//		for errors.Is(err, mash.ErrUnreachable) && ctx.Err() == nil {
//			time.Sleep(2 * time.Second)
//			err = me.Confirm(context.WithoutCancel(ctx), m)
//		}
//		if err != nil {
//			return err
//		}
//	}
//
// The package prints nothing. Only OptionsFromEnv reads the environment. Two endpoints in one process share nothing.
// Every method may be called from several goroutines at once. Endpoints are created and removed with mashctl.
// mashctl endpoint create owner.group.name writes the endpoint's credentials file into the mash configuration folder of
// that machine; with --out it writes a join file instead, which mash join installs on the program's machine.
//
// A mail received from an Endpoint that was closed or lost its name cannot be confirmed with a new Endpoint: it comes
// again there.
//
// Experimental: a name may change from 0.7 to 0.8, never from 0.7.0 to 0.7.1.
package mash

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bogworks/mash/internal/endpoint"
	"github.com/bogworks/mash/internal/namerule"
)

// Options say which endpoint a program is and how it reaches the server. Address, Servers and Credentials are required.
type Options struct {
	Address string   // owner.group.name
	Servers []string // such as tls://nats.example.com:4222

	// Credentials is the path of the endpoint's credentials file. It is read at each connect, so a renewed file with the
	// same key is used from the next one on; after a new key the program must Close and Open again. A renewal that the
	// administrator sends by mail is written to it while the program holds its name, as mash serve does, under a lock
	// file beside it (<path>.lock) that stays. When the path is a link, the file it points to is replaced, and has its
	// lock file beside it too. The package writes no other file. The program needs write access to that folder, or the
	// renewal is not installed (ADR 0312).
	Credentials string

	CA        string // path of the server's CA certificate; empty: the system's
	Cert, Key string // paths of a client certificate and its key, for a server that asks for one

	DangerouslySkipEncryption bool // allow a server address without TLS

	// Log is where the endpoint reports what it does by itself, each report one record with the attribute "endpoint":
	// at level Info a report about something that worked, everything else at Warn. Calls wait for it, so it must not
	// block. nil: nothing is reported, and refused mail leaves no trace.
	Log *slog.Logger

	nameRule *namerule.Rule // the configuration's, from OptionsFromEnv; Open applies it as the mash command does
	// The configuration's time limits, from OptionsFromEnv, for a call whose context has no deadline; 0: the defaults.
	openTimeout, callTimeout time.Duration
	// What OptionsFromEnv has to warn of; Open writes it to Log.
	configWarnings []string
}

// OptionsFromEnv is the settings the mash command would use: config.json, then the MASH_* variables.
//
// It reads MASH_ENDPOINT (owner.group.name), MASH_SERVER (commas between several), MASH_CREDS and others:
// docs/reference/mash.md.
//
// config.json is read from the folder MASH_CONFIG_DIR, else $XDG_CONFIG_HOME/mash, else $HOME/.config/mash.
// Credentials is the file owner.group.name.creds in that folder, unless MASH_CREDS or "creds" in config.json names one.
//
// It prints nothing. What the command would warn of, a config.json that every user can write, is kept in the Options,
// and Open writes it to Options.Log. With a nil Log it is not shown.
func OptionsFromEnv() (Options, error) { return optionsFromEnv() }

// Endpoint is one connected endpoint.
type Endpoint struct {
	ep          *endpoint.Endpoint
	owner       string
	callTimeout time.Duration
	closing     sync.Once
	closed      atomic.Bool
	whoTurn     chan struct{} // holds one value while a Who runs

	life     context.Context // ends at Close; what lasts as long as the Endpoint runs under it
	endLife  context.CancelFunc
	holdTurn chan struct{}      // holds one value while a Hold runs, and for good once Close has it
	holdMu   sync.Mutex         // guards kept, rcv and lost
	kept     chan struct{}      // nil until a Hold succeeded; closed when the keeping of the name has ended
	rcv      *endpoint.Receiver // set with kept
	lost     error              // why the name was lost

	prompts promptQueue // the live prompts that NextPrompt has yet to return
	door    bool        // opened through internal/mashdoor: held and received from through the core only; set before use

	beforeAskedAfter func() // set only by tests: runs before Ask asks the client about the connection after a prompt
	// Set only by tests: run before and after the call that Answer waits for.
	beforeAnswer, afterAnswer func()
}

// Open connects and checks the credentials. The endpoint can then Send, Ask and look up Who, also while another
// program holds its name. It reconnects by itself until Close; for the one case where it cannot, see the errors.
func Open(ctx context.Context, o Options) (*Endpoint, error) { return open(ctx, o) }

// Hold takes the endpoint's name: its mail comes here and others see it online, until Close. One program holds a name
// at a time; Hold does not wait, and returns ErrNameHeld when another has it. Others see the agent "mash", described as
// "mash program" with the address. Calling it again while the name is held returns nil; after the name was lost it
// returns that loss. After a Hold refused because another has the name, call Hold again on the same Endpoint; Close and
// Open are needed only after a hold was lost. With ErrCredentials the endpoint was removed, and only the administrator
// can help. A program that answers prompts calls NextPrompt right after Hold: until then prompts are refused.
//
// After a program that held the name was killed, another on the same machine and in the same container, if any, can
// hold it at once. One elsewhere, also in a new container, can after at most 90 seconds: try Hold again until then.
//
// Where an older mash serve ran on this address, start the new mash serve once before a program holds the name.
// Otherwise mash read and mash inbox can show mail that the program refused.
func (e *Endpoint) Hold(ctx context.Context) error { return e.serve(ctx, "", e.hold) }

// Close gives the name back and disconnects. Mail that was not confirmed stays in the mailbox. The asker of a live
// prompt that was not answered, also one that NextPrompt returned, gets an error. Close can be held up while the
// program's own Options.Log blocks.
func (e *Endpoint) Close() error {
	e.closed.Store(true)
	e.closing.Do(e.close) // Do also makes a second caller wait until the first is through
	return nil
}

// Mail is one received message.
type Mail struct {
	Number uint64 // its number in this mailbox
	// Key is never empty and is signed by the sender. It is the same when the sender sends this mail again, so with From
	// it tells a second copy. Two mails have the same one only when their sender gave both the same SendOptions.Key. It
	// is made from that key and is not the text of it. To name a file for a mail, use Time with Number.
	Key    string
	From   string    // the sender's address
	Trust  Trust     // how well From is proven; no need to check it: mail that is not verified is not returned
	Time   time.Time // when the server stored it
	Kind   Kind
	Urgent bool
	Text   string

	InReplyTo uint64  // the number that Send returned for the mail this answers; 0: none
	Forwarded *Origin // set when the sender says that it passes on another's mail; nil proves nothing

	Signed Signed // what the sender signed, to keep as evidence

	got *endpoint.Received // nil: not from Receive or Fetch
}

// Trust is how well a sender is proven. The check cannot be switched off: mail that is not verified is refused, as by
// mash itself: Receive and Fetch do not return it, and its sender and the reason go to Options.Log.
type Trust string

// TrustVerified: signed with the key that the administrator recorded for the sender's address.
const TrustVerified Trust = "verified"

// Kind is what the sender wants of the reader. It is not signed, and decides only whether an idle agent wakes.
type Kind string

const (
	Task     Kind = "task" // also what an empty Kind means
	Question Kind = "question"
	Blocker  Kind = "blocker"
	Result   Kind = "result"
	FYI      Kind = "fyi"
)

// Origin is the mail that a forwarded mail passes on, as its forwarder signed it.
type Origin struct {
	From   string
	Number uint64 // in the forwarder's mailbox
}

// Signed is a mail as it was signed. Its bytes can be checked again later, without the mailbox or the server. They prove
// the sender, the text and the Key. Urgent, InReplyTo and Forwarded are signed apart: mash has checked them, but they are
// not in here.
type Signed struct {
	Subject   string
	Header    string // the value of the Agent-Sender header, signature included
	Body      []byte
	PublicKey string // the key it was checked against
}

// Receive waits for the next mail that this program has not been given yet. It needs Hold. It rides out a lost
// connection. When ctx has ended, or on ErrUnreachable, it can be called again. A connection lost for longer than about
// 90 seconds can end in ErrNotHeld though nobody else holds the name: Close, Open and Hold again, and mail not
// confirmed comes again.
//
// A mail stays with the program until Confirm or Close, however long the work takes. Up to 1000 can be unconfirmed at
// once; then Receive waits, and Fetch returns none, until one is confirmed.
func (e *Endpoint) Receive(ctx context.Context) (m *Mail, err error) {
	err = e.serve(ctx, "", func(ctx context.Context) error { m, err = e.receive(ctx); return err })
	return m, err
}

// Fetch returns up to max mails that are waiting now, and none when there are none. It needs Hold. They are oldest
// first within one call; a mail that is being sent again can come in a later call than a newer one. A mail stored just
// before the call can be missed, and a later call brings it. A mail that cannot be checked, for example because its
// sender cannot be looked up, is left out: it is tried again by itself, Options.Log gets its number, and it comes with
// a later call once it can be checked. A sender that cannot be looked up is logged at most once a minute. Mail that a
// program held when it was killed can take 30 seconds to be waiting again. Fetch waits for it, so it can end with the
// error of its context although nothing else waits. A context without a deadline gets the configuration's call_timeout,
// or 15 seconds. After an error no mail was taken; when ctx has ended, or on ErrUnreachable, it can be called again.
func (e *Endpoint) Fetch(ctx context.Context, max int) (m []*Mail, err error) {
	err = e.serve(ctx, "", func(ctx context.Context) error { m, err = e.fetch(ctx, max); return err })
	return m, err
}

// Confirm says that the program is done with m, and returns nil once the server has noted it. Call it after the work
// is saved. A mail that is never confirmed comes again after the next Hold, unless the mailbox has dropped it by then
// because the mailbox was full or the mail too old. A confirmed one can come again only to a program that took the name
// while this one's connection was lost, or after a crash in which the server lost its latest writes. The sender can also
// send it again, as a new mail with the same Key.
//
// A program that is being stopped passes a context that the stop does not end, e.g. context.WithoutCancel(ctx).
//
// While the connection is down it goes on trying. When it gives up, the confirm may still arrive later. A context
// without a deadline gets the configuration's call_timeout, or 15 seconds. On ErrUnreachable it can be called again.
//
// When the mailbox is deleted and made anew while the program holds the name, the old mail is given up and the program
// gets ErrNotHeld, within about a minute. A Confirm of an old mail before that can confirm a new one with the same
// number, which is then not handed out. mashctl makes no mailbox anew. Whoever does it by hand stops the programs that
// read it first.
func (e *Endpoint) Confirm(ctx context.Context, m *Mail) error {
	return e.serve(ctx, "", func(ctx context.Context) error { return e.confirm(ctx, m) })
}

// SendOptions are the parts of a mail beside its text. The zero value is a task.
type SendOptions struct {
	Kind      Kind
	Urgent    bool
	InReplyTo uint64 // the Number of a mail in this mailbox, also of one confirmed long ago
	Forwards  uint64 // the same, of a mail that this one passes on; the mailbox must still have it
	// Key is the caller's own name for this mail, 1 to 128 printable ASCII characters without spaces: a second send
	// with it within 2 minutes stores nothing new. When it is empty, mash makes one.
	Key string
}

// Send stores a mail in the mailbox of the endpoint at address to, online or not, and returns its number there. An
// error that is an *UncertainError leaves open whether the mail is stored; a context without a deadline gets the
// configuration's call_timeout, or 15 seconds. A Send whose context ends while it waits for the NATS client returns an
// *UncertainError also when it had not got as far as publishing. The package keeps no record of what it sent, so a
// session that shares this endpoint's address is not woken by the answer to a mail sent here.
func (e *Endpoint) Send(ctx context.Context, to, text string, o SendOptions) (n uint64, err error) {
	err = e.serve(ctx, "", func(ctx context.Context) error { n, err = e.send(ctx, to, text, o); return err })
	return n, err
}

// Ask sends a live prompt to the endpoint at address to and waits for the whole answer. Nothing is stored. On an
// error the text is what had arrived, and the other side may have got the prompt. Ask reads the directory record of to
// first, and sends nothing when it cannot. A context without a deadline gets none: Ask ends after 60 s of silence.
// When the connection broke, the prompt may already have arrived: asking again can have the work done twice.
func (e *Endpoint) Ask(ctx context.Context, to, text string) (answer string, err error) {
	err = e.serve(ctx, "", func(ctx context.Context) error { answer, err = e.ask(ctx, to, text); return err })
	return answer, err
}

// Prompt is a live prompt from another endpoint, which waits for the answer. Its sender is always proven.
type Prompt struct {
	From  string
	Trust Trust
	Text  string

	ep   *Endpoint // nil: not from NextPrompt
	id   string
	done <-chan struct{} // closed once the prompt was answered, refused or has timed out
}

// NextPrompt waits for the next live prompt. It needs Hold. Until a program first calls it, prompts are refused, and
// the asker reads that this program takes none. From then on they wait, also between calls, until they are taken, at
// most 10 minutes; Close refuses those not yet answered. When ctx has ended, or on ErrUnreachable, it can be called
// again.
func (e *Endpoint) NextPrompt(ctx context.Context) (p *Prompt, err error) {
	err = e.serve(ctx, "", func(ctx context.Context) error { p, err = e.nextPrompt(ctx); return err })
	return p, err
}

// Answer sends the answer, once per prompt, and returns nil once the server has it and is known to have let it
// through. Until then the asker is told that work goes on, for at most 10 minutes. A context without a deadline gets
// the configuration's call_timeout, or 15 seconds. While the connection is down, or when ctx ends before the answer is
// sent, nothing is sent and it can be called again. After Close, or when Close refused the prompt first, it returns an
// error that says the Endpoint is closed. When the connection broke while the answer was sent, or it could not be
// learned whether the server let it through, the asker may have it all the same; a second call then says that the
// prompt was answered already.
// A program that is being stopped passes a context that the stop does not end, e.g. context.WithoutCancel(ctx).
func (p *Prompt) Answer(ctx context.Context, text string) error {
	if p == nil || p.ep == nil {
		return p.answer(ctx, text)
	}
	return p.ep.serve(ctx, nothingSent, func(ctx context.Context) error { return p.answer(ctx, text) })
}

// Peer is an endpoint that exists, whether or not a program holds its name.
type Peer struct {
	Address     string
	Description string
	Online      bool // it answered; false does not say that it is down
}

// Who lists the endpoints of this one's owner, itself included, as mash who does, and asks who is online. It reads the
// directory at each call, and waits up to 2 seconds for answers; one call runs at a time. A context without a deadline
// gets the configuration's call_timeout, or 15 seconds. A directory record that is not usable is left out.
// Endpoints of other owners are not listed.
func (e *Endpoint) Who(ctx context.Context) (peers []Peer, err error) {
	err = e.serve(ctx, "", func(ctx context.Context) error { peers, err = e.who(ctx); return err })
	return peers, err
}

// The errors a program can tell apart, with errors.Is. Their text says what to do. An error that does not match
// ErrUnreachable is final for that call, unless it or the method says that the call can be made again; an
// *UncertainError says itself what to do.
//
// On a server error that it does not know, the NATS client closes for good: from then on no error matches
// ErrUnreachable, and the program must Close this Endpoint and Open a new one.
var (
	ErrNoEndpoint = errors.New("no endpoint has this address")
	ErrNotAllowed = errors.New("the server does not allow this")
	// The server did not answer or could not serve the call just now, or the connection was lost. The call may be made
	// again on the same Endpoint. After Ask and Answer the text says when the other side may already have the prompt or
	// the answer.
	//
	// When mash's own time limit ends a call (call_timeout, for a context without a deadline), its error matches this and
	// context.DeadlineExceeded, unless it is an *UncertainError or Answer may have sent the answer. When the context that
	// the program gave has ended, the error of Receive, Fetch, Confirm, NextPrompt or Answer does not match this.
	ErrUnreachable = errors.New("the server cannot be reached")
	ErrNotOnline   = errors.New("the endpoint is not online") // Ask
	ErrTooLarge    = errors.New("the text is too long")       // Send, Ask, Answer
	// Another program holds the name (Hold), or took it over (every method that needs Hold). After a loss, Close, Open
	// and Hold again; while the other program has the name, that Hold returns ErrNameHeld.
	ErrNameHeld = errors.New("another program holds this name")
	// Hold was not called, or the name was given up: after about 90 seconds without a connection, or because the
	// mailbox was made anew. Also when another program had the name meanwhile and gave it back, or the server could not
	// say who has it. Before any Hold, call Hold. After a loss, Close, Open and Hold again; when another program still
	// has the name, that Hold returns ErrNameHeld.
	ErrNotHeld = errors.New("this program does not hold its name")
	// ErrCredentials comes from Open, and later when the endpoint was removed or its user revoked. After the server
	// drops a revoked user, calls return ErrUnreachable until a new connection has been refused, and ErrCredentials from
	// then on.
	ErrCredentials = errors.New("the credentials are not accepted")
)

// UncertainError: the server did not answer, so the mail may or may not be stored. Send it again with this Key: within
// 2 minutes it is stored once; later there may be a second copy, with the same Mail.Key.
type UncertainError struct {
	Key string
	Err error

	ambiguous bool   // a refusal was seen that may or may not be this send's; only the text says so
	gone      string // set when the Endpoint's connection closed for good: what to do; only the text says so
}

func (e *UncertainError) Error() string { return uncertainText(e) }
func (e *UncertainError) Unwrap() error { return e.Err }
