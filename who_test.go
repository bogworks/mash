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
	"github.com/nats-io/nkeys"

	"github.com/bogworks/mash/internal/admin"
	"github.com/bogworks/mash/internal/config"
	"github.com/bogworks/mash/internal/delivery"
	"github.com/bogworks/mash/internal/endpoint"
	"github.com/bogworks/mash/internal/sap"
	"github.com/bogworks/mash/internal/sapsdk"
	"github.com/bogworks/mash/internal/store"
	"github.com/bogworks/mash/internal/testenv"
)

// answering holds the name of o with the core's endpoint and serves live prompts with on. Every endpoint it is to hear
// from must exist before.
func answering(t *testing.T, o Options, on func(*endpoint.Endpoint, endpoint.PromptEvent)) *endpoint.Endpoint {
	t.Helper()
	cfg, err := o.config()
	if err != nil {
		t.Fatal(err)
	}
	ep, err := endpoint.Open(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(ep.Close)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	name, description := delivery.ClaudeAgent(ep.Display())
	if err := ep.StartServiceAs(ctx, endpoint.Agent{Name: name, Description: description}, func(p endpoint.PromptEvent) { go on(ep, p) }); err != nil {
		t.Fatal(err)
	}
	return ep
}

func silent(*endpoint.Endpoint, endpoint.PromptEvent) {}

// registration is what a SAP service at the prompt subject of o's address says of itself, signed with o's own key and
// naming account (empty: the right one).
func (d *deployment) registration(t *testing.T, o Options, account string) (md map[string]string, subject string) {
	t.Helper()
	raw, err := config.ReadCredsFile(o.Credentials)
	if err != nil {
		t.Fatal(err)
	}
	if account == "" {
		account = d.env.Account
	}
	id, err := sapsdk.IdentityFromCredsAt(o.Credentials, raw)
	if err != nil {
		t.Fatal(err)
	}
	id.Account = account
	a := address(t, o.Address)
	s, err := a.Subjects()
	if err != nil {
		t.Fatal(err)
	}
	sig, err := id.IDSig(sap.AgentName, a.Owner, s.Prompt)
	if err != nil {
		t.Fatal(err)
	}
	return map[string]string{"agent": sap.AgentName, "owner": a.Owner, "user_nkey": id.User, "account": account,
		"id_sig": sig}, s.Prompt
}

// forged serves the registration of o. Its prompt endpoint is handle.
func (d *deployment) forged(t *testing.T, o Options, account string, handle func(*nats.Conn, micro.Request)) {
	t.Helper()
	md, subject := d.registration(t, o, account)
	nc := d.env.Conn(t, o.Credentials)
	svc, err := micro.AddService(nc, micro.Config{Name: sap.ServiceName, Version: "1.0.0", Metadata: md})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = svc.Stop() })
	if err := svc.AddEndpoint("prompt", micro.HandlerFunc(func(r micro.Request) { handle(nc, r) }),
		micro.WithEndpointSubject(subject)); err != nil {
		t.Fatal(err)
	}
	if err := nc.Flush(); err != nil {
		t.Fatal(err)
	}
}

// cutting is a proxy to the server that drops the connection, and takes no other, when the client sends a line that
// holds at.
func cutting(t *testing.T, url, at string) string {
	t.Helper()
	var mu sync.Mutex
	cut := false
	return "nats://" + listen(t, func(c net.Conn) {
		mu.Lock()
		defer mu.Unlock()
		if cut {
			_ = c.Close()
			return
		}
		s, err := net.Dial("tcp", strings.TrimPrefix(url, "nats://"))
		if err != nil {
			_ = c.Close()
			return
		}
		t.Cleanup(func() { _ = s.Close() })
		go func() {
			buf := make([]byte, 64<<10)
			var seen []byte
			for {
				n, err := c.Read(buf)
				seen = append(seen, buf[:n]...)
				if bytes.Contains(seen, []byte(at)) {
					mu.Lock()
					cut = true
					mu.Unlock()
				}
				seen = seen[max(0, len(seen)-len(at)):]
				mu.Lock()
				done := cut
				mu.Unlock()
				if !done {
					_, _ = s.Write(buf[:n])
				}
				if done || err != nil {
					_ = c.Close()
					_ = s.Close()
					return
				}
			}
		}()
		go func() {
			buf := make([]byte, 64<<10)
			for {
				n, err := s.Read(buf)
				if _, werr := c.Write(buf[:n]); err != nil || werr != nil {
					_ = c.Close()
					return
				}
			}
		}()
	})
}

func whoOK(t *testing.T, e *Endpoint) []Peer {
	t.Helper()
	p, err := e.Who(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestWho(t *testing.T) {
	d := start(t, testenv.Options{})
	a, _ := d.add(t, alice)
	b, _ := d.add(t, peer)
	d.add(t, "alice.dev.idle")
	d.add(t, bob) // another owner's: mash who does not list it
	answering(t, b, silent)
	e := openOK(t, a)

	want := []Peer{{Address: alice}, {Address: "alice.dev.idle"}, {Address: peer, Online: true}}
	if got := whoOK(t, e); !slices.Equal(got, want) {
		t.Fatalf("got %+v\nwant %+v", got, want)
	}

	// Added, described anew and removed since Open.
	d.add(t, "alice.dev.new")
	text := "the reviewer"
	if _, err := d.adm["alice"].SetMeta(context.Background(), address(t, peer),
		admin.MetaUpdate{Description: &text}); err != nil {
		t.Fatal(err)
	}
	if err := d.adm["alice"].Deprovision(context.Background(), address(t, "alice.dev.idle")); err != nil {
		t.Fatal(err)
	}
	want = []Peer{{Address: alice}, {Address: "alice.dev.new"}, {Address: peer, Description: text, Online: true}}
	if got := whoOK(t, e); !slices.Equal(got, want) {
		t.Fatalf("got %+v\nwant %+v", got, want)
	}

	// A record that is not usable is left out, as by mash who.
	kv := d.directory(t)
	if _, err := kv.Put(context.Background(), address(t, "alice.dev.new").Flat(), []byte("junk")); err != nil {
		t.Fatal(err)
	}
	if got := whoOK(t, e); len(got) != 2 || got[0].Address != alice || got[1].Address != peer {
		t.Fatalf("got %+v", got)
	}
}

// Only an answer that the checks of the mash command accept makes an endpoint online.
func TestWhoCountsOnlyVerifiedAnswers(t *testing.T) {
	d := start(t, testenv.Options{})
	a, _ := d.add(t, alice)
	b, _ := d.add(t, peer)
	c, _ := d.add(t, "alice.dev.other")
	other, err := nkeys.CreateAccount()
	if err != nil {
		t.Fatal(err)
	}
	account, err := other.PublicKey()
	if err != nil {
		t.Fatal(err)
	}
	d.forged(t, b, "", func(*nats.Conn, micro.Request) {})
	d.forged(t, c, account, func(*nats.Conn, micro.Request) {}) // signed, and not of the record's account
	nc := d.env.Conn(t, d.env.AdminCreds)
	s, err := address(t, alice).Subjects()
	if err != nil {
		t.Fatal(err)
	}
	unsigned, err := json.Marshal(micro.Info{Endpoints: []micro.EndpointInfo{{Name: "prompt", Subject: s.Prompt}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := nc.Subscribe("$SRV.INFO.agents", func(m *nats.Msg) { _ = m.Respond(unsigned) }); err != nil {
		t.Fatal(err)
	}
	if err := nc.Flush(); err != nil {
		t.Fatal(err)
	}
	want := []Peer{{Address: alice}, {Address: "alice.dev.other"}, {Address: peer, Online: true}}
	if got := whoOK(t, openOK(t, a)); !slices.Equal(got, want) {
		t.Fatalf("got %+v\nwant %+v", got, want)
	}
}

func TestWhoNoServer(t *testing.T) {
	t.Parallel()
	d := start(t, testenv.Options{})
	a, _ := d.add(t, alice)
	e := openOK(t, a)
	d.env.Shutdown()
	p, err := e.Who(within(t, time.Second))
	if p != nil {
		t.Errorf("got %+v", p)
	}
	wantKind(t, err, ErrUnreachable)
}

// The connection is lost after the directory was read: the list would say that everyone is offline.
func TestWhoConnectionLostAfterTheRead(t *testing.T) {
	t.Parallel()
	d := start(t, testenv.Options{})
	a, _ := d.add(t, alice)
	a.Servers = []string{cutting(t, d.env.URL, "$SRV.INFO.agents")}
	p, err := openOK(t, a).Who(context.Background())
	if p != nil {
		t.Errorf("got %+v", p)
	}
	wantKind(t, err, ErrUnreachable)
}

func TestWhoAndAskRefusedCredentials(t *testing.T) {
	t.Parallel()
	d := start(t, testenv.Options{})
	a, user := d.add(t, alice)
	d.add(t, peer)
	url, connections := counter(t, d.env.URL)
	a.Servers = []string{url}
	e := openOK(t, a)
	d.env.Revoke(t, user)
	for end := time.Now().Add(30 * time.Second); connections.Load() < 3; time.Sleep(50 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("%d connections", connections.Load())
		}
	}
	time.Sleep(200 * time.Millisecond) // for the client to read the second refusal
	_, err := e.Who(within(t, 500*time.Millisecond))
	wantKind(t, err, ErrCredentials)
	_, err = e.Ask(within(t, 500*time.Millisecond), peer, "x")
	wantKind(t, err, ErrCredentials)
}

func TestWhoContext(t *testing.T) {
	d := start(t, testenv.Options{})
	a, _ := d.add(t, alice)
	e := openOK(t, a)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := e.Who(ctx); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled: %v", err)
	}

	// Another Who runs: the wait for it ends with the context.
	e.whoTurn <- struct{}{}
	_, err := e.Who(within(t, 100*time.Millisecond))
	if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "waited for another Who") {
		t.Errorf("while another runs: %v", err)
	}
	<-e.whoTurn

	// Without a deadline, the configuration's call_timeout.
	short := a
	short.callTimeout = time.Nanosecond
	if _, err := openOK(t, short).Who(context.Background()); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("call_timeout: %v", err)
	}
}

// The caller's context ends while Who waits for the answers to who is online.
func TestWhoContextEndsWhileItAsks(t *testing.T) {
	d := start(t, testenv.Options{})
	a, _ := d.add(t, alice)
	e := openOK(t, a)
	// A subscriber that does not answer: the wait lasts the whole probe window.
	nc := d.env.Conn(t, d.env.AdminCreds)
	var onAsked atomic.Pointer[context.CancelFunc]
	if _, err := nc.Subscribe("$SRV.INFO.agents", func(*nats.Msg) {
		if f := onAsked.Load(); f != nil {
			(*f)()
		}
	}); err != nil {
		t.Fatal(err)
	}
	if err := nc.Flush(); err != nil {
		t.Fatal(err)
	}
	check := func(ctx context.Context, want error) {
		t.Helper()
		p, err := e.Who(ctx)
		if p != nil || !errors.Is(err, want) || errors.Is(err, ErrUnreachable) ||
			!strings.Contains(err.Error(), "while Who asked who is online") {
			t.Errorf("got %+v, %v; want %v", p, err, want)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	onAsked.Store(&cancel)
	check(ctx, context.Canceled)
	onAsked.Store(nil)
	check(within(t, 500*time.Millisecond), context.DeadlineExceeded)
}

// A context that has ended gives its own error, also while another Who runs.
func TestWhoContextEndedWhileAnotherRuns(t *testing.T) {
	d := start(t, testenv.Options{})
	a, _ := d.add(t, alice)
	e := openOK(t, a)
	e.whoTurn <- struct{}{}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := e.Who(ctx)
	if !errors.Is(err, context.Canceled) || strings.Contains(err.Error(), "another Who") {
		t.Errorf("%v", err)
	}
}

// call_timeout, not the caller, ends the wait for the answers.
func TestWhoCallTimeoutWhileItAsks(t *testing.T) {
	d := start(t, testenv.Options{})
	a, _ := d.add(t, alice)
	a.callTimeout = 500 * time.Millisecond
	e := openOK(t, a)
	// A subscriber that does not answer: the wait lasts the whole probe window.
	nc := d.env.Conn(t, d.env.AdminCreds)
	if _, err := nc.Subscribe("$SRV.INFO.agents", func(*nats.Msg) {}); err != nil {
		t.Fatal(err)
	}
	if err := nc.Flush(); err != nil {
		t.Fatal(err)
	}
	p, err := e.Who(context.Background())
	if p != nil || !errors.Is(err, context.DeadlineExceeded) || !errors.Is(err, ErrUnreachable) ||
		!strings.Contains(err.Error(), "waited for the answers") {
		t.Errorf("got %+v, %v", p, err)
	}
}

// What a flaky proxy does with a request for who is online.
const (
	passOn   = iota
	dropConn // drop the connection; the client can connect again at once
	loseReq  // the request reaches nobody
)

// flaky is two proxies to the server, so that the client's next connection is made without a wait. on says what
// becomes of the nth request for who is online.
func flaky(t *testing.T, url string, on func(n int32) int) []string {
	t.Helper()
	var n atomic.Int32
	serve := func(c net.Conn) {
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
				if bytes.HasPrefix(line, []byte("PUB $SRV.INFO.agents ")) {
					switch on(n.Add(1)) {
					case dropConn:
						err, line = net.ErrClosed, nil
					case loseReq:
						line = bytes.Replace(line, []byte(".agents "), []byte(".agentz "), 1)
					}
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
	}
	return []string{"nats://" + listen(t, serve), "nats://" + listen(t, serve)}
}

// cutThenLose cuts the first request and loses the later ones, for which a subscriber that does not answer stands, so
// that the wait lasts.
func (d *deployment) cutThenLose(t *testing.T) []string {
	t.Helper()
	nc := d.env.Conn(t, d.env.AdminCreds)
	if _, err := nc.Subscribe("$SRV.INFO.agentz", func(*nats.Msg) {}); err != nil {
		t.Fatal(err)
	}
	if err := nc.Flush(); err != nil {
		t.Fatal(err)
	}
	return flaky(t, d.env.URL, func(n int32) int {
		if n == 1 {
			return dropConn
		}
		return loseReq
	})
}

// The connection is lost and made again while Who or Ask waits: what was asked is asked again.
func TestWhoAndAskAfterAReconnect(t *testing.T) {
	d := start(t, testenv.Options{})
	a, _ := d.add(t, alice)
	b, _ := d.add(t, peer)
	answering(t, b, func(ep *endpoint.Endpoint, p endpoint.PromptEvent) { _ = ep.Reply(p.RequestID, p.Text, true) })
	once := func(n int32) int {
		if n == 1 {
			return dropConn
		}
		return passOn
	}

	o := a
	o.Servers = flaky(t, d.env.URL, once)
	e := openOK(t, o)
	want := []Peer{{Address: alice}, {Address: peer, Online: true}}
	if got := whoOK(t, e); !slices.Equal(got, want) {
		t.Errorf("got %+v", got)
	}
	if n := e.ep.Conn().Stats().Reconnects; n != 1 {
		t.Errorf("%d reconnects: nothing was tested", n)
	}

	o.Servers = flaky(t, d.env.URL, once)
	e = openOK(t, o)
	if got, err := e.Ask(context.Background(), peer, "echo"); err != nil || got != "echo" {
		t.Errorf("%q %v", got, err)
	}
	if n := e.ep.Conn().Stats().Reconnects; n != 1 {
		t.Errorf("%d reconnects: nothing was tested", n)
	}
}

func TestWhoAndAskWithNoTimeToAskAgain(t *testing.T) {
	d := start(t, testenv.Options{})
	a, _ := d.add(t, alice)
	b, _ := d.add(t, peer)
	answering(t, b, silent)
	check := func(err error) {
		t.Helper()
		if !errors.Is(err, ErrUnreachable) || !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrNotOnline) ||
			!strings.Contains(err.Error(), "no time to ask again") {
			t.Errorf("%v", err)
		}
	}
	// The first wait takes 2 s, so the context ends during the second.
	o := a
	o.Servers = d.cutThenLose(t)
	p, err := openOK(t, o).Who(within(t, 3*time.Second))
	if p != nil {
		t.Errorf("got %+v", p)
	}
	check(err)

	o.Servers = d.cutThenLose(t)
	_, err = openOK(t, o).Ask(within(t, 3*time.Second), peer, "x")
	check(err)
}

// A connection that is lost at every request: the asking ends.
func TestWhoWhenTheConnectionIsLostEveryTime(t *testing.T) {
	d := start(t, testenv.Options{})
	a, _ := d.add(t, alice)
	a.Servers = flaky(t, d.env.URL, func(int32) int { return dropConn })
	a.callTimeout = time.Minute
	p, err := openOK(t, a).Who(context.Background())
	if p != nil {
		t.Errorf("got %+v", p)
	}
	wantKind(t, err, ErrUnreachable)
	if !strings.Contains(err.Error(), everyTime) || strings.Contains(err.Error(), "no time") {
		t.Errorf("%v", err)
	}
}

// The connection drops during the question and the client, with one server, is not back when the wait for the answers
// ends: no new connection is counted then. Real timing: the wait is 2 s from before the drop, and the client waits at
// least 2 s after it.
func TestWhoAndAskDownAtTheEndOfTheQuestion(t *testing.T) {
	t.Parallel()
	d := start(t, testenv.Options{})
	a, _ := d.add(t, alice)
	b, _ := d.add(t, peer)
	answering(t, b, func(ep *endpoint.Endpoint, p endpoint.PromptEvent) { _ = ep.Reply(p.RequestID, p.Text, true) })
	once := func(n int32) int {
		if n == 1 {
			return dropConn
		}
		return passOn
	}

	o := a
	o.Servers = flaky(t, d.env.URL, once)[:1]
	want := []Peer{{Address: alice}, {Address: peer, Online: true}}
	e := openOK(t, o)
	if got, err := e.Who(context.Background()); err != nil || !slices.Equal(got, want) {
		t.Errorf("got %+v, %v", got, err)
	}
	if n := e.ep.Conn().Stats().Reconnects; n != 1 {
		t.Errorf("%d reconnects: nothing was tested", n)
	}

	o.Servers = flaky(t, d.env.URL, once)[:1]
	e = openOK(t, o)
	if got, err := e.Ask(context.Background(), peer, "echo"); err != nil || got != "echo" {
		t.Errorf("%q %v", got, err)
	}
	if n := e.ep.Conn().Stats().Reconnects; n != 1 {
		t.Errorf("%d reconnects: nothing was tested", n)
	}
}

// The context ends while the connection is down: the error is one line that says each thing once.
func TestWhoContextEndsWhileDown(t *testing.T) {
	t.Parallel()
	d := start(t, testenv.Options{})
	a, _ := d.add(t, alice)
	a.Servers = []string{cutting(t, d.env.URL, "$SRV.INFO.agents")}
	p, err := openOK(t, a).Who(within(t, time.Second))
	if p != nil {
		t.Errorf("got %+v", p)
	}
	wantKind(t, err, ErrUnreachable)
	if !errors.Is(err, context.DeadlineExceeded) || strings.Contains(err.Error(), "\n") ||
		strings.Count(err.Error(), context.DeadlineExceeded.Error()) > 1 {
		t.Errorf("%q", err)
	}
}

// On a closed Endpoint the error says so, whatever the context and the turn say.
func TestWhoClosedWithAnEndedContext(t *testing.T) {
	d := start(t, testenv.Options{})
	a, _ := d.add(t, alice)
	e := openOK(t, a)
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	for range 50 {
		if _, err := e.Who(ctx); !errors.Is(err, errClosed) {
			t.Fatalf("%v", err)
		}
	}
}

func TestWhoAndAskAtOnce(t *testing.T) {
	d := start(t, testenv.Options{})
	a, _ := d.add(t, alice)
	b, _ := d.add(t, peer)
	answering(t, b, func(ep *endpoint.Endpoint, p endpoint.PromptEvent) { _ = ep.Reply(p.RequestID, p.Text, true) })
	e := openOK(t, a)
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			if p, err := e.Who(context.Background()); err != nil || len(p) != 2 {
				t.Error(p, err)
			}
		})
		wg.Go(func() {
			if got, err := e.Ask(context.Background(), peer, "echo"); err != nil || got != "echo" {
				t.Error(got, err)
			}
		})
		wg.Go(func() {
			if _, err := e.Send(context.Background(), peer, "mail", SendOptions{}); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
}

func TestWhoAfterClose(t *testing.T) {
	d := start(t, testenv.Options{})
	a, _ := d.add(t, alice)
	e := openOK(t, a)
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Who(context.Background()); !errors.Is(err, errClosed) {
		t.Errorf("Who: %v", err)
	}
	if _, err := e.Ask(context.Background(), peer, "x"); !errors.Is(err, errClosed) {
		t.Errorf("Ask: %v", err)
	}
}

// directory is the directory bucket, as the administrator writes it.
func (d *deployment) directory(t *testing.T) jetstream.KeyValue {
	t.Helper()
	js, err := jetstream.New(d.env.Conn(t, d.env.AdminCreds))
	if err != nil {
		t.Fatal(err)
	}
	kv, err := js.KeyValue(context.Background(), store.DirectoryBucket)
	if err != nil {
		t.Fatal(err)
	}
	return kv
}
