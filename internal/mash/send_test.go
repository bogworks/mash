package mash

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nats-io/jwt/v2"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/nats-io/nkeys"

	"github.com/bogworks/mash/internal/endpoint"
	"github.com/bogworks/mash/internal/namerule"
	"github.com/bogworks/mash/internal/testenv"
)

// peer is a mailbox that alice may mail.
const peer = "alice.dev.review"

// stored is mail seq of the mailbox at s, as the server has it.
func (d *deployment) stored(t *testing.T, s string, seq uint64) *jetstream.RawStreamMsg {
	t.Helper()
	js, err := jetstream.New(d.env.Conn(t, d.env.AdminCreds))
	if err != nil {
		t.Fatal(err)
	}
	stream, err := js.Stream(context.Background(), address(t, s).InboxStream())
	if err != nil {
		t.Fatal(err)
	}
	m, err := stream.GetMsg(context.Background(), seq)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func sendOK(t *testing.T, e *Endpoint, to, text string, o SendOptions) uint64 {
	t.Helper()
	n, err := e.Send(context.Background(), to, text, o)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// sendFails also checks that the text is one for a caller of this package.
func sendFails(t *testing.T, e *Endpoint, to, text string, o SendOptions, want error, says ...string) error {
	t.Helper()
	_, err := e.Send(within(t, 10*time.Second), to, text, o)
	if err == nil {
		t.Fatalf("sent to %q", to)
	}
	wantKind(t, err, want)
	for _, s := range says {
		if !strings.Contains(err.Error(), s) {
			t.Errorf("%q does not say %q", err, s)
		}
	}
	if s := err.Error(); strings.Contains(s, "--") || strings.Contains(s, "send tool") {
		t.Errorf("%q names a part of the mash command", s)
	}
	return err
}

func TestSend(t *testing.T) {
	d := start(t, testenv.Options{})
	a, _ := d.add(t, alice)
	b, _ := d.add(t, peer)
	ae, be := openOK(t, a), openOK(t, b)

	first := sendOK(t, ae, peer, "hello", SendOptions{})
	m := d.stored(t, peer, first)
	if string(m.Data) != "hello" || m.Header.Get(endpoint.KindHeader) != "task" || m.Header.Get(endpoint.UrgentHeader) != "" {
		t.Errorf("stored %q %v", m.Data, m.Header)
	}
	mine := sendOK(t, be, "alice_dev_design", "to forward", SendOptions{}) // the flat form
	n := sendOK(t, ae, peer, "all", SendOptions{Kind: Question, Urgent: true, InReplyTo: first, Forwards: mine, Key: "k1"})
	m = d.stored(t, peer, n)
	if m.Header.Get(endpoint.KindHeader) != "question" || m.Header.Get(endpoint.UrgentHeader) == "" ||
		m.Header.Get(endpoint.InReplyToHeader) == "" || m.Header.Get(endpoint.ViaHeader) == "" {
		t.Errorf("headers %v", m.Header)
	}
	if again := sendOK(t, ae, peer, "all", SendOptions{Key: "k1"}); again != n {
		t.Errorf("a second send with the Key stored %d, the first %d", again, n)
	}

	cfg, err := a.config()
	if err != nil {
		t.Fatal(err)
	}
	holder, err := endpoint.Open(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(holder.Close)

	var mu sync.Mutex
	var got []uint64
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			n, err := ae.Send(context.Background(), peer, "at once", SendOptions{InReplyTo: first})
			if err != nil {
				t.Error(err)
			}
			mu.Lock()
			defer mu.Unlock()
			got = append(got, n)
		}()
	}
	wg.Wait()
	slices.Sort(got)
	if len(slices.Compact(got)) != 8 {
		t.Errorf("numbers %v", got)
	}
}

func TestSendNamesTheArgument(t *testing.T) {
	d := start(t, testenv.Options{})
	a, _ := d.add(t, alice)
	d.add(t, peer)
	e := openOK(t, a)

	const secret = "SUAIBDPBAUTWCWBKIO6XHQNINK5FWJW4OHLXC3HQ2KFE4PEJUA44CNHTC4"
	for _, to := range []string{"", "bob", "a.b.c.d"} {
		sendFails(t, e, to, "x", SendOptions{}, nil, "the argument to")
	}
	if err := sendFails(t, e, secret, "x", SendOptions{}, nil, "the argument to"); strings.Contains(err.Error(), secret) {
		t.Errorf("%q shows the value", err)
	}
	for _, key := range []string{"a b", strings.Repeat("k", endpoint.MaxSendIDLen+1)} {
		sendFails(t, e, peer, "x", SendOptions{Key: key}, nil, "SendOptions.Key")
	}
	sendFails(t, e, peer, "x", SendOptions{Kind: "nope"}, nil, "SendOptions.Kind")
	sendFails(t, e, peer, "", SendOptions{}, nil, "the argument text")
	sendFails(t, e, peer, "x", SendOptions{Forwards: 99}, nil, "SendOptions.Forwards", "not in this mailbox")
	unsigned, err := d.adm["alice"].PublishMail(context.Background(), address(t, alice), nats.Header{}, []byte("x"))
	if err != nil {
		t.Fatal(err)
	}
	sendFails(t, e, peer, "x", SendOptions{Forwards: unsigned}, nil, "SendOptions.Forwards", "names no sender")
}

func TestSendRefused(t *testing.T) {
	d := start(t, testenv.Options{})
	o, _ := d.add(t, alice)
	d.add(t, peer)
	d.add(t, bob) // another owner's: alice may not mail it
	e := openOK(t, o)

	sendFails(t, e, "alice.dev.nobody", "x", SendOptions{}, ErrNoEndpoint, "alice.dev.nobody", "Who")
	sendFails(t, e, bob, "x", SendOptions{Key: "k-refused"}, ErrNotAllowed, "may still have been stored", `"k-refused"`)
	sendFails(t, e, peer, strings.Repeat("x", 1<<20), SendOptions{}, ErrTooLarge, "file")
}

func TestSendSuspendedAndServerLimit(t *testing.T) {
	d := start(t, testenv.Options{MaxPayload: 16 << 10})
	a, _ := d.add(t, alice)
	d.add(t, peer)
	e := openOK(t, a)
	sendFails(t, e, peer, strings.Repeat("x", 16<<10), SendOptions{}, ErrTooLarge, "16384")
	if _, err := d.adm["alice"].Suspend(context.Background(), address(t, peer)); err != nil {
		t.Fatal(err)
	}
	sendFails(t, e, peer, "x", SendOptions{}, nil, "takes no mail at the moment")
}

// cut is alice, opened through a proxy that passes nothing back once a mail for peer is published, so the server stores
// it and alice never hears of that.
func cut(t *testing.T) (*deployment, Options, *testenv.AckDropProxy) {
	t.Helper()
	d := start(t, testenv.Options{})
	a, _ := d.add(t, alice)
	d.add(t, peer)
	proxy := testenv.NewAckDropProxy(t, d.env.URL, address(t, peer).MailSubject())
	through := a
	through.Servers = []string{proxy.URL()}
	return d, through, proxy
}

func uncertain(t *testing.T, err error, is error) string {
	t.Helper()
	var u *UncertainError
	if !errors.As(err, &u) {
		t.Fatalf("got %v, want an UncertainError", err)
	}
	if u.Key == "" || (is != nil && !errors.Is(err, is)) {
		t.Fatalf("Key %q, error %v, want %v", u.Key, err, is)
	}
	return u.Key
}

// sending runs Send with ctx through a proxy that has cut, and returns once the mail is published.
func sending(t *testing.T, ctx context.Context, e *Endpoint, proxy *testenv.AckDropProxy) <-chan error {
	t.Helper()
	out := make(chan error, 1)
	go func() {
		_, err := e.Send(ctx, peer, "x", SendOptions{})
		out <- err
	}()
	for end := time.Now().Add(5 * time.Second); proxy.Dropped() == 0; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("nothing was published")
		}
	}
	return out
}

func result(t *testing.T, out <-chan error) error {
	t.Helper()
	select {
	case err := <-out:
		return err
	case <-time.After(10 * time.Second):
		t.Fatal("Send did not end")
		return nil
	}
}

func TestSendDeadline(t *testing.T) {
	t.Parallel()
	d, o, _ := cut(t)
	e := openOK(t, o)
	_, err := e.Send(within(t, time.Second), peer, "once", SendOptions{})
	key := uncertain(t, err, context.DeadlineExceeded)

	direct := o
	direct.Servers = []string{d.env.URL}
	n := sendOK(t, openOK(t, direct), peer, "once", SendOptions{Key: key})
	if n != 1 {
		t.Errorf("the send with the Key of the error stored number %d, want the one of the first", n)
	}
}

func TestSendWithoutDeadline(t *testing.T) {
	t.Parallel()
	_, o, _ := cut(t)
	o.callTimeout = time.Second
	e := openOK(t, o)
	began := time.Now()
	_, err := e.Send(context.Background(), peer, "x", SendOptions{})
	uncertain(t, err, context.DeadlineExceeded)
	if took := time.Since(began); took > 4*time.Second {
		t.Errorf("call_timeout of 1s: Send took %v", took)
	}
}

func TestSendCancelled(t *testing.T) {
	t.Parallel()
	_, o, proxy := cut(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	out := sending(t, ctx, openOK(t, o), proxy)
	cancel()
	uncertain(t, result(t, out), context.Canceled)
}

func TestSendDuringAndAfterClose(t *testing.T) {
	t.Parallel()
	_, o, proxy := cut(t)
	e := openOK(t, o)
	out := sending(t, context.Background(), e, proxy)
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}
	uncertain(t, result(t, out), nil)

	_, err := e.Send(context.Background(), peer, "x", SendOptions{})
	if !errors.Is(err, errClosed) {
		t.Errorf("after Close: %v", err)
	}
}

func TestSendNoServer(t *testing.T) {
	t.Parallel()
	d := start(t, testenv.Options{})
	a, _ := d.add(t, alice)
	d.add(t, peer)
	e := openOK(t, a)
	d.env.Shutdown()
	_, err := e.Send(within(t, time.Second), peer, "x", SendOptions{})
	wantKind(t, err, ErrUnreachable)
}

// The connection's errors that a test with a server does not reach.
func TestSendConnectionErrors(t *testing.T) {
	publish := func(err error) error { return &endpoint.PublishError{To: peer, Key: "k", Err: err} }
	for _, err := range []error{nats.ErrConnectionClosed, nats.ErrDisconnected, jetstream.ErrInvalidJSAck} {
		uncertain(t, apiErr(publish(err)), err)
	}
	for _, err := range []error{nats.ErrReconnectBufExceeded, nats.ErrConnectionReconnecting} {
		wantKind(t, apiErr(publish(err)), ErrUnreachable)
	}
	wantKind(t, apiErr(publish(&jetstream.APIError{Description: "no"})), nil)
	wantKind(t, apiErr(&endpoint.RelayOriginError{Seq: 1, Cause: nats.ErrConnectionClosed}), ErrUnreachable)
}

// counter forwards to the server at url and counts the connections made through it.
func counter(t *testing.T, url string) (string, *atomic.Int32) {
	t.Helper()
	var n atomic.Int32
	addr := listen(t, func(c net.Conn) {
		n.Add(1)
		s, err := net.Dial("tcp", strings.TrimPrefix(url, "nats://"))
		if err != nil {
			_ = c.Close()
			return
		}
		t.Cleanup(func() { _ = s.Close() })
		pipe := func(to, from net.Conn) {
			_, _ = io.Copy(to, from)
			_ = to.Close()
		}
		go pipe(s, c)
		go pipe(c, s)
	})
	return "nats://" + addr, &n
}

// refusing is a name rule that refuses the instance name.
func refusing(t *testing.T, instance string) *namerule.Rule {
	t.Helper()
	path := filepath.Join(t.TempDir(), "rule.json")
	writeFile(t, path, []byte(`{"version":1,"rules":[{"id":"r","match":{"instance":{"is":"`+instance+
		`"}},"message":"not here"}]}`))
	r, err := namerule.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// The server refuses the credentials more than once, and the endpoint still comes back with a renewed file.
func TestSendAfterRenewedCredentials(t *testing.T) {
	t.Parallel()
	d := start(t, testenv.Options{})
	a, user := d.add(t, alice)
	d.add(t, peer)
	url, connections := counter(t, d.env.URL)
	a.Servers = []string{url}
	a.nameRule = refusing(t, "barred")
	e := openOK(t, a)

	revoked := time.Now()
	d.env.RevokeAt(t, user, revoked)
	// Two refused attempts: the client's own rule would close the connection for good here.
	for end := time.Now().Add(30 * time.Second); connections.Load() < 3; time.Sleep(50 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("%d connections", connections.Load())
		}
	}
	time.Sleep(200 * time.Millisecond) // for the client to read the second refusal
	_, err := e.Send(within(t, 500*time.Millisecond), peer, "x", SendOptions{})
	wantKind(t, err, ErrCredentials)
	// An error that is not about reaching the server stays what it is.
	sendFails(t, e, "alice.dev.barred", "x", SendOptions{}, nil, "name rule")

	raw, err := os.ReadFile(a.Credentials)
	if err != nil {
		t.Fatal(err)
	}
	kp, err := jwt.ParseDecoratedNKey(raw)
	if err != nil {
		t.Fatal(err)
	}
	seed, err := kp.Seed()
	if err != nil {
		t.Fatal(err)
	}
	renewed, err := jwt.FormatUserConfig(d.env.Reissue(t, a.Credentials, "alice", revoked.Unix()+2), seed)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, a.Credentials, renewed)

	for end := time.Now().Add(30 * time.Second); ; time.Sleep(200 * time.Millisecond) {
		_, err := e.Send(within(t, time.Second), peer, "back", SendOptions{})
		if err == nil {
			return
		}
		if time.Now().After(end) {
			t.Fatalf("still %v", err)
		}
	}
}

func TestOpenSeedOfAnotherUser(t *testing.T) {
	d := start(t, testenv.Options{})
	o, _ := d.add(t, alice)
	raw, err := os.ReadFile(o.Credentials)
	if err != nil {
		t.Fatal(err)
	}
	kp, err := jwt.ParseDecoratedNKey(raw)
	if err != nil {
		t.Fatal(err)
	}
	own, err := kp.Seed()
	if err != nil {
		t.Fatal(err)
	}
	other, err := nkeys.CreateUser()
	if err != nil {
		t.Fatal(err)
	}
	seed, err := other.Seed()
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, o.Credentials, bytes.Replace(raw, own, seed, 1))
	o.Servers = []string{"nats://" + closedAddr(t)} // the file alone is what fails
	openFails(t, context.Background(), o, ErrCredentials)
}

// The endpoint is removed after this one last read its record: the mail is published once and the error says that
// there is no such endpoint. Where the record cannot be read, or is still there, the error is as before.
func TestSendToARemovedEndpoint(t *testing.T) {
	d := start(t, testenv.Options{})
	ctx := context.Background()
	a, _ := d.add(t, alice)
	d.add(t, peer)
	d.add(t, "alice.dev.other")
	var lost atomic.Bool
	var published atomic.Int32
	subjects, err := address(t, peer).Subjects()
	if err != nil {
		t.Fatal(err)
	}
	counted := losing(t, d.env.URL, "PUB "+subjects.Mail+" ", func() bool { published.Add(1); return false })
	a.Servers = []string{losing(t, counted, "."+address(t, peer).Flat()+" ", lost.Load)}
	a.callTimeout = 2 * time.Second
	e := openOK(t, a)
	for _, to := range []string{peer, "alice.dev.other"} {
		if _, err := e.Send(ctx, to, "x", SendOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	// Who reads the directory, which is then held: without it a send reads the record each time.
	whoOK(t, e)
	if _, err := d.adm["alice"].Suspend(ctx, address(t, "alice.dev.other")); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Send(ctx, "alice.dev.other", "x", SendOptions{}); errors.Is(err, ErrNoEndpoint) ||
		err == nil || !strings.Contains(err.Error(), "takes no mail") {
		t.Errorf("suspended: %v", err)
	}
	if err := d.adm["alice"].Deprovision(ctx, address(t, peer)); err != nil {
		t.Fatal(err)
	}

	lost.Store(true)
	published.Store(0)
	if _, err := e.Send(ctx, peer, "x", SendOptions{}); errors.Is(err, ErrNoEndpoint) ||
		err == nil || !strings.Contains(err.Error(), "takes no mail") {
		t.Errorf("record not readable: %v", err)
	}
	lost.Store(false)

	// The client itself tries a publish that no stream answered again, so the count is compared with that of the send
	// above, which this package does not look into further.
	once := published.Swap(0)
	_, err = e.Send(ctx, peer, "x", SendOptions{})
	wantKind(t, err, ErrNoEndpoint)
	if n := published.Load(); once == 0 || n != once {
		t.Errorf("%d publishes, want %d", n, once)
	}
}
