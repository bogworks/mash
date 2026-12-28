package mash

import (
	"bytes"
	"context"
	"errors"
	"net"
	"runtime/pprof"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bogworks/mash/internal/endpoint"
	"github.com/bogworks/mash/internal/testenv"
)

// killer is a gate to the server that can end the client for good, with an -ERR that the client does not know.
type killer struct {
	url string

	mu     sync.Mutex
	client net.Conn
	whole  bool // what the client got last ended a line
	mark   string
	seen   chan struct{} // closed once the client has sent mark; from then on it hears nothing
	deaf   bool
}

func newKiller(t *testing.T, server string) *killer {
	t.Helper()
	k := &killer{}
	k.url = "nats://" + listen(t, func(client net.Conn) {
		s, err := net.Dial("tcp", strings.TrimPrefix(server, "nats://"))
		if err != nil {
			_ = client.Close()
			return
		}
		k.mu.Lock()
		k.client = client
		k.mu.Unlock()
		t.Cleanup(func() { _, _ = client.Close(), s.Close() })
		go func() {
			buf := make([]byte, 64<<10)
			for {
				n, err := s.Read(buf)
				if n > 0 {
					k.mu.Lock()
					if !k.deaf {
						_, _ = client.Write(buf[:n])
						k.whole = bytes.HasSuffix(buf[:n], []byte("\r\n"))
					}
					k.mu.Unlock()
				}
				if err != nil {
					_ = client.Close()
					return
				}
			}
		}()
		go func() {
			defer s.Close()
			buf := make([]byte, 64<<10)
			var tail []byte
			for {
				n, err := client.Read(buf)
				if err != nil {
					return
				}
				got := append(tail, buf[:n]...)
				k.mu.Lock()
				found := k.mark != "" && bytes.Contains(got, []byte(k.mark))
				if found {
					k.mark, k.deaf = "", true
					close(k.seen)
				}
				k.mu.Unlock()
				tail = append([]byte(nil), got[max(0, len(got)-64):]...)
				if _, err := s.Write(buf[:n]); err != nil {
					return
				}
			}
		}()
	})
	return k
}

// deafAt has the client hear nothing more once it has sent mark, and returns a channel that is closed then.
func (k *killer) deafAt(mark string) <-chan struct{} {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.mark, k.seen = mark, make(chan struct{})
	return k.seen
}

// kill sends the client the error and returns once it has closed and told so.
func (k *killer) kill(t *testing.T, e *Endpoint) {
	t.Helper()
	eventually(t, "a whole line at the client", func() bool {
		k.mu.Lock()
		defer k.mu.Unlock()
		if !k.whole {
			return false
		}
		_, err := k.client.Write([]byte("-ERR 'Maximum Payload Violation'\r\n"))
		return err == nil
	})
	select {
	case <-e.ep.Gone().Done():
	case <-time.After(time.Minute):
		t.Fatal("the client did not close")
	}
}

// goneRig is a program that holds its name behind a killer, with one mail taken and one prompt taken.
type goneRig struct {
	k      *killer
	e      *Endpoint
	other  *Endpoint
	mail   *Mail
	prompt *Prompt
}

func newGoneRig(t *testing.T) *goneRig {
	t.Helper()
	d := start(t, testenv.Options{})
	a, _ := d.add(t, alice)
	b, _ := d.add(t, peer)
	r := &goneRig{k: newKiller(t, d.env.URL), other: openOK(t, b)}
	holdOK(t, r.other)
	switchOn(t, r.other) // it takes prompts and answers none
	a.Servers = []string{r.k.url}
	r.e = openOK(t, a)
	holdOK(t, r.e)
	switchOn(t, r.e)
	sendOK(t, r.other, alice, "one", SendOptions{})
	r.mail = receiveOK(t, r.e)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() { _, _ = r.other.Ask(ctx, alice, "a question") }()
	r.prompt = nextOK(t, r.e)
	return r
}

// goneCalls are the methods that need the server.
var goneCalls = []struct {
	name string
	// What the client has sent once the call waits for the server; empty: it waits without sending.
	mark string
	// What the error also says when the call was under way, and when it was not run.
	under, after string
	call         func(*goneRig, context.Context) error
}{
	{"Send", "text-of-send", "", "", func(r *goneRig, ctx context.Context) error {
		_, err := r.e.Send(ctx, peer, "text-of-send", SendOptions{})
		return err
	}},
	{"Ask", "text-of-ask", mayHaveIt, "", func(r *goneRig, ctx context.Context) error {
		_, err := r.e.Ask(ctx, peer, "text-of-ask")
		return err
	}},
	{"Who", "$SRV.", "", "", func(r *goneRig, ctx context.Context) error {
		_, err := r.e.Who(ctx)
		return err
	}},
	{"Hold", "", "", "", func(r *goneRig, ctx context.Context) error { return r.e.Hold(ctx) }},
	{"Receive", "", "", "", func(r *goneRig, ctx context.Context) error {
		_, err := r.e.Receive(ctx)
		return err
	}},
	{"Fetch", "CONSUMER.INFO", "", "", func(r *goneRig, ctx context.Context) error {
		_, err := r.e.Fetch(ctx, 1)
		return err
	}},
	{"Confirm", "$JS.ACK.", "", "", func(r *goneRig, ctx context.Context) error { return r.e.Confirm(ctx, r.mail) }},
	{"NextPrompt", "", "", "", func(r *goneRig, ctx context.Context) error {
		_, err := r.e.NextPrompt(ctx)
		return err
	}},
	{"Answer", "text-of-answer", mayHave, "nothing was sent", func(r *goneRig, ctx context.Context) error {
		return r.prompt.Answer(ctx, "text-of-answer")
	}},
}

// saysGone checks an error of a call on an Endpoint whose client closed for good.
func saysGone(t *testing.T, err error, also string) {
	t.Helper()
	if err == nil {
		t.Fatal("no error")
	}
	s := err.Error()
	if errors.Is(err, ErrUnreachable) || !strings.Contains(s, "Close this Endpoint and Open a new one") ||
		!strings.Contains(s, "Maximum Payload Violation") || !strings.Contains(s, also) ||
		strings.Contains(s, "called again") {
		t.Errorf("unreachable %v: %q", errors.Is(err, ErrUnreachable), s)
	}
}

// returns is what call returned. Its context ends in an hour; the minute only ends a test that hangs.
func returns(t *testing.T, call func(context.Context) error, then func()) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Hour)
	t.Cleanup(cancel)
	out := make(chan error, 1)
	go func() { out <- call(ctx) }()
	then()
	select {
	case err := <-out:
		return err
	case <-time.After(time.Minute):
		t.Fatal("the call still waits")
		return nil
	}
}

// Every method that needs the server says, after the client closed for good, that only a new Endpoint helps.
func TestClientClosedForGood(t *testing.T) {
	t.Parallel()
	r := newGoneRig(t)
	r.k.kill(t, r.e)
	for _, c := range goneCalls {
		t.Run(c.name, func(t *testing.T) {
			err := returns(t, func(ctx context.Context) error { return c.call(r, ctx) }, func() {})
			saysGone(t, err, c.after)
		})
	}
	// The caller's own context, ended before the call, is the error as before.
	ended, cancel := context.WithCancel(context.Background())
	cancel()
	for _, c := range goneCalls {
		t.Run("ended context/"+c.name, func(t *testing.T) {
			err := c.call(r, ended)
			if !errors.Is(err, context.Canceled) || errors.Is(err, ErrUnreachable) ||
				strings.Contains(err.Error(), "called again") {
				t.Errorf("%v", err)
			}
		})
	}
	// After Close everything answers as for any closed Endpoint.
	if err := r.e.Close(); err != nil {
		t.Fatal(err)
	}
	for _, c := range goneCalls {
		t.Run("closed/"+c.name, func(t *testing.T) {
			if err := c.call(r, context.Background()); !errors.Is(err, errClosed) {
				t.Errorf("%v", err)
			}
		})
	}
}

// An answer to the call itself, which came just before the client closed for good, is not replaced by that.
func TestFinalAnswerStaysWhenTheClientHasClosed(t *testing.T) {
	t.Parallel()
	r := newGoneRig(t)
	bg := context.Background()
	final := map[string]error{
		"name held":         r.e.holdError(bg, &endpoint.LeaseHeldError{Host: "h"}),
		"name taken over":   r.e.lossError(&endpoint.LeaseLostError{Host: "h"}),
		"prompt answered":   r.e.answerError(bg, bg, &endpoint.NoOpenPromptError{RequestID: "x"}),
		"prompt refused":    r.e.askError(bg, peer, &endpoint.PromptRefusedError{Code: "503", Desc: "no"}),
		"mailbox suspended": apiErr(&endpoint.RecipientSuspendedError{To: peer}),
	}
	r.k.kill(t, r.e)
	for name, err := range final {
		if got := r.e.afterGone(bg, err); got != err {
			t.Errorf("%s: %v; want %v", name, got, err)
		}
	}
	saysGone(t, r.e.afterGone(bg, errors.New("mash: something else")), "")
}

// labelled reports whether a goroutine with the label call, or one that it started, is in function.
func labelled(t *testing.T, call, function string) bool {
	t.Helper()
	var all bytes.Buffer
	if err := pprof.Lookup("goroutine").WriteTo(&all, 1); err != nil {
		t.Fatal(err)
	}
	for _, stack := range strings.Split(all.String(), "\n\n") {
		if strings.Contains(stack, strconv.Quote(call)) && strings.Contains(stack, function) {
			return true
		}
	}
	return false
}

// The calls that wait when the client closes for good return then.
func TestClientClosesForGoodUnderACall(t *testing.T) {
	t.Parallel()
	// The function each of the calls that send nothing waits in.
	waitsIn := map[string]string{"Receive": "(*Receiver).Next+", "NextPrompt": "mash.(*Endpoint).nextPrompt+"}
	for _, c := range goneCalls {
		if c.mark == "" && waitsIn[c.name] == "" {
			continue // Hold of a held name does not wait
		}
		t.Run(c.name, func(t *testing.T) {
			r := newGoneRig(t)
			var sent <-chan struct{}
			if c.mark != "" {
				sent = r.k.deafAt(c.mark)
			}
			err := returns(t, func(ctx context.Context) (err error) {
				pprof.Do(ctx, pprof.Labels("call", t.Name()), func(ctx context.Context) { err = c.call(r, ctx) })
				return err
			}, func() {
				if sent == nil {
					eventually(t, "waiting", func() bool { return labelled(t, t.Name(), waitsIn[c.name]) })
				} else {
					select {
					case <-sent:
					case <-time.After(time.Minute):
						t.Fatal("nothing was sent")
					}
				}
				r.k.kill(t, r.e)
			})
			saysGone(t, err, c.under)
			var uncertain *UncertainError
			if c.name == "Send" && (!errors.As(err, &uncertain) || uncertain.Key == "") {
				t.Errorf("not uncertain, with a Key: %v", err)
			}
			if err := r.e.Close(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// A Hold that takes the name when the client closes for good returns then.
func TestClientClosesForGoodUnderHold(t *testing.T) {
	t.Parallel()
	d := start(t, testenv.Options{})
	a, _ := d.add(t, alice)
	k := newKiller(t, d.env.URL)
	a.Servers = []string{k.url}
	e := openOK(t, a)
	sent := k.deafAt("$KV.")
	saysGone(t, returns(t, e.Hold, func() {
		select {
		case <-sent:
		case <-time.After(time.Minute):
			t.Fatal("nothing was sent")
		}
		k.kill(t, e)
	}), "")
}
