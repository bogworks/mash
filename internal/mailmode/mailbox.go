// Package mailmode is the interactive half of mash-mail: a prompt, header
// lines, and a few commands in the style of mailx. It knows nothing of mash
// itself; everything it needs from a mailbox is the Mailbox interface.
package mailmode

import "time"

// FromStart, given to List as after, asks for the lowest-numbered messages
// (the first 20) and not the newest.
const FromStart = -1

// GoneError is the error of a call that failed because mail can no longer be
// received (the mailbox was taken). The loop prints it as a last line and
// exits with status 1.
type GoneError struct{ Reason string }

func (e *GoneError) Error() string { return "mail is no longer received (" + e.Reason + ")" }

// Header is one line of the message list: mash's own facts about a message.
type Header struct {
	Number  int       // mash's own number; gaps stay
	From    string    // the sender's full address
	Trust   string    // the trust label, as mash words it
	Kind    string    // task, question, and so on
	Urgent  bool      // the sender's signed urgent mark
	New     bool      // undelivered, or arrived during this run and not yet displayed
	At      time.Time // when it was stored
	Preview string    // the start of the message, safe to print
}

// Message is one message in full.
type Message struct {
	Header
	ReplyTo int    // the number the sender says this answers; 0 when none
	Relay   string // "origin number" of a relayed message; empty when none
	Body    string // the text, safe to print and not quoted
	// Shown is called by the loop once it has written the message to the person. Read alone is not a display. A nil
	// Shown does nothing.
	Shown func()
}

// Receipt is what a send returns.
type Receipt struct {
	Text string // mash's own line for the send
}

// Batch is mail that has just arrived. The mailbox waits for Done before it
// treats the mail as delivered, so Done(nil) means it was written to the
// terminal, and Done(err) that it was not.
//
// Take is called once, by the loop, right before it prints the batch. When it
// returns false the mailbox has withdrawn the batch (it gave up waiting and
// will offer the mail again): the loop prints nothing and does not call Done.
// A nil Take always accepts.
type Batch struct {
	Headers []Header
	Done    func(error)
	Take    func() bool
}

// Mailbox is all the interactive part uses of a mailbox.
type Mailbox interface {
	// List returns the headers of the messages numbered above after, oldest
	// first; with after zero, the last 20.
	List(after int) ([]Header, error)
	// Read returns message n.
	Read(n int) (Message, error)
	// Send mails text (it returns a *GoneError when mail can no longer be received) to the address to. replyTo is the number it answers, or 0.
	Send(to, text, kind string, replyTo int) (Receipt, error)
	// ValidKind is nil when kind names a kind mash accepts (empty is the
	// default), and otherwise mash's own error.
	ValidKind(kind string) error
	// Waiting is whether mail is waiting to come through Arrivals now.
	Waiting() bool
	// Arrivals delivers new mail as it comes. It is closed when mail stops
	// arriving.
	Arrivals() <-chan Batch
	// Failed delivers the reason once when mail can no longer be received
	// (the mailbox was taken, or consumption failed). It never delivers on a
	// normal close.
	Failed() <-chan error
	// Close gives the mailbox back.
	Close()
}
