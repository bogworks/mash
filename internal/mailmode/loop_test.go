package mailmode

import (
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"
	"time"
)

// syncBuf is an output the test can read while the loop writes.
type syncBuf struct {
	mu   sync.Mutex
	b    strings.Builder
	fail string // a write containing this text fails
}

func (s *syncBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.fail != "" && strings.Contains(string(p), s.fail) {
		return 0, errors.New("write failed")
	}
	return s.b.Write(p)
}

func (s *syncBuf) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

type sent struct {
	to, text, kind string
	replyTo        int
}

type fakeBox struct {
	arrivals chan Batch
	failed   chan error
	mu       sync.Mutex
	sends    []sent
	read     []int
	msgs     map[int]Message
	waiting  bool // mail is waiting at start
	refused  map[int]bool
	lists    []int // the after of each List call
}

func newFake() *fakeBox {
	f := &fakeBox{arrivals: make(chan Batch), failed: make(chan error, 1), msgs: map[int]Message{}}
	for _, n := range []int{2, 3, 4, 38} {
		f.msgs[n] = Message{Header: Header{Number: n, From: "acme.dev.bob", Trust: "verified", Kind: "task"}, Body: fmt.Sprintf("body %d", n)}
	}
	return f
}

func (f *fakeBox) List(after int) ([]Header, error) {
	f.mu.Lock()
	f.lists = append(f.lists, after)
	f.mu.Unlock()
	var out []Header
	for _, n := range []int{2, 3, 4, 38} {
		if n > after {
			out = append(out, f.msgs[n].Header)
		}
	}
	return out, nil
}

func (f *fakeBox) Read(n int) (Message, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.read = append(f.read, n)
	m, ok := f.msgs[n]
	if !ok {
		return Message{}, fmt.Errorf("no message %d", n)
	}
	if f.refused[n] {
		return Message{}, fmt.Errorf("message %d was refused: it was not verified", n)
	}
	return m, nil
}

func (f *fakeBox) Send(to, text, kind string, replyTo int) (Receipt, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sends = append(f.sends, sent{to, text, kind, replyTo})
	return Receipt{Text: "Mail sent (number 44 in " + to + "'s inbox)"}, nil
}

func (f *fakeBox) ValidKind(k string) error {
	switch k {
	case "", "task", "question", "fyi":
		return nil
	}
	return fmt.Errorf("unknown kind %q (one of task, question, fyi)", k)
}

func (f *fakeBox) Waiting() bool { return f.waiting }

func (f *fakeBox) Arrivals() <-chan Batch { return f.arrivals }
func (f *fakeBox) Failed() <-chan error   { return f.failed }
func (f *fakeBox) Close()                 {}

// drive runs the loop on a pipe and gives the test its ends.
type drive struct {
	t    *testing.T
	box  *fakeBox
	out  *syncBuf
	in   *io.PipeWriter
	intr chan struct{}
	code chan int
}

func start(t *testing.T) *drive { return startWith(t, newFake()) }

func startWith(t *testing.T, box *fakeBox) *drive { return startAfter(t, box, 2*time.Second) }

func startAfter(t *testing.T, box *fakeBox, wait time.Duration) *drive {
	t.Helper()
	pr, pw := io.Pipe()
	d := &drive{t: t, box: box, out: &syncBuf{}, in: pw, intr: make(chan struct{}, 4), code: make(chan int, 1)}
	go func() { d.code <- run(d.box, pr, d.out, d.intr, wait) }()
	t.Cleanup(func() { pw.Close() })
	return d
}

func (d *drive) type_(s string) {
	d.t.Helper()
	if _, err := io.WriteString(d.in, s); err != nil {
		d.t.Fatal(err)
	}
}

func (d *drive) waitFor(s string) {
	d.t.Helper()
	for i := 0; i < 400; i++ {
		if strings.Contains(d.out.String(), s) {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	d.t.Fatalf("never saw %q in:\n%s", s, d.out.String())
}

func (d *drive) quit() {
	d.t.Helper()
	d.type_("q\n")
	select {
	case c := <-d.code:
		if c != 0 {
			d.t.Errorf("exit %d", c)
		}
	case <-time.After(2 * time.Second):
		d.t.Fatal("Run did not return")
	}
}

func arrival(n int) (Batch, chan error) {
	done := make(chan error, 1)
	return Batch{Headers: []Header{{Number: n, From: "acme.dev.bob", Trust: "verified", Kind: "fyi", New: true, Preview: "deploy done"}},
		Done: func(err error) { done <- err }}, done
}

func TestArrivalWhileIdlePrintsNewMail(t *testing.T) {
	d := start(t)
	d.waitFor(Prompt)
	b, done := arrival(41)
	d.box.arrivals <- b
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Done(%v)", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Done was not called")
	}
	// Done is called when the block is printed; the prompt is drawn again just after it, so wait for it.
	for end := time.Now().Add(2 * time.Second); time.Now().Before(end) && !strings.HasSuffix(d.out.String(), Prompt); {
		time.Sleep(5 * time.Millisecond)
	}
	out := d.out.String()
	i := strings.Index(out, "\nNew mail:\n")
	if i < 0 || !strings.Contains(out[i:], "N  41 acme.dev.bob") {
		t.Fatalf("no New mail block:\n%s", out)
	}
	if !strings.HasSuffix(out, Prompt) { // the prompt is drawn again
		t.Errorf("no prompt after the mail:\n%s", out)
	}
	d.quit()
}

func TestComposeHoldsArrivalsUntilTheBodyEnds(t *testing.T) {
	d := start(t)
	d.waitFor(Prompt)
	d.type_("m acme.dev.bob\n")
	d.waitFor("Kind (task): ")
	b, done := arrival(45)
	go func() { d.box.arrivals <- b }()
	time.Sleep(60 * time.Millisecond)
	if strings.Contains(d.out.String(), "New mail:") {
		t.Fatalf("printed while composing:\n%s", d.out.String())
	}
	d.type_("\n")
	d.waitFor("end with . on a line of its own")
	d.type_("hello\n")
	time.Sleep(30 * time.Millisecond)
	if strings.Contains(d.out.String(), "New mail:") {
		t.Fatal("printed before the body ended")
	}
	select {
	case <-done:
		t.Fatal("Done was called before the mail was shown")
	default:
	}
	d.type_(".\n")
	d.waitFor("New mail:")
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Done was not called")
	}
	out := d.out.String()
	if strings.Index(out, "Mail sent") > strings.Index(out, "New mail:") {
		t.Errorf("the receipt should come before the held mail:\n%s", out)
	}
	if got := d.box.sends; len(got) != 1 || got[0] != (sent{"acme.dev.bob", "hello", "", 0}) {
		t.Errorf("sends = %+v", got)
	}
	d.quit()
}

func TestFailedWriteIsReportedToDone(t *testing.T) {
	d := start(t)
	d.waitFor(Prompt)
	d.out.mu.Lock()
	d.out.fail = "New mail:"
	d.out.mu.Unlock()
	b, done := arrival(41)
	d.box.arrivals <- b
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("a failed write was reported as written")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Done was not called")
	}
	d.quit()
}

func TestTwoInterruptsAbandonTheMessage(t *testing.T) {
	d := start(t)
	d.waitFor(Prompt)
	d.type_("m acme.dev.bob\n")
	d.waitFor("Kind (task): ")
	d.type_("task\n")
	d.waitFor("end with . on a line of its own")
	d.type_("half\n")
	d.intr <- struct{}{}
	d.waitFor("one more Ctrl-C abandons")
	d.intr <- struct{}{}
	d.waitFor("Message abandoned.")
	if len(d.box.sends) != 0 {
		t.Errorf("sent after an abandon: %+v", d.box.sends)
	}
	d.quit()
}

func TestInterruptsAcrossATypedLineStillAbandon(t *testing.T) {
	d := start(t)
	d.waitFor(Prompt)
	d.type_("m acme.dev.bob\n")
	d.waitFor("Kind (task): ")
	d.type_("task\n")
	d.waitFor("end with . on a line of its own")
	d.intr <- struct{}{}
	d.waitFor("one more Ctrl-C abandons")
	d.type_("half\n")
	d.intr <- struct{}{}
	d.waitFor("Message abandoned.")
	if len(d.box.sends) != 0 {
		t.Errorf("sent after an abandon: %+v", d.box.sends)
	}
	d.quit()
}

func TestListTypesEachAndReplyKeepsTheNumber(t *testing.T) {
	d := start(t)
	d.waitFor(Prompt)
	d.type_("2-4\n")
	d.waitFor("> body 4")
	d.type_("r 38\n")
	d.waitFor("Kind (task): ")
	d.type_("question\nthanks?\n.\n")
	d.waitFor("Mail sent (number 44 in acme.dev.bob's inbox)")
	d.type_("z\n")
	d.waitFor(`? unknown command "z" (type ? for help)`)
	d.type_("9\n")
	d.waitFor("? no message 9")
	d.quit()
	if got := d.box.read; len(got) < 4 || got[0] != 2 || got[1] != 3 || got[2] != 4 {
		t.Errorf("read %v", got)
	}
	if got := d.box.sends; len(got) != 1 || got[0] != (sent{"acme.dev.bob", "thanks?", "question", 38}) {
		t.Errorf("sends = %+v", got)
	}
}

func TestEndOfInputQuits(t *testing.T) {
	d := start(t)
	d.waitFor(Prompt)
	d.in.Close()
	select {
	case c := <-d.code:
		if c != 0 {
			t.Errorf("exit %d", c)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not return at end of input")
	}
}

func TestEveryOutputLineFitsWidth(t *testing.T) {
	d := start(t)
	d.waitFor(Prompt)
	d.type_("?\nh\nn\n" + strings.Repeat("z", 200) + "\n")
	d.waitFor("unknown command")
	d.quit()
	for _, l := range strings.Split(d.out.String(), "\n") {
		if width(l) > Width {
			t.Errorf("%d columns: %q", width(l), l)
		}
	}
}

func TestBadKindIsCaughtBeforeTheBody(t *testing.T) {
	d := start(t)
	d.waitFor(Prompt)
	d.type_("m acme.dev.bob\n")
	d.waitFor("Kind (task): ")
	d.type_("bogus\n")
	d.waitFor(`? unknown kind "bogus" (one of task, question, fyi)`)
	if strings.Contains(d.out.String(), "Message (end with") {
		t.Fatalf("asked for the body after a bad kind:\n%s", d.out.String())
	}
	d.type_("fyi\nhi\n.\n")
	d.waitFor("Mail sent")
	if got := d.box.sends; len(got) != 1 || got[0] != (sent{"acme.dev.bob", "hi", "fyi", 0}) {
		t.Errorf("sends = %+v", got)
	}
	d.quit()
}

func TestEndOfInputAtKindAbandons(t *testing.T) {
	d := start(t)
	d.waitFor(Prompt)
	d.type_("m acme.dev.bob\n")
	d.waitFor("Kind (task): ")
	d.in.Close()
	select {
	case <-d.code:
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not return")
	}
	if len(d.box.sends) != 0 || !strings.Contains(d.out.String(), "Message abandoned.") {
		t.Errorf("sends %+v, out:\n%s", d.box.sends, d.out.String())
	}
}

func TestWaitingMailIsAnnouncedBeforeTheFirstPrompt(t *testing.T) {
	f := newFake()
	f.waiting = true
	d := startWith(t, f)
	time.Sleep(50 * time.Millisecond)
	if strings.Contains(d.out.String(), "\n"+Prompt) {
		t.Fatalf("prompt drawn before the waiting mail:\n%s", d.out.String())
	}
	b, done := arrival(41)
	f.arrivals <- b
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	d.waitFor("\n" + Prompt)
	out := d.out.String()
	if i, j := strings.Index(out, "New mail:"), strings.Index(out, "\n"+Prompt); i < 0 || j < i {
		t.Fatalf("New mail: must come before the first prompt:\n%s", out)
	}
	d.quit()
}

func TestWaitingMailThatNeverComesStillReachesThePrompt(t *testing.T) {
	f := newFake()
	f.waiting = true
	d := startAfter(t, f, 100*time.Millisecond)
	d.waitFor("\n" + Prompt)
	d.quit()
}

func TestNoMailStartReachesThePromptAtOnce(t *testing.T) {
	d := startAfter(t, newFake(), 10*time.Second)
	d.waitFor("\n" + Prompt) // waitFor gives up after 2 s: far less than startWait
	d.quit()
}

func (d *drive) exitCode() int {
	d.t.Helper()
	select {
	case c := <-d.code:
		return c
	case <-time.After(2 * time.Second):
		d.t.Fatal("Run did not return")
	}
	return -1
}

func TestFailureWhileIdleExitsOne(t *testing.T) {
	d := start(t)
	d.waitFor(Prompt)
	d.box.failed <- errors.New("mail is no longer received (taken)")
	if c := d.exitCode(); c != 1 {
		t.Errorf("exit %d, want 1", c)
	}
	if !strings.Contains(d.out.String(), "mash-mail: mail is no longer received (taken)\n") {
		t.Errorf("no failure line in:\n%s", d.out.String())
	}
}

func TestFailureWithClosedArrivalsExitsOne(t *testing.T) {
	d := start(t)
	d.waitFor(Prompt)
	d.box.failed <- errors.New("mail is no longer received (lost)")
	close(d.box.arrivals)
	if c := d.exitCode(); c != 1 {
		t.Errorf("exit %d, want 1", c)
	}
	if strings.Contains(d.out.String(), "stopped arriving") {
		t.Errorf("said the soft line:\n%s", d.out.String())
	}
}

func TestFailureWhileComposingSendsNothing(t *testing.T) {
	d := start(t)
	d.waitFor(Prompt)
	d.type_("m acme.dev.bob\n")
	d.waitFor("Kind (task): ")
	d.type_("task\n")
	d.waitFor("end with .")
	d.box.failed <- errors.New("mail is no longer received (taken)")
	d.type_("hello\n.\n")
	if c := d.exitCode(); c != 1 {
		t.Errorf("exit %d, want 1", c)
	}
	d.box.mu.Lock()
	n := len(d.box.sends)
	d.box.mu.Unlock()
	if n != 0 {
		t.Errorf("sent %d messages after the failure", n)
	}
	if !strings.Contains(d.out.String(), "mash-mail: mail is no longer received") {
		t.Errorf("no failure line in:\n%s", d.out.String())
	}
}

func TestClosedArrivalsWithoutErrorQuitsOnlyOnRequest(t *testing.T) {
	d := start(t)
	d.waitFor(Prompt)
	close(d.box.arrivals)
	d.waitFor("Mail has stopped arriving")
	select {
	case c := <-d.code:
		t.Fatalf("loop ended on its own with %d", c)
	case <-time.After(100 * time.Millisecond):
	}
	d.quit()
}

func TestRetractedBatchIsDroppedAndNeverShown(t *testing.T) {
	d := start(t)
	d.waitFor(Prompt)
	d.type_("m acme.dev.bob\n")
	d.waitFor("Kind (task): ")
	b, done := arrival(45)
	took := make(chan struct{}, 4)
	b.Take = func() bool { took <- struct{}{}; return false } // the mailbox gave up on it
	go func() { d.box.arrivals <- b }()
	d.type_("\n")
	d.waitFor("end with . on a line of its own")
	d.type_("a long message\n.\n")
	d.waitFor("Mail sent")
	d.waitFor(Prompt)
	select {
	case <-took:
	case <-time.After(2 * time.Second):
		t.Fatal("the loop never asked whether the batch still stood")
	}
	time.Sleep(50 * time.Millisecond)
	if strings.Contains(d.out.String(), "New mail:") {
		t.Fatalf("a retracted batch was shown:\n%s", d.out.String())
	}
	select {
	case err := <-done:
		t.Fatalf("Done called for a retracted batch: %v", err)
	default:
	}
	if strings.HasSuffix(d.out.String(), Prompt+Prompt) {
		t.Errorf("a second prompt was drawn for the dropped batch:\n%s", d.out.String())
	}
	d.quit()
}

func TestNextWithNoCurrentTypesTheLowestMessage(t *testing.T) {
	d := start(t)
	d.waitFor(Prompt)
	d.type_("n\n")
	d.waitFor("Message 2\n")
	d.type_("n\n")
	d.waitFor("Message 3\n")
	d.box.mu.Lock()
	first := d.box.lists[0]
	d.box.mu.Unlock()
	if first != FromStart {
		t.Errorf("first n listed after %d, want FromStart", first)
	}
	d.quit()
}

func TestNextMovesPastARefusedEntry(t *testing.T) {
	f := newFake()
	f.refused = map[int]bool{3: true}
	d := startWith(t, f)
	d.waitFor(Prompt)
	d.type_("2\n")
	d.waitFor("Message 2\n")
	d.type_("n\n")
	d.waitFor("? message 3 was refused")
	d.type_("n\n")
	d.waitFor("Message 4\n")
	if n := strings.Count(d.out.String(), "message 3 was refused"); n != 1 {
		t.Errorf("refusal shown %d times:\n%s", n, d.out.String())
	}
	d.quit()
}

func TestInterruptBeforeTheFirstPromptIsDrained(t *testing.T) {
	f := newFake()
	pr, pw := io.Pipe()
	defer pw.Close()
	intr := make(chan struct{}, 4)
	intr <- struct{}{}
	out := &syncBuf{}
	go run(f, pr, out, intr, time.Second)
	d := &drive{t: t, out: out}
	d.waitFor(Prompt)
	time.Sleep(30 * time.Millisecond)
	if strings.Contains(out.String(), Prompt+"\n") {
		t.Errorf("the early Ctrl-C was taken as a command:\n%s", out.String())
	}
}

type goneBox struct{ *fakeBox }

func (g goneBox) Send(string, string, string, int) (Receipt, error) {
	return Receipt{}, &GoneError{Reason: "lease lost"}
}

func TestSendRefusedForALostLeaseExitsOne(t *testing.T) {
	pr, pw := io.Pipe()
	defer pw.Close()
	out := &syncBuf{}
	code := make(chan int, 1)
	go func() { code <- run(goneBox{newFake()}, pr, out, make(chan struct{}), time.Second) }()
	d := &drive{t: t, out: out, in: pw}
	d.waitFor(Prompt)
	d.type_("m acme.dev.bob\n\nhello\n.\n")
	select {
	case c := <-code:
		if c != 1 {
			t.Errorf("exit %d, want 1", c)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("did not exit")
	}
	if !strings.Contains(out.String(), "mash-mail: mail is no longer received (lease lost)\n") {
		t.Errorf("no failure line:\n%s", out.String())
	}
}
