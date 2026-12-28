package mash

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/nats-io/nats.go/micro"

	"github.com/bogworks/mash/internal/admin"
	"github.com/bogworks/mash/internal/endpoint"
	"github.com/bogworks/mash/internal/sap"
	"github.com/bogworks/mash/internal/store"
	"github.com/bogworks/mash/internal/testenv"
)

// askFails also checks the text, which is for a caller of this package.
func askFails(t *testing.T, e *Endpoint, ctx context.Context, to, text string, want error, says ...string) (string, error) {
	t.Helper()
	type res struct {
		answer string
		err    error
	}
	out := make(chan res, 1)
	go func() {
		a, err := e.Ask(ctx, to, text)
		out <- res{a, err}
	}()
	var r res
	select {
	case r = <-out:
	case <-time.After(30 * time.Second):
		t.Fatal("Ask did not end")
	}
	if r.err == nil {
		t.Fatalf("%q answered %q", to, r.answer)
	}
	if want == context.Canceled || want == context.DeadlineExceeded {
		if !errors.Is(r.err, want) {
			t.Fatalf("got %v, want %v", r.err, want)
		}
	} else {
		wantKind(t, r.err, want)
	}
	for _, s := range says {
		if !strings.Contains(r.err.Error(), s) {
			t.Errorf("%q does not say %q", r.err, s)
		}
	}
	return r.answer, r.err
}

// prompts is what arrives on the prompt subject of any endpoint, on the administrator's connection. Watch before Ask.
func (d *deployment) prompts(t *testing.T) *nats.Subscription {
	t.Helper()
	nc := d.env.Conn(t, d.env.AdminCreds)
	sub, err := nc.SubscribeSync("agents.prompt.>")
	if err != nil {
		t.Fatal(err)
	}
	if err := nc.Flush(); err != nil {
		t.Fatal(err)
	}
	if err := nc.LastError(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := sub.Unsubscribe(); err != nil {
			t.Error(err)
		}
	})
	d.watch = nc
	return sub
}

// arrived is how many requests reached sub, once the server has handled all that e sent.
func (d *deployment) arrived(t *testing.T, e *Endpoint, sub *nats.Subscription) int {
	t.Helper()
	if err := e.ep.Conn().Flush(); err != nil {
		t.Fatal(err)
	}
	if err := d.watch.Flush(); err != nil {
		t.Fatal(err)
	}
	n, _, err := sub.Pending()
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// notPublished checks that no prompt was published, and that the text does not say the other side may have one.
func (d *deployment) notPublished(t *testing.T, e *Endpoint, sub *nats.Subscription, err error) {
	t.Helper()
	if n := d.arrived(t, e, sub); n != 0 {
		t.Errorf("%q: %d prompts were published", err, n)
	}
	if strings.Contains(err.Error(), mayHaveIt) {
		t.Errorf("%q: nothing was published", err)
	}
}

func TestAsk(t *testing.T) {
	d := start(t, testenv.Options{})
	a, _ := d.add(t, alice)
	b, _ := d.add(t, peer)
	answering(t, b, func(ep *endpoint.Endpoint, p endpoint.PromptEvent) {
		_ = ep.Reply(p.RequestID, p.From+" asked "+p.Text[:min(len(p.Text), 5)], false)
		_ = ep.Reply(p.RequestID, "; done", true)
	})
	e := openOK(t, a)
	sent := d.prompts(t)
	for _, to := range []string{peer, "alice_dev_review"} {
		got, err := e.Ask(context.Background(), to, "hello")
		if err != nil || got != "alice_dev_design asked hello; done" {
			t.Errorf("%q %v", got, err)
		}
	}
	if _, err := e.Ask(context.Background(), peer, strings.Repeat("x", endpoint.MaxPromptBytes)); err != nil {
		t.Error(err)
	}
	if n := d.arrived(t, e, sent); n != 3 { // without this, notPublished could be watching nothing
		t.Errorf("%d prompts seen, want 3", n)
	}
}

func TestAskNamesTheArgument(t *testing.T) {
	d := start(t, testenv.Options{})
	a, _ := d.add(t, alice)
	d.add(t, peer)
	e := openOK(t, a)
	ctx := context.Background()
	const secret = "SUAIBDPBAUTWCWBKIO6XHQNINK5FWJW4OHLXC3HQ2KFE4PEJUA44CNHTC4"
	for _, to := range []string{"", "bob", "a.b.c.d"} {
		askFails(t, e, ctx, to, "x", nil, "the argument to")
	}
	if _, err := askFails(t, e, ctx, secret, "x", nil, "the argument to"); strings.Contains(err.Error(), secret) {
		t.Errorf("%q shows the value", err)
	}
	askFails(t, e, ctx, peer, "", nil, "the argument text is empty")
	askFails(t, e, ctx, peer, strings.Repeat("x", endpoint.MaxPromptBytes+1), ErrTooLarge, "Send")
}

func TestAskNobody(t *testing.T) {
	d := start(t, testenv.Options{})
	a, _ := d.add(t, alice)
	b, _ := d.add(t, peer)
	other, _ := d.add(t, "alice.dev.other")
	e := openOK(t, a)
	sent := d.prompts(t)

	_, err := askFails(t, e, context.Background(), "alice.dev.nobody", "x", ErrNoEndpoint, "alice.dev.nobody", "Who")
	d.notPublished(t, e, sent, err)
	_, err = askFails(t, e, context.Background(), peer, "x", ErrNotOnline, peer, "takes no prompts", "Send")
	d.notPublished(t, e, sent, err)
	// With no registration at all the server says so at once; with another's, the discovery waits.
	answering(t, other, silent)

	_, err = askFails(t, e, within(t, 300*time.Millisecond), peer, "x", context.DeadlineExceeded)
	if errors.Is(err, ErrNotOnline) {
		t.Errorf("%v: it did not wait long enough to know", err)
	}

	// The context ends the wait for the discovery: a good answer that comes after that is not waited for.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	md, subject := d.registration(t, b, "")
	late, err := json.Marshal(micro.Info{ServiceIdentity: micro.ServiceIdentity{Metadata: md},
		Endpoints: []micro.EndpointInfo{{Name: "prompt", Subject: subject}}})
	if err != nil {
		t.Fatal(err)
	}
	nc := d.env.Conn(t, b.Credentials)
	if _, err := nc.Subscribe("$SRV.INFO.agents", func(m *nats.Msg) {
		cancel()
		time.Sleep(200 * time.Millisecond) // for the wait to notice
		_ = m.Respond(late)
	}); err != nil {
		t.Fatal(err)
	}
	if err := nc.Flush(); err != nil {
		t.Fatal(err)
	}
	_, err = askFails(t, e, ctx, peer, "x", context.Canceled, "looked for "+peer)
	d.notPublished(t, e, sent, err)
}

// The key of the other side is replaced after this Endpoint first asked it.
func TestAskAfterTheKeyWasReplaced(t *testing.T) {
	d := start(t, testenv.Options{})
	a, _ := d.add(t, alice)
	b, old := d.add(t, peer)
	reply := func(ep *endpoint.Endpoint, p endpoint.PromptEvent) { _ = ep.Reply(p.RequestID, "yes", true) }
	first := answering(t, b, reply)
	e := openOK(t, a)
	if _, err := e.Ask(context.Background(), peer, "x"); err != nil {
		t.Fatal(err)
	}
	first.Close()
	creds, user := d.env.Mint(t, address(t, peer))
	if _, err := d.adm["alice"].SetUser(context.Background(), address(t, peer), d.env.Account, old, user); err != nil {
		t.Fatal(err)
	}
	b.Credentials = creds
	answering(t, b, reply)
	if got, err := e.Ask(context.Background(), peer, "x"); err != nil || got != "yes" {
		t.Errorf("%q %v", got, err)
	}
}

// The key of the other side is replaced and its record cannot be read: the record held would still accept the former
// holder, who still answers.
func TestAskWhenTheRecordCannotBeRead(t *testing.T) {
	d := start(t, testenv.Options{})
	a, _ := d.add(t, alice)
	b, old := d.add(t, peer)
	var lost atomic.Bool
	answering(t, b, func(ep *endpoint.Endpoint, p endpoint.PromptEvent) {
		if lost.Load() {
			t.Error("the former holder got the prompt")
		}
		_ = ep.Reply(p.RequestID, "yes", true)
	})
	a.Servers = []string{losing(t, d.env.URL, "."+address(t, peer).Flat()+" ", lost.Load)}
	a.callTimeout = 2 * time.Second
	e := openOK(t, a)
	if got, err := e.Ask(context.Background(), peer, "x"); err != nil || got != "yes" {
		t.Fatalf("%q %v", got, err)
	}
	_, user := d.env.Mint(t, address(t, peer))
	if _, err := d.adm["alice"].SetUser(context.Background(), address(t, peer), d.env.Account, old, user); err != nil {
		t.Fatal(err)
	}
	lost.Store(true)
	sent := d.prompts(t)

	_, err := askFails(t, e, context.Background(), peer, "x", ErrUnreachable, "reading the directory")
	d.notPublished(t, e, sent, err)
	t.Log(err)

	_, err = askFails(t, e, within(t, 500*time.Millisecond), peer, "x", context.DeadlineExceeded,
		"the context ended while Ask looked for "+peer)
	d.notPublished(t, e, sent, err)
	if errors.Is(err, ErrNotOnline) || errors.Is(err, ErrUnreachable) {
		t.Errorf("%v: the context ended", err)
	}
	t.Log(err)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	time.AfterFunc(500*time.Millisecond, cancel)
	_, err = askFails(t, e, ctx, peer, "x", context.Canceled, "the context ended while Ask looked for "+peer)
	d.notPublished(t, e, sent, err)
	t.Log(err)
}

// The directory is made again, numbering its records from the start, and the other side has a new key in it.
func TestAskAfterTheDirectoryWasMadeAgain(t *testing.T) {
	for _, readable := range []bool{true, false} {
		d := start(t, testenv.Options{})
		ctx := context.Background()
		a, _ := d.add(t, alice)
		b, _ := d.add(t, peer)
		for _, text := range []string{"one", "two"} { // the revision of the record goes up
			if _, err := d.adm["alice"].SetMeta(ctx, address(t, peer), admin.MetaUpdate{Description: &text}); err != nil {
				t.Fatal(err)
			}
		}
		reply := func(ep *endpoint.Endpoint, p endpoint.PromptEvent) { _ = ep.Reply(p.RequestID, "yes", true) }
		first := answering(t, b, reply)
		// Once lost is set, the first read of the record gets through and the next one does not.
		var lost atomic.Bool
		var reads atomic.Int32
		a.Servers = []string{losing(t, d.env.URL, "."+address(t, peer).Flat()+" ",
			func() bool { return lost.Load() && reads.Add(1) > 1 })}
		a.callTimeout = 2 * time.Second
		e := openOK(t, a)
		if got, err := e.Ask(ctx, peer, "x"); err != nil || got != "yes" {
			t.Fatalf("%q %v", got, err)
		}
		first.Close()

		kv := d.directory(t)
		records := map[string][]byte{}
		var before uint64
		for _, s := range []string{alice, peer} {
			v, err := kv.Get(ctx, address(t, s).Flat())
			if err != nil {
				t.Fatal(err)
			}
			records[s], before = v.Value(), v.Revision()
		}
		js, err := jetstream.New(d.env.Conn(t, d.env.AdminCreds))
		if err != nil {
			t.Fatal(err)
		}
		if err := js.DeleteKeyValue(ctx, store.DirectoryBucket); err != nil {
			t.Fatal(err)
		}
		if err := d.adm["alice"].Init(ctx); err != nil {
			t.Fatal(err)
		}
		creds, user := d.env.Mint(t, address(t, peer))
		var rec store.Record
		if err := json.Unmarshal(records[peer], &rec); err != nil {
			t.Fatal(err)
		}
		rec.User = user
		if records[peer], err = json.Marshal(rec); err != nil {
			t.Fatal(err)
		}
		kv, err = testenv.Directory(ctx, js) // signed, as mashctl writes
		if err != nil {
			t.Fatal(err)
		}
		after, err := kv.Put(ctx, address(t, peer).Flat(), records[peer])
		if err != nil {
			t.Fatal(err)
		}
		if after >= before {
			t.Fatalf("revision %d is not below %d: nothing is tested", after, before)
		}
		if _, err := kv.Put(ctx, address(t, alice).Flat(), records[alice]); err != nil {
			t.Fatal(err)
		}
		b.Credentials = creds
		answering(t, b, reply)

		if readable {
			if got, err := e.Ask(ctx, peer, "x"); err != nil || got != "yes" {
				t.Errorf("%q %v", got, err)
			}
			continue
		}
		sent := d.prompts(t)
		lost.Store(true)
		_, err = askFails(t, e, ctx, peer, "x", ErrUnreachable, "reading the directory")
		d.notPublished(t, e, sent, err)
		if n := reads.Load(); n < 2 {
			t.Errorf("%d reads of the record: it was not read again", n)
		}
	}
}

// losing is a proxy to the server that spoils each request whose line holds at and for which spoil says so, so that no
// answer to it comes. The connection stays up.
func losing(t *testing.T, url, at string, spoil func() bool) string {
	t.Helper()
	return "nats://" + listen(t, func(c net.Conn) {
		s, err := net.Dial("tcp", strings.TrimPrefix(url, "nats://"))
		if err != nil {
			_ = c.Close()
			return
		}
		t.Cleanup(func() { _ = s.Close() })
		go func() {
			r := bufio.NewReader(c)
			for {
				line, err := r.ReadBytes('\n')
				if bytes.Contains(line, []byte(at)) && spoil() {
					line = bytes.Replace(line, []byte("$JS.API.DIRECT.GET."), []byte("$JS.API.DIRECT.GEX."), 1)
				}
				if _, werr := s.Write(line); err != nil || werr != nil {
					_ = c.Close()
					_ = s.Close()
					return
				}
			}
		}()
		go func() {
			_, _ = io.Copy(c, s)
			_ = c.Close()
		}()
	})
}

func TestAskRefusedByTheServer(t *testing.T) {
	d := start(t, testenv.Options{})
	a, _ := d.add(t, alice)
	b, _ := d.add(t, peer)
	// alice may do all that an endpoint does, but send no prompt.
	p := *admin.Permissions(address(t, alice))
	n := len(p.Pub.Allow)
	p.Pub.Allow = slices.DeleteFunc(p.Pub.Allow, func(s string) bool { return strings.HasPrefix(s, "agents.prompt.") })
	if len(p.Pub.Allow) != n-1 {
		t.Fatalf("permissions %v", p.Pub.Allow)
	}
	creds, user := d.env.MintRaw(t, "alice", p)
	was, _, err := d.adm["alice"].UserOf(context.Background(), address(t, alice))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.adm["alice"].SetUser(context.Background(), address(t, alice), d.env.Account, was, user); err != nil {
		t.Fatal(err)
	}
	a.Credentials = creds
	answering(t, b, func(*endpoint.Endpoint, endpoint.PromptEvent) { t.Error("the prompt arrived") })
	_, err = askFails(t, openOK(t, a), context.Background(), peer, "x", ErrNotAllowed, "a prompt to "+peer)
	if strings.Contains(err.Error(), "mail") {
		t.Errorf("%q speaks of mail", err)
	}
}

func TestAskRefusedByTheOtherSide(t *testing.T) {
	d := start(t, testenv.Options{})
	a, _ := d.add(t, alice)
	b, _ := d.add(t, peer)
	d.forged(t, b, "", func(nc *nats.Conn, r micro.Request) {
		code, text := "500", "no \x1b[31mway"
		if string(r.Data()) == "long" {
			code, text = endpoint.PromptTooLargeCode, "shorter"
		}
		_ = nc.Publish(r.Reply(), []byte(`{"type":"response","data":"part"}`))
		m := nats.NewMsg(r.Reply())
		m.Header.Set("Nats-Service-Error-Code", code)
		m.Header.Set("Nats-Service-Error", text)
		_ = nc.PublishMsg(m)
	})
	e := openOK(t, a)
	got, err := askFails(t, e, context.Background(), peer, "x", nil, peer+" refused the prompt: 500", `no \x1b[31mway`)
	if got != "part" || strings.Contains(err.Error(), "\x1b") {
		t.Errorf("answer %q, error %q", got, err)
	}
	askFails(t, e, context.Background(), peer, "long", ErrTooLarge, "413 shorter")
}

// waiting is alice and a peer that sends a part of an answer to each prompt, then nothing; got says that it has one.
func waiting(t *testing.T, through func(*deployment) string) (*deployment, *Endpoint, <-chan struct{}) {
	t.Helper()
	d := start(t, testenv.Options{})
	a, _ := d.add(t, alice)
	b, _ := d.add(t, peer)
	got := make(chan struct{}, 1)
	answering(t, b, func(ep *endpoint.Endpoint, p endpoint.PromptEvent) {
		_ = ep.Reply(p.RequestID, "part", false)
		got <- struct{}{}
	})
	if through != nil {
		a.Servers = []string{through(d)}
	}
	return d, openOK(t, a), got
}

func TestAskCancelledWhileItWaits(t *testing.T) {
	t.Parallel()
	_, e, got := waiting(t, nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		<-got
		cancel()
	}()
	askFails(t, e, ctx, peer, "x", context.Canceled, mayHaveIt)
}

func TestAskDeadlineKeepsThePart(t *testing.T) {
	t.Parallel()
	_, e, _ := waiting(t, nil)
	// Long, so that the part is here before the deadline on a slow machine too.
	answer, _ := askFails(t, e, within(t, 8*time.Second), peer, "x", context.DeadlineExceeded, mayHaveIt)
	if answer != "part" {
		t.Errorf("answer %q", answer)
	}
}

func TestAskClosedWhileItWaits(t *testing.T) {
	t.Parallel()
	_, e, got := waiting(t, nil)
	go func() {
		<-got
		_ = e.Close()
	}()
	_, err := askFails(t, e, context.Background(), peer, "x", nil, mayHaveIt)
	if !errors.Is(err, errClosed) {
		t.Errorf("%v", err)
	}
}

func TestAskServerLost(t *testing.T) {
	t.Parallel()
	_, e, _ := waiting(t, func(d *deployment) string { return cutting(t, d.env.URL, "PUB agents.prompt.") })
	_, err := askFails(t, e, within(t, 5*time.Second), peer, "x", ErrUnreachable, mayHaveIt)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("%v", err)
	}
}

// The connection is lost between two pieces of an answer and is back before the last one: the end comes, and the piece
// sent meanwhile is gone. The pieces come from the core's service, and from one with a connection of its own.
func TestAskConnectionLostBetweenPieces(t *testing.T) {
	for _, forged := range []bool{false, true} {
		name := "the core's service"
		if forged {
			name = "another service"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			d := start(t, testenv.Options{})
			a, _ := d.add(t, alice)
			b, _ := d.add(t, peer)
			// send takes the next piece of the answer and has it at the server when it returns.
			prompted := make(chan func(piece string, last bool), 2)
			if forged {
				d.forged(t, b, "", func(nc *nats.Conn, r micro.Request) {
					reply := r.Reply()
					prompted <- func(piece string, last bool) {
						_ = nc.Publish(reply, []byte(`{"type":"response","data":"`+piece+`"}`))
						if last {
							_ = nc.Publish(reply, nil)
						}
						_ = nc.Flush()
					}
				})
			} else {
				answering(t, b, func(ep *endpoint.Endpoint, p endpoint.PromptEvent) {
					prompted <- func(piece string, last bool) {
						_ = ep.Reply(p.RequestID, piece, last)
						_ = ep.Conn().Flush()
					}
				})
			}
			g := newGate(t, d.env.URL)
			a.Servers = []string{g.url}
			e := openOK(t, a)
			type res struct {
				answer string
				err    error
			}
			out := make(chan res, 1)
			go func() {
				answer, err := e.Ask(within(t, 40*time.Second), peer, "x")
				out <- res{answer, err}
			}()
			var send func(string, bool)
			select {
			case send = <-prompted:
			case r := <-out:
				t.Fatalf("%q %v", r.answer, r.err)
			}
			send("a", false)
			time.Sleep(300 * time.Millisecond) // for the piece to arrive
			g.set(gateRefuses)
			eventually(t, "down", e.ep.Down)
			send("b", false)
			g.set(gateOpen)
			eventually(t, "up", func() bool { return !e.ep.Down() })
			if err := e.ep.Conn().Flush(); err != nil { // the server has the subscription again
				t.Fatal(err)
			}
			send("c", true)
			r := <-out
			wantKind(t, r.err, ErrUnreachable)
			if r.answer != "ac" || !strings.Contains(r.err.Error(), "part of the answer may be missing"+mayHaveIt) {
				t.Errorf("%q %v", r.answer, r.err)
			}
			if len(prompted) != 0 {
				t.Error("a second prompt")
			}
		})
	}
}

// The whole answer has come and the connection goes down for good before Prompt has returned: the answer is whole.
func TestAskConnectionLostAfterTheWholeAnswer(t *testing.T) {
	t.Parallel()
	d := start(t, testenv.Options{})
	a, _ := d.add(t, alice)
	b, _ := d.add(t, peer)
	sent := make(chan struct{}, 1)
	answering(t, b, func(ep *endpoint.Endpoint, p endpoint.PromptEvent) {
		_ = ep.Reply(p.RequestID, "whole", true)
		_ = ep.Conn().Flush()
		sent <- struct{}{}
	})
	g := newGate(t, d.env.URL)
	a.Servers = []string{g.url}
	e := openOK(t, a)
	var answer partial
	answer.mu.Lock() // holds Prompt at the piece, with the end behind it
	unlock := sync.OnceFunc(answer.mu.Unlock)
	defer unlock()
	ctx := within(t, 40*time.Second)
	out := make(chan error, 1)
	go func() { out <- e.prompt(ctx, sap.KeyOf(peer), "x", &answer) }()
	select {
	case <-sent:
	case err := <-out:
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond) // for the answer and its end to arrive
	g.set(gateRefuses)
	eventually(t, "down", e.ep.Down)
	unlock()
	if err := <-out; err != nil {
		t.Errorf("%v", err)
	}
	if got := answer.take(); got != "whole" {
		t.Errorf("answer %q", got)
	}
}

// The ends of a wait that a test with a server would take a minute to reach.
func TestAskErrors(t *testing.T) {
	d := start(t, testenv.Options{})
	a, _ := d.add(t, alice)
	e := openOK(t, a)
	silence := e.askError(context.Background(), peer,
		&endpoint.PromptSilentError{Wait: time.Minute, Err: nats.ErrTimeout})
	wantKind(t, silence, nil)
	if s := silence.Error(); !strings.Contains(s, "60 seconds") || !strings.Contains(s, mayHaveIt) {
		t.Errorf("%q", s)
	}
	gone := e.askError(context.Background(), peer,
		&endpoint.PromptSilentError{Wait: time.Minute, Err: nats.ErrNoResponders})
	wantKind(t, gone, ErrNotOnline)
	wantKind(t, e.askError(context.Background(), peer, nats.ErrMaxPayload), ErrTooLarge)

	ended, cancel := context.WithTimeout(context.Background(), 0)
	defer cancel()
	unsent := e.askError(ended, peer, &endpoint.PromptUnsentError{Err: ended.Err()})
	if s := unsent.Error(); !strings.Contains(s, "before Ask sent the prompt to "+peer) || strings.Contains(s, mayHaveIt) ||
		!errors.Is(unsent, context.DeadlineExceeded) || errors.Is(unsent, ErrUnreachable) {
		t.Errorf("%q", s)
	}
}

// A text that a receiver would read as SAP's envelope arrives as it was given.
func TestAskSendsAJSONTextAsItIs(t *testing.T) {
	d := start(t, testenv.Options{})
	a, _ := d.add(t, alice)
	b, _ := d.add(t, peer)
	answering(t, b, func(ep *endpoint.Endpoint, p endpoint.PromptEvent) { _ = ep.Reply(p.RequestID, p.Text, true) })
	e := openOK(t, a)
	sent := d.prompts(t)
	for _, text := range []string{`{"prompt":"x","id":1}`, "  \t\r\n {\"a\": \"<b> & \u2028\"}\n", "{ not JSON", "{",
		`{"attachments":[1]}`, "plain { text", "  plain\n"} {
		if got, err := e.Ask(context.Background(), peer, text); err != nil || got != text {
			t.Errorf("sent %q, got %q, %v", text, got, err)
		}
		if err := d.watch.Flush(); err != nil {
			t.Fatal(err)
		}
		m, err := sent.NextMsg(5 * time.Second)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(strings.TrimSpace(text), "{") && string(m.Data) != text {
			t.Errorf("%q went out as %q", text, m.Data)
		}
	}

	// The limit counts the envelope.
	const around = len(`{"prompt":""}`)
	fits := "{" + strings.Repeat("x", endpoint.MaxPromptBytes-around-1)
	if got, err := e.Ask(context.Background(), peer, fits); err != nil || got != fits {
		t.Errorf("%d bytes, %v", len(got), err)
	}
	askFails(t, e, context.Background(), peer, fits+"x", ErrTooLarge, "envelope", "Send")
	askFails(t, e, context.Background(), peer, "{\xff", nil, "UTF-8")
}

func TestAskNameRuleWhileTheConnectionIsDown(t *testing.T) {
	d := start(t, testenv.Options{})
	a, _ := d.add(t, alice)
	d.add(t, peer)
	a.nameRule = refusing(t, "review")
	e := openOK(t, a)
	d.env.Shutdown()
	for end := time.Now().Add(10 * time.Second); e.ep.Conn().IsConnected(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("still connected")
		}
	}
	_, err := askFails(t, e, within(t, time.Second), peer, "x", nil, "not here")
	if errors.Is(err, ErrUnreachable) {
		t.Errorf("%v", err)
	}
}

// The whole answer came and the client, asked whether the connection was lost, is held up as while it dials: the answer
// is not lost with that wait, and Ask does not wait for it for long. It says that a part may be missing, as nothing
// shows that the connection held.
func TestAskAWholeAnswerWithTheClientHeldUp(t *testing.T) {
	t.Parallel()
	d := start(t, testenv.Options{})
	a, _ := d.add(t, alice)
	b, _ := d.add(t, peer)
	var prompts atomic.Int32
	answering(t, b, func(ep *endpoint.Endpoint, p endpoint.PromptEvent) {
		prompts.Add(1)
		_ = ep.Reply(p.RequestID, "yes", true)
	})
	for _, ended := range []bool{true, false} {
		e := openOK(t, a)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		asked, open := make(chan time.Time, 1), make(chan struct{})
		defer close(open)
		e.beforeAskedAfter = func() {
			asked <- time.Now()
			if ended {
				cancel()
			}
			<-open
		}
		type res struct {
			answer string
			err    error
		}
		out := make(chan res, 1)
		go func() {
			answer, err := e.Ask(ctx, peer, "x")
			out <- res{answer, err}
		}()
		select {
		case r := <-out:
			wantKind(t, r.err, ErrUnreachable)
			if r.answer != "yes" || r.err == nil ||
				!strings.Contains(r.err.Error(), "part of the answer may be missing"+mayHaveIt) {
				t.Errorf("context ended %t: %q %v", ended, r.answer, r.err)
			}
			wantCutText(t, r.err, true)
		case <-time.After(10 * time.Second):
			t.Fatalf("context ended %t: Ask did not return", ended)
		}
		select {
		case at := <-asked:
			if took := time.Since(at); took > 3*time.Second {
				t.Errorf("context ended %t: Ask waited %v for the client", ended, took)
			}
		default:
			t.Errorf("context ended %t: the client was not asked, nothing was tested", ended)
		}
		if n := prompts.Swap(0); n != 1 {
			t.Errorf("context ended %t: the prompt arrived %d times", ended, n)
		}
	}
}
