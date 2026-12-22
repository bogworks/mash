package mailmode

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"
)

// Prompt is what is shown when the program waits for a command.
const Prompt = "? "

// Intro is the first line printed.
const Intro = "mash-mail: a basic diagnostic tool for your mash mail. Type ? for help."

// startWait bounds how long the first prompt waits for mail that was waiting
// at start to come through Arrivals, so the "New mail:" block comes first.
const startWait = 2 * time.Second

// helpText lists the commands.
var helpText = []string{
	"h            the last 20 messages",
	"N, t N       type message N; a list is 2-4, or 2 5 7 (none: the current one)",
	"n            type the next message",
	"r, R [N]     answer the sender of message N",
	"m ADDRESS    send a new message",
	"q, x         quit",
	"?, help      this text",
	"Mail stays until mash removes it by age or size: there is no delete.",
}

// errWriter remembers the first failed write, so a failed display can be told
// to the mailbox.
type errWriter struct {
	w   io.Writer
	err error
}

func (e *errWriter) Write(p []byte) (int, error) {
	n, err := e.w.Write(p)
	if err != nil && e.err == nil {
		e.err = err
	}
	return n, err
}

// readLines sends each line of r (without its line end), then closes the
// channel at the end of input.
func readLines(r io.Reader) <-chan string {
	ch := make(chan string)
	go func() {
		defer close(ch)
		br := bufio.NewReader(r)
		for {
			s, err := br.ReadString('\n')
			if s != "" {
				ch <- strings.TrimRight(s, "\r\n")
			}
			if err != nil {
				return
			}
		}
	}()
	return ch
}

// session is one run of the interactive loop.
type session struct {
	hits     int // Ctrl-C presses since the message began; two abandon it
	mb       Mailbox
	in       <-chan string
	intr     <-chan struct{}
	out      *errWriter
	cur      int // the current message; 0 when none
	arrivals <-chan Batch
	failed   <-chan error
	code     int // the exit status once the loop must end
}

// Run is the interactive loop. It reads commands from in and writes to out
// until the person quits (q, x or end of input) and returns the exit status.
// Each receive on intr is a Ctrl-C. Mail arriving while it waits at the prompt
// is printed at once; while a message is being written it is held until the
// body ends.
func Run(mb Mailbox, in io.Reader, out io.Writer, intr <-chan struct{}) int {
	return run(mb, in, out, intr, startWait)
}

func run(mb Mailbox, in io.Reader, out io.Writer, intr <-chan struct{}, wait time.Duration) int {
	s := &session{mb: mb, in: readLines(in), intr: intr, out: &errWriter{w: out}, arrivals: mb.Arrivals(), failed: mb.Failed()}
	s.say(Intro)
	s.awaitBacklog(wait)
	if s.code != 0 {
		return s.code
	}
	select { // a Ctrl-C from before the first prompt is not a command
	case <-s.intr:
	default:
	}
	for {
		fmt.Fprint(s.out, Prompt)
		if !s.idle() {
			return s.code
		}
	}
}

// awaitBacklog shows the mail that was waiting at start before the first
// prompt is drawn. It waits for the first batch, at most wait, and not at
// all when the mailbox holds nothing waiting.
func (s *session) awaitBacklog(wait time.Duration) {
	if !s.mb.Waiting() {
		return
	}
	t := time.NewTimer(wait)
	defer t.Stop()
	select {
	case b, ok := <-s.arrivals:
		if !ok {
			s.arrivals = nil
			return
		}
		s.show(b)
	case err := <-s.failed:
		s.die(err)
	case <-s.intr:
	case <-t.C:
	}
}

// idle waits at the prompt, showing mail that arrives, until a command has
// been handled. It is false when the person quit.
func (s *session) idle() bool {
	for {
		select {
		case b, ok := <-s.arrivals:
			if !ok {
				s.arrivals = nil
				select { // the reason is sent before arrivals closes
				case err := <-s.failed:
					s.die(err)
					return false
				default:
				}
				s.say("\nMail has stopped arriving; type q to quit.")
				fmt.Fprint(s.out, Prompt)
				continue
			}
			if s.show(b) {
				fmt.Fprint(s.out, Prompt)
			}
		case err := <-s.failed:
			s.die(err)
			return false
		case <-s.intr:
			fmt.Fprintln(s.out)
			return true
		case l, ok := <-s.in:
			if !ok {
				fmt.Fprintln(s.out)
				return false
			}
			return s.command(l) && s.code == 0
		}
	}
}

// show prints newly arrived mail on a fresh line, makes the first message the
// current one when there was none, and then reports the write to the mailbox.
// It is false, and prints nothing, when the mailbox withdrew the batch.
func (s *session) show(b Batch) bool {
	if b.Take != nil && !b.Take() {
		return false
	}
	s.out.err = nil
	if s.cur == 0 && len(b.Headers) > 0 {
		s.cur = b.Headers[0].Number
	}
	var sb strings.Builder
	sb.WriteString("\nNew mail:\n")
	for _, l := range HeaderLines(b.Headers, s.cur) {
		sb.WriteString(l + "\n")
	}
	fmt.Fprint(s.out, sb.String())
	if b.Done != nil {
		b.Done(s.out.err)
	}
	return true
}

// say prints text, broken at 80 columns, each piece on a line of its own.
func (s *session) say(text string) {
	for _, l := range strings.Split(text, "\n") {
		if l == "" {
			fmt.Fprintln(s.out)
			continue
		}
		for _, w := range wrapWords(l) {
			fmt.Fprintln(s.out, w)
		}
	}
}

// die ends the loop with status 1 after one line saying why.
func (s *session) die(err error) {
	s.code = 1
	s.say("\nmash-mail: " + err.Error())
}

// fail prints an error line.
func (s *session) fail(err error) { s.say("? " + err.Error()) }

func (s *session) lines(ls []string) {
	for _, l := range ls {
		fmt.Fprintln(s.out, l)
	}
}

// command runs one line; false when it was a quit.
func (s *session) command(text string) bool {
	c, err := Parse(text)
	if err != nil {
		s.fail(err)
		return true
	}
	switch c.Verb {
	case Headers:
		hs, err := s.mb.List(0)
		if err != nil {
			s.fail(err)
			break
		}
		if len(hs) == 0 {
			s.say("No messages.")
		}
		s.lines(HeaderLines(hs, s.cur))
	case Type:
		s.typeList(c.List)
	case Next:
		after := s.cur
		if after == 0 {
			after = FromStart
		}
		hs, err := s.mb.List(after)
		switch {
		case err != nil:
			s.fail(err)
		case len(hs) == 0:
			s.say("No more messages.")
		default:
			// The number tried is the current one even when it was refused, so
			// the next n moves on.
			s.typeList([]int{hs[0].Number})
			s.cur = hs[0].Number
		}
	case Reply:
		s.reply(c.List)
	case Mail:
		s.send(c.Arg, 0)
	case Quit:
		return false
	case Help:
		s.lines(helpText)
	}
	return true
}

// pick is the one message a list names, or the current one.
func (s *session) pick(l []int) (int, bool) {
	switch {
	case len(l) > 0:
		return l[0], true
	case s.cur > 0:
		return s.cur, true
	}
	s.say("? no current message (give a number, such as 38)")
	return 0, false
}

func (s *session) typeList(l []int) {
	if len(l) == 0 {
		n, ok := s.pick(nil)
		if !ok {
			return
		}
		l = []int{n}
	}
	for _, n := range l {
		m, err := s.mb.Read(n)
		if err != nil {
			s.fail(err)
			continue
		}
		s.cur = n
		s.out.err = nil
		s.lines(FormatMessage(m))
		if s.out.err == nil && m.Shown != nil {
			m.Shown()
		}
	}
}

func (s *session) reply(l []int) {
	n, ok := s.pick(l)
	if !ok {
		return
	}
	m, err := s.mb.Read(n)
	if err != nil {
		s.fail(err)
		return
	}
	s.cur = n
	s.send(m.From, n)
}

// send asks for the kind and the text, then sends. Mail that arrives meanwhile
// is held, and shown by the next wait at the prompt.
func (s *session) send(to string, replyTo int) {
	s.hits = 0
	var k string
	for {
		fmt.Fprint(s.out, "Kind (task): ")
		l, ok, eof := s.next()
		if !ok || eof {
			s.say("\nMessage abandoned.")
			return
		}
		k = strings.TrimSpace(l)
		err := s.mb.ValidKind(k)
		if err == nil {
			break
		}
		s.fail(err)
	}
	s.say("Message (end with . on a line of its own):")
	var body []string
	for {
		l, ok, eof := s.next()
		if !ok {
			s.say("Message abandoned.")
			return
		}
		if eof || l == "." {
			break
		}
		body = append(body, l)
	}
	select { // mail can no longer be received: say so, and do not send
	case err := <-s.failed:
		s.die(err)
		return
	default:
	}
	text := strings.Join(body, "\n")
	if strings.TrimSpace(text) == "" {
		s.say("Nothing to send.")
		return
	}
	r, err := s.mb.Send(to, text, k, replyTo)
	var gone *GoneError
	if errors.As(err, &gone) {
		s.die(err)
		return
	}
	if err != nil {
		s.fail(err)
		return
	}
	s.say(r.Text)
}

// next is the next line while a message is being written. Ctrl-C once warns
// and twice abandons (ok is false). At the end of input eof is true.
func (s *session) next() (text string, ok, eof bool) {
	for {
		select {
		case <-s.intr:
			if s.hits++; s.hits >= 2 {
				return "", false, false
			}
			s.say("\n(Interrupt -- one more Ctrl-C abandons the message)")
		case l, open := <-s.in:
			if !open {
				return "", true, true
			}
			return l, true, false
		}
	}
}
