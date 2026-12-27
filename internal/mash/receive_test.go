package mash

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net"
	"os"
	"os/exec"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/nats-io/jwt/v2"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/nats-io/nkeys"

	"github.com/bogworks/mash/internal/endpoint"
	"github.com/bogworks/mash/internal/sap"
	"github.com/bogworks/mash/internal/sapsdk"
	"github.com/bogworks/mash/internal/store"
	"github.com/bogworks/mash/internal/testenv"
)

// line is a proxy to the server that can be cut until it is healed.
type line struct {
	url  string
	mu   sync.Mutex
	down bool
	open []net.Conn
}

func newLine(t *testing.T, url string) *line {
	t.Helper()
	l := &line{}
	l.url = "nats://" + listen(t, func(c net.Conn) {
		l.mu.Lock()
		defer l.mu.Unlock()
		if l.down {
			_ = c.Close()
			return
		}
		s, err := net.Dial("tcp", strings.TrimPrefix(url, "nats://"))
		if err != nil {
			_ = c.Close()
			return
		}
		l.open = append(l.open, c, s)
		pipe := func(to, from net.Conn) {
			_, _ = io.Copy(to, from)
			_ = to.Close()
		}
		go pipe(s, c)
		go pipe(c, s)
	})
	t.Cleanup(l.cut)
	return l
}

func (l *line) cut() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.down = true
	for _, c := range l.open {
		_ = c.Close()
	}
	l.open = nil
}

func (l *line) heal() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.down = false
}

type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuf) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// inbox is what the server says of the mailbox at address.
func (d *deployment) inbox(t *testing.T, s string) (jetstream.JetStream, *jetstream.ConsumerInfo) {
	t.Helper()
	js, err := jetstream.New(d.env.Conn(t, d.env.AdminCreds))
	if err != nil {
		t.Fatal(err)
	}
	c, err := js.Consumer(context.Background(), address(t, s).InboxStream(), store.Consumer)
	if err != nil {
		t.Fatal(err)
	}
	return js, c.CachedInfo()
}

// unconfirmed is the server's count of alice's mail that nobody has confirmed.
func (d *deployment) unconfirmed(t *testing.T) int {
	t.Helper()
	_, ci := d.inbox(t, alice)
	return ci.NumAckPending + int(ci.NumPending)
}

// ackWait shortens how long the server waits before it sends alice's unconfirmed mail again.
func (d *deployment) ackWait(t *testing.T, wait time.Duration) {
	t.Helper()
	js, ci := d.inbox(t, alice)
	cfg := ci.Config
	cfg.AckWait = wait
	if _, err := js.UpdateConsumer(context.Background(), address(t, alice).InboxStream(), cfg); err != nil {
		t.Fatal(err)
	}
}

func receiveOK(t *testing.T, e *Endpoint) *Mail {
	t.Helper()
	m, err := e.Receive(within(t, 15*time.Second))
	if err != nil {
		t.Fatalf("Receive: %v", err)
	}
	return m
}

func confirmOK(t *testing.T, e *Endpoint, m *Mail) {
	t.Helper()
	if err := e.Confirm(within(t, 15*time.Second), m); err != nil {
		t.Fatalf("Confirm #%d: %v", m.Number, err)
	}
}

func nothingWaits(t *testing.T, e *Endpoint) {
	t.Helper()
	got, err := e.Fetch(within(t, 10*time.Second), 10)
	if err != nil || len(got) != 0 {
		t.Fatalf("Fetch: %d mails, %v; want none", len(got), err)
	}
}

// saidNothingInternal checks that err's text has none of the core's names.
func saidNothingInternal(t *testing.T, err error) {
	t.Helper()
	for _, s := range []string{"lease", "consumer", "stream"} {
		if err != nil && strings.Contains(err.Error(), s) {
			t.Errorf("%q says %q", err, s)
		}
	}
}

// An error that the server answered with is not told as no answer.
func TestReceiveErrorSaysWhatTheServerSaid(t *testing.T) {
	_, a, _, _ := holdPair(t)
	e := openOK(t, a)
	said := &jetstream.APIError{Code: 503, ErrorCode: 10008, Description: "system temporarily unavailable"}
	for _, c := range []struct {
		name string
		err  error
		want string
	}{
		{"an answer", fmt.Errorf("mash: inbox: %w", said),
			"mash: the server answered with an error while Fetch asked for mail: system temporarily unavailable; try again"},
		{"no answer", fmt.Errorf("mash: inbox: %w", context.DeadlineExceeded),
			"mash: the server did not answer while Fetch asked for mail; try again"},
	} {
		got := e.receiveError(context.Background(), context.Background(), c.err, "Fetch asked for mail")
		if got.Error() != c.want || !errors.Is(got, c.err) {
			t.Errorf("%s: %v, want %q", c.name, got, c.want)
		}
	}
	var api *jetstream.APIError
	if got := e.receiveError(context.Background(), context.Background(), said, "Fetch asked for mail"); !errors.As(got, &api) || api != said {
		t.Errorf("errors.As finds %v", api)
	}
}

func TestReceiveEveryField(t *testing.T) {
	_, a, _, other := holdPair(t)
	e := openOK(t, a)
	holdOK(t, e)
	began := time.Now().Add(-time.Second)

	// A mail of alice in the other's mailbox, to be passed back.
	theirs := sendOK(t, e, peer, "origin", SendOptions{})
	mine := sendOK(t, other, alice, "plain", SendOptions{})
	plain := receiveOK(t, e)
	urgent := sendOK(t, other, alice, "now", SendOptions{Urgent: true, Kind: Blocker})
	got := []*Mail{plain, receiveOK(t, e)}
	reply := sendOK(t, other, alice, "answer", SendOptions{InReplyTo: theirs, Kind: Result})
	got = append(got, receiveOK(t, e))
	forwarded := sendOK(t, other, alice, "see this", SendOptions{Forwards: theirs, Kind: FYI})
	got = append(got, receiveOK(t, e))

	want := []Mail{
		{Number: mine, Kind: Task, Text: "plain"},
		{Number: urgent, Kind: Blocker, Urgent: true, Text: "now"},
		{Number: reply, Kind: Result, InReplyTo: theirs, Text: "answer"},
		{Number: forwarded, Kind: FYI, Forwarded: &Origin{From: alice, Number: theirs}, Text: "see this"},
	}
	for i, m := range got {
		w := want[i]
		if m.Number != w.Number || m.Key == "" || m.From != peer ||
			m.Trust != TrustVerified || m.Kind != w.Kind || m.Urgent != w.Urgent || m.Text != w.Text ||
			m.InReplyTo != w.InReplyTo || !reflect.DeepEqual(m.Forwarded, w.Forwarded) {
			t.Errorf("mail %d: %+v (forwarded %+v), want %+v", i, *m, m.Forwarded, w)
		}
		if m.Time.Before(began) || m.Time.After(time.Now().Add(time.Second)) {
			t.Errorf("mail %d: time %v", i, m.Time)
		}
		// Offline, from the bytes of Signed alone.
		s := m.Signed
		h, trust := sapsdk.VerifyStored([]string{s.Header}, s.Subject, s.Body)
		if trust != sap.TrustVerified || h.User != s.PublicKey || h.Nonce != m.Key || string(s.Body) != m.Text ||
			s.Subject != address(t, alice).MailSubject() {
			t.Errorf("mail %d: signed %q %q: %v, user %q, nonce %q", i, s.Subject, s.Header, trust, h.User, h.Nonce)
		}
		confirmOK(t, e, m)
	}
}

func TestReceiveWithoutTheName(t *testing.T) {
	shortWatch(t)
	d, a, _, other := holdPair(t)
	calls := func(e *Endpoint, m *Mail) map[string]error {
		_, rerr := e.Receive(within(t, 5*time.Second))
		_, ferr := e.Fetch(within(t, 5*time.Second), 1)
		return map[string]error{"Receive": rerr, "Fetch": ferr, "Confirm": e.Confirm(within(t, 5*time.Second), m)}
	}
	check := func(e *Endpoint, m *Mail, want error, says string) {
		t.Helper()
		for call, err := range calls(e, m) {
			if err == nil || !strings.Contains(err.Error(), says) || want != nil && !errors.Is(err, want) {
				t.Errorf("%s: %v, want %q", call, err, says)
			}
			saidNothingInternal(t, err)
		}
	}
	e := openOK(t, a)
	check(e, &Mail{}, ErrNotHeld, "call Hold first")
	holdOK(t, e)
	sendOK(t, other, alice, "one", SendOptions{})
	m := receiveOK(t, e)
	d.takeOver(t)
	eventually(t, "lost", func() bool { return e.holding() != nil })
	check(e, m, ErrNameHeld, "took the name "+alice)
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}
	check(e, m, nil, "is closed")
}

// The server says that the mailbox is gone: the error says so, not that the server did not answer.
func TestFetchMailboxGone(t *testing.T) {
	for _, gone := range []string{"consumer", "stream"} {
		t.Run(gone, func(t *testing.T) {
			d, a, _, _ := holdPair(t)
			e := openOK(t, a)
			holdOK(t, e)
			js, ci := d.inbox(t, alice)
			var err error
			want := jetstream.ErrConsumerNotFound
			if gone == "stream" {
				want = jetstream.ErrStreamNotFound
				err = js.DeleteStream(context.Background(), ci.Stream)
			} else {
				err = js.DeleteConsumer(context.Background(), ci.Stream, ci.Name)
			}
			if err != nil {
				t.Fatal(err)
			}
			_, err = e.Fetch(within(t, 10*time.Second), 1)
			const says = "mash: the mailbox cannot be read; ask the administrator"
			if err == nil || err.Error() != says || !errors.Is(err, want) {
				t.Errorf("Fetch: %v, want %q with the cause %v", err, says, want)
			}
		})
	}
}

func TestReceiveNameTakenWhileItWaits(t *testing.T) {
	shortWatch(t)
	d, a, _, _ := holdPair(t)
	e := openOK(t, a)
	holdOK(t, e)
	got := make(chan error, 1)
	go func() {
		_, err := e.Receive(context.Background())
		got <- err
	}()
	time.Sleep(200 * time.Millisecond) // for it to wait
	d.takeOver(t)
	select {
	case err := <-got:
		wantKind(t, err, ErrNameHeld)
		saidNothingInternal(t, err)
	case <-time.After(15 * time.Second):
		t.Fatal("Receive did not end")
	}
}

func TestReceiveEndedContextAndClose(t *testing.T) {
	_, a, _, other := holdPair(t)
	e := openOK(t, a)
	holdOK(t, e)

	gone, cancel := context.WithCancel(context.Background())
	cancel()
	_, rerr := e.Receive(gone)
	_, ferr := e.Fetch(gone, 1)
	for _, err := range []error{rerr, ferr} {
		if !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "had ended before") {
			t.Errorf("an ended context: %v", err)
		}
	}
	_, err := e.Receive(within(t, 300*time.Millisecond))
	if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "waited for mail") ||
		strings.Contains(err.Error(), "down") {
		t.Errorf("a deadline: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(200*time.Millisecond, cancel)
	if _, err := e.Receive(ctx); !errors.Is(err, context.Canceled) {
		t.Errorf("a cancel: %v", err)
	}
	nothingWaits(t, e)
	sendOK(t, other, alice, "still works", SendOptions{})
	confirmOK(t, e, receiveOK(t, e))

	got := make(chan error, 1)
	go func() {
		_, err := e.Receive(context.Background())
		got <- err
	}()
	time.Sleep(200 * time.Millisecond) // for it to wait
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-got:
		if !errors.Is(err, errClosed) {
			t.Errorf("Receive at Close: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Close did not end Receive")
	}
}

func TestConfirm(t *testing.T) {
	d, a, b, other := holdPair(t)
	l := newLine(t, d.env.URL)
	through := a
	through.Servers = []string{l.url}
	e := openOK(t, through)
	holdOK(t, e)
	second := openOK(t, b)
	holdOK(t, second)

	for _, s := range []string{"one", "two", "three"} {
		sendOK(t, other, alice, s, SendOptions{})
	}
	one, two, three := receiveOK(t, e), receiveOK(t, e), receiveOK(t, e)
	confirmOK(t, e, one)
	if n := d.unconfirmed(t); n != 2 {
		t.Fatalf("after nil the server counts %d unconfirmed", n)
	}
	confirmOK(t, e, one) // twice

	for _, tc := range []struct {
		of   *Endpoint
		m    *Mail
		says string
	}{
		{e, nil, "m is nil"},
		{e, &Mail{Number: two.Number}, "not a mail that Receive or Fetch"},
		{second, two, "not a mail that Receive or Fetch"},
	} {
		if err := tc.of.Confirm(within(t, 5*time.Second), tc.m); err == nil || !strings.Contains(err.Error(), tc.says) {
			t.Errorf("Confirm: %v, want %q", err, tc.says)
		}
	}
	if n := d.unconfirmed(t); n != 2 {
		t.Fatalf("the server counts %d unconfirmed", n)
	}
	copied := *two
	confirmOK(t, e, &copied)
	if n := d.unconfirmed(t); n != 1 {
		t.Fatalf("after a copy the server counts %d unconfirmed", n)
	}

	l.cut()
	eventually(t, "down", e.ep.Down)
	began := time.Now()
	err := e.Confirm(within(t, time.Second), three)
	if !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrUnreachable) ||
		!strings.Contains(err.Error(), "the connection is down") {
		t.Errorf("Confirm while down: %v", err)
	}
	saidNothingInternal(t, err)
	if took := time.Since(began); took < 900*time.Millisecond {
		t.Errorf("it gave up after %v", took)
	}
	_, err = e.Receive(within(t, 300*time.Millisecond))
	if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "the connection is down") {
		t.Errorf("Receive while down: %v", err)
	}

	done := make(chan error, 1)
	go func() { done <- e.Confirm(within(t, 30*time.Second), three) }()
	time.Sleep(300 * time.Millisecond)
	l.heal()
	if err := <-done; err != nil {
		t.Fatalf("Confirm across a reconnect: %v", err)
	}
	if n := d.unconfirmed(t); n != 0 {
		t.Fatalf("the server counts %d unconfirmed", n)
	}
}

func TestReceiveAfterCloseWithUnconfirmed(t *testing.T) {
	d, a, _, other := holdPair(t)
	e := openOK(t, a)
	holdOK(t, e)
	for i := range 5 {
		sendOK(t, other, alice, fmt.Sprint(i), SendOptions{})
	}
	var got []*Mail
	all := within(t, 20*time.Second)
	for len(got) < 5 {
		more, err := e.Fetch(all, 5-len(got))
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, more...)
	}
	for _, m := range got[:3] {
		confirmOK(t, e, m)
	}
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}
	if n := d.unconfirmed(t); n != 2 {
		t.Fatalf("the server counts %d unconfirmed", n)
	}
	began := time.Now()
	f := openOK(t, a)
	holdOK(t, f)
	back := map[uint64]string{}
	for range 2 {
		m := receiveOK(t, f)
		back[m.Number] = m.Key
	}
	if took := time.Since(began); took > 5*time.Second {
		t.Errorf("the next holder waited %v", took)
	}
	if want := map[uint64]string{got[3].Number: got[3].Key, got[4].Number: got[4].Key}; !reflect.DeepEqual(back, want) {
		t.Errorf("the next holder got %v, want %v", back, want)
	}
}

// Calls that are given up after the core took mail for them: the mail waits again, and no mail is lost or doubled.
func TestReceiveGivenUpLosesNothing(t *testing.T) {
	for _, call := range []string{"Receive", "Fetch"} {
		t.Run(call, func(t *testing.T) {
			var taken, held atomic.Int32
			// Every seventh time the call is given up on before it has what the core took. Restored after Close.
			tookHook = func() {
				if taken.Add(1)%7 == 0 {
					held.Add(1)
					time.Sleep(ownWords + 100*time.Millisecond)
				}
			}
			t.Cleanup(func() { tookHook = nil })
			t.Cleanup(func() { noneAbandoned(t) })
			d, a, _, other := holdPair(t)
			e := openOK(t, a)
			holdOK(t, e)
			const n = 100
			go func() {
				for range n {
					if _, err := other.Send(context.Background(), alice, "x", SendOptions{}); err != nil {
						t.Error(err)
						return
					}
				}
			}()
			var mu sync.Mutex
			seen := map[uint64]int{}
			var all atomic.Int32
			var wg sync.WaitGroup
			end := time.Now().Add(25 * time.Second)
			for worker := range 4 {
				wg.Go(func() {
					for i := 0; all.Load() < n && time.Now().Before(end); i++ {
						ctx, cancel := context.WithTimeout(context.Background(), time.Duration(5+(worker+i)%20)*time.Millisecond)
						var got []*Mail
						var err error
						if call == "Fetch" {
							got, err = e.Fetch(ctx, 3)
						} else if m, rerr := e.Receive(ctx); rerr == nil {
							got = []*Mail{m}
						} else {
							err = rerr
						}
						cancel()
						if err != nil && !errors.Is(err, context.DeadlineExceeded) {
							t.Error(err)
							return
						}
						for _, m := range got {
							mu.Lock()
							seen[m.Number]++
							mu.Unlock()
							all.Add(1)
							confirmOK(t, e, m)
						}
					}
				})
			}
			wg.Wait()
			noneAbandoned(t)
			nothingWaits(t, e)
			for number, times := range seen {
				if times != 1 {
					t.Errorf("mail #%d came %d times", number, times)
				}
			}
			if len(seen) != n {
				t.Errorf("%d of %d mails came (%d calls were held back)", len(seen), n, held.Load())
			}
			if held.Load() == 0 {
				t.Error("no call was given up after the core took mail")
			}
			if left := d.unconfirmed(t); left != 0 {
				t.Errorf("the server counts %d unconfirmed", left)
			}
		})
	}
}

// A Hold that is given up while it starts to receive leaves no receiver that would take the next holder's mail.
func TestReceiveNotStartedByAGivenUpHold(t *testing.T) {
	d, a, _, other := holdPair(t)
	slow := a
	addr, stalled, release := gated(t, d.env.URL, "$JS.API.CONSUMER.INFO.")
	slow.Servers = []string{addr}
	e := openOK(t, slow)
	ctx, cancel := context.WithCancel(context.Background())
	held := make(chan error, 1)
	go func() { held <- e.Hold(ctx) }()
	select {
	case <-stalled:
	case err := <-held:
		t.Fatalf("Hold did not stall: %v", err)
	case <-time.After(15 * time.Second):
		t.Fatal("Hold did not stall")
	}
	cancel()
	time.Sleep(ownWords + 100*time.Millisecond)
	release()
	select {
	case err := <-held:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("Hold: %v", err)
		}
		saidNothingInternal(t, err)
	case <-time.After(15 * time.Second):
		t.Fatal("Hold did not end")
	}
	noneAbandoned(t)
	wantKind(t, e.holding(), ErrNotHeld)
	f := openOK(t, a)
	holdOK(t, f)
	for range 5 {
		sendOK(t, other, alice, "x", SendOptions{})
		confirmOK(t, f, receiveOK(t, f))
	}
}

func TestReceiveRefusedMail(t *testing.T) {
	d := start(t, testenv.Options{})
	a, _ := d.add(t, alice)
	b, _ := d.add(t, peer)
	other := openOK(t, b)
	home, _ := emptyEnv(t)
	state, cwd := t.TempDir(), t.TempDir()
	t.Setenv("MASH_STATE_DIR", state)
	t.Chdir(cwd)
	var log syncBuf
	a.Log = slog.New(slog.NewTextHandler(&log, nil))
	before := files(t, home, state, cwd)
	e := openOK(t, a)
	holdOK(t, e)

	raw := nats.NewMsg(address(t, alice).MailSubject())
	raw.Data = []byte("unsigned")
	nc := d.env.ConnAs(t, b.Credentials, address(t, peer).Flat())
	if _, err := nc.RequestMsg(raw, 10*time.Second); err != nil {
		t.Fatal(err)
	}
	good := sendOK(t, other, alice, "signed", SendOptions{})
	m := receiveOK(t, e)
	if m.Number != good || m.Text != "signed" {
		t.Fatalf("received %+v", *m)
	}
	confirmOK(t, e, m)
	nothingWaits(t, e)
	eventually(t, "the refused mail confirmed", func() bool { return d.unconfirmed(t) == 0 })
	if got := log.String(); !strings.Contains(got, "refused message 1 from ") || !strings.Contains(got, "absent") {
		t.Errorf("the log: %s", got)
	}
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}
	if after := files(t, home, state, cwd); !reflect.DeepEqual(before, after) {
		t.Errorf("files before:\n%v\nafter:\n%v", before, after)
	}
}

// A renewal that the administrator sends by mail is taken while the program holds the name.
func TestReceiveTakesARenewal(t *testing.T) {
	d, a, _, other := holdPair(t)
	var log syncBuf
	a.Log = slog.New(slog.NewTextHandler(&log, nil))
	e := openOK(t, a)
	holdOK(t, e)

	issued := func() int64 {
		raw, err := os.ReadFile(a.Credentials)
		if err != nil {
			t.Fatal(err)
		}
		tok, err := nkeys.ParseDecoratedJWT(raw)
		if err != nil {
			t.Fatal(err)
		}
		claims, err := jwt.DecodeUserClaims(tok)
		if err != nil {
			t.Fatal(err)
		}
		return claims.IssuedAt
	}
	next := issued() + 5
	tok := d.env.Reissue(t, a.Credentials, alice, next)
	before := e.ep.Conn().Stats().Reconnects
	got := make(chan *Mail, 1)
	go func() {
		m, err := e.Receive(within(t, 30*time.Second))
		if err != nil {
			t.Error(err)
		}
		got <- m
	}()
	m := nats.NewMsg(address(t, alice).MailSubject())
	m.Data = []byte(tok)
	m.Header.Set(endpoint.CredentialHeader, endpoint.CredentialVersion)
	m.Header.Set(endpoint.KindHeader, "fyi")
	if _, err := d.env.Conn(t, d.env.AdminCreds).RequestMsg(m, 10*time.Second); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the new JWT in the file", func() bool { return issued() == next })
	eventually(t, "reconnected", func() bool {
		return e.ep.Conn().Stats().Reconnects > before && e.ep.Conn().IsConnected() && !e.ep.Down()
	})
	if err := e.holding(); err != nil {
		t.Fatalf("not held: %v", err)
	}
	if raw, err := os.ReadFile(a.Credentials); err != nil || !bytes.Contains(raw, []byte(tok)) {
		t.Fatalf("the creds file does not hold the new JWT: %v", err)
	}
	seq := sendOK(t, other, alice, "after the renewal", SendOptions{})
	mail := <-got
	if mail == nil || mail.Number != seq || mail.Text != "after the renewal" {
		t.Fatalf("received %+v", mail)
	}
	confirmOK(t, e, mail)
	nothingWaits(t, e)
	eventually(t, "all confirmed", func() bool { return d.unconfirmed(t) == 0 })
	if got := log.String(); !strings.Contains(got, "took a new credential") || strings.Contains(got, "eyJ") {
		t.Errorf("the log: %s", got)
	}
}

const childVar = "MASH_TEST_RECEIVER"

// TestReceiveChild is the program that the tests below kill; it is skipped unless they start it. It says on its standard
// output what it does, and takes its orders from its environment.
func TestReceiveChild(t *testing.T) {
	mode := os.Getenv(childVar)
	if mode == "" {
		t.Skip("run by the tests that kill it")
	}
	o := Options{Address: alice, Servers: []string{os.Getenv("MASH_TEST_SERVER")},
		Credentials: os.Getenv("MASH_TEST_CREDS"), DangerouslySkipEncryption: true}
	ctx := context.Background()
	var e *Endpoint
	for {
		var err error
		if e, err = Open(ctx, o); err == nil {
			if err = e.Hold(ctx); err == nil {
				break
			}
			_ = e.Close()
		}
		fmt.Println("retry", err)
		time.Sleep(100 * time.Millisecond)
	}
	say := func(words ...any) { fmt.Println(words...) } // one write each: it is out when the process is killed
	stop := func() { time.Sleep(time.Minute); os.Exit(3) }
	work := func() {
		for {
			m, err := e.Receive(ctx)
			if err != nil {
				say("failed", err)
				os.Exit(2)
			}
			if mode == "before saving" {
				say("at", m.Key)
				stop()
			}
			say("save", m.Key, m.Text)
			var first chan error // the Confirm that is under way, "in Confirm" only
			switch mode {
			case "after saving":
				say("at", m.Key)
				stop()
			case "in Confirm":
				_, _ = bufio.NewReader(os.Stdin).ReadString('\n') // the line is cut now
				first = make(chan error, 1)
				go func() { first <- e.Confirm(ctx, m) }()
				select {
				case err := <-first:
					say("failed", "Confirm returned:", err)
					os.Exit(2)
				case <-time.After(300 * time.Millisecond):
					say("at", m.Key)
				}
			}
			for {
				var err error
				if first != nil {
					err, first = <-first, nil
				} else {
					err = e.Confirm(ctx, m)
				}
				if err == nil {
					break
				}
				if !errors.Is(err, context.DeadlineExceeded) {
					say("failed", err)
					os.Exit(2)
				}
			}
			say("done", m.Key, m.Text)
		}
	}
	if mode == "all" {
		for range 7 {
			go work()
		}
	}
	work()
}

type child struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	lines  chan string // closed when the process has ended
	stderr syncBuf     // a copy of what it wrote there
}

// startChild runs the test binary again as TestReceiveChild.
func startChild(t *testing.T, mode, server, creds string) *child {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	c := &child{cmd: exec.Command(self, "-test.run=^TestReceiveChild$", "-test.timeout=10m"), // past the limits here
		lines: make(chan string, 10000)}
	c.cmd.Env = append(os.Environ(), childVar+"="+mode, "MASH_TEST_SERVER="+server, "MASH_TEST_CREDS="+creds,
		"GOTRACEBACK=all")
	out, err := c.cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if c.stdin, err = c.cmd.StdinPipe(); err != nil {
		t.Fatal(err)
	}
	c.cmd.Stderr = io.MultiWriter(os.Stderr, &c.stderr)
	if err := c.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() {
		defer close(c.lines)
		for s := bufio.NewScanner(out); s.Scan(); {
			c.lines <- s.Text()
		}
	}()
	t.Cleanup(func() { c.kill(nil) })
	return c
}

// stacks has the child print its goroutines and end, and gives what it wrote to standard error.
func (c *child) stacks() string {
	_ = c.cmd.Process.Signal(syscall.SIGQUIT)
	for wait, ended := time.After(5*time.Second), false; !ended; {
		select {
		case _, ok := <-c.lines:
			ended = !ok
		case <-wait:
			ended = true
		}
	}
	c.kill(nil)
	return c.stderr.String()
}

// kill sends SIGKILL, hands what the child had said to read, and reaps it: the name is then free for this machine.
func (c *child) kill(read func(string)) {
	if c.cmd.ProcessState != nil {
		return
	}
	_ = c.cmd.Process.Kill()
	for s := range c.lines {
		if read != nil {
			read(s)
		}
	}
	_ = c.cmd.Wait()
}

func TestReceiveAfterAKill(t *testing.T) {
	for _, mode := range []string{"before saving", "after saving", "in Confirm"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			d, a, _, other := holdPair(t)
			d.ackWait(t, 2*time.Second)
			l := newLine(t, d.env.URL)
			c := startChild(t, mode, l.url, a.Credentials)
			want := map[string]bool{}
			for i := range 3 {
				text := fmt.Sprint("mail-", i)
				want[text] = true
				sendOK(t, other, alice, text, SendOptions{})
			}
			saidKey := map[string]string{} // by text, as the child had it
			var at string
			// The child is killed before a Confirm can have answered.
			notConfirmed := func(s string) {
				if strings.HasPrefix(s, "done ") {
					t.Errorf("the child confirmed: %s", s)
				}
			}
			timeout := time.After(30 * time.Second)
			for at == "" {
				select {
				case s, ok := <-c.lines:
					if !ok {
						t.Fatal("the child ended")
					}
					t.Log("child:", s)
					notConfirmed(s)
					if w := strings.Fields(s); len(w) == 3 && w[0] == "save" {
						saidKey[w[2]] = w[1]
					}
					if mode == "in Confirm" && strings.HasPrefix(s, "save ") {
						l.cut()
						if _, err := io.WriteString(c.stdin, "go\n"); err != nil {
							t.Fatal(err)
						}
					}
					if key, found := strings.CutPrefix(s, "at "); found {
						at = key
					}
				case <-timeout:
					t.Fatal("the child did not get there")
				}
			}
			c.kill(notConfirmed)
			e := openOK(t, a)
			holdOK(t, e)
			for range 3 {
				m := receiveOK(t, e)
				if !want[m.Text] || saidKey[m.Text] != "" && saidKey[m.Text] != m.Key {
					t.Errorf("received %q with the key %q, the child had %v", m.Text, m.Key, saidKey)
				}
				if m.Key == at {
					at = ""
				}
				delete(want, m.Text)
				confirmOK(t, e, m)
			}
			if len(want) != 0 || at != "" {
				t.Errorf("never came: %v, the key the child was at: %q", want, at)
			}
		})
	}
}

// Many mails, several goroutines, the connection cut and the program killed at random moments.
func TestReceiveAllTogether(t *testing.T) {
	d, a, _, other := holdPair(t)
	d.ackWait(t, 2*time.Second)
	l := newLine(t, d.env.URL)
	const n = 2000
	seed := uint64(time.Now().UnixNano())
	t.Logf("seed %d", seed)
	r := rand.New(rand.NewPCG(seed, 1))

	var sent sync.WaitGroup
	for w := range 8 {
		sent.Go(func() {
			for i := w; i < n; i += 8 {
				if _, err := other.Send(context.Background(), alice, fmt.Sprint("mail-", i), SendOptions{}); err != nil {
					t.Error(err)
					return
				}
			}
		})
	}

	saved, confirmed := map[string]int{}, map[string]bool{}
	keyOf := map[string]string{} // by text
	doubles, kills, cuts := 0, 0, 0
	var inThis map[string]bool // saved by the child that runs
	read := func(s string) {
		word, rest, _ := strings.Cut(s, " ")
		key, text, _ := strings.Cut(rest, " ")
		switch word {
		case "save":
			if was := keyOf[text]; was != "" && was != key {
				t.Errorf("%s came with the keys %s and %s", text, was, key)
			}
			keyOf[text] = key
			if confirmed[key] {
				t.Errorf("%s came again after its confirm", key)
			}
			if inThis[key] {
				t.Errorf("%s came twice to one program", key)
			}
			if saved[key] > 0 {
				doubles++
			}
			inThis[key] = true
			saved[key]++
		case "done":
			confirmed[key] = true
		case "failed":
			t.Error("the child:", s)
		}
	}
	c := startChild(t, "all", l.url, a.Credentials)
	inThis = map[string]bool{}
	next := func() int { return len(saved) + 100 + r.IntN(300) }
	event := next()
	// A slow machine is no failure, no new mail for 30 s is: a cut or a kill pauses them for some seconds only.
	timeout := time.After(5 * time.Minute)
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	came, last := 0, time.Now()
	stuck := func(why string) {
		t.Helper()
		quiet := time.Since(last).Round(time.Millisecond)
		b := make([]byte, 4<<20) // the server runs in this process: its goroutines are among them
		ours := b[:runtime.Stack(b, true)]
		l.mu.Lock()
		state := "up"
		if l.down {
			state = "cut"
		}
		l.mu.Unlock()
		t.Fatalf("%s: %d of %d mails came, %d kills, %d cuts, the last new one %s ago, the line is %s\n\n"+
			"The test:\n%s\n\nThe child:\n%s", why, len(saved), n, kills, cuts, quiet, state, ours, c.stacks())
	}
	for len(saved) < n && !t.Failed() {
		if len(saved) > came {
			came, last = len(saved), time.Now()
		}
		select {
		case s, ok := <-c.lines:
			if !ok {
				t.Fatal("the child ended")
			}
			read(s)
		case <-tick.C:
			if time.Since(last) > 30*time.Second {
				stuck("no new mail for 30 s")
			}
		case <-timeout:
			stuck("not done in 5 min")
		}
		if len(saved) < event || len(saved) >= n {
			continue
		}
		event = next()
		if (kills+cuts)%2 == 0 {
			cuts++
			l.cut()
			time.Sleep(time.Duration(100+r.IntN(900)) * time.Millisecond)
			l.heal()
		} else {
			kills++
			c.kill(read)
			c = startChild(t, "all", l.url, a.Credentials)
			inThis = map[string]bool{}
		}
	}
	sent.Wait()
	// The last confirms.
	for end := time.After(30 * time.Second); !t.Failed() && d.unconfirmed(t) != 0; {
		select {
		case s, ok := <-c.lines:
			if !ok {
				t.Fatal("the child ended")
			}
			read(s)
		case <-time.After(100 * time.Millisecond):
		case <-end:
			t.Fatalf("the server counts %d unconfirmed", d.unconfirmed(t))
		}
	}
	c.kill(read)
	if len(keyOf) != n || len(saved) != n {
		t.Errorf("%d of %d mails came, with %d keys", len(keyOf), n, len(saved))
	}
	t.Logf("%d kills, %d cuts, %d mails came again", kills, cuts, doubles)
}

// A mail that a program refused is not mail that mash serve kept, also when serve ran on the endpoint before (#3203).
func TestReceiveRefusedMailIsNotShownAfterAServe(t *testing.T) {
	d, a, _, other := holdPair(t)
	cfg, err := a.config()
	if err != nil {
		t.Fatal(err)
	}
	cfg.StateDir = t.TempDir() // of mash serve and mash read: the package writes nothing there
	kept := sendOK(t, other, alice, "kept", SendOptions{})

	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	serve, err := endpoint.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	ran := make(chan struct{})
	go func() {
		_ = serve.Run(ctx, func(string, map[string]string) error { return nil })
		close(ran)
	}()
	eventually(t, "serve has the mail", func() bool { return d.unconfirmed(t) == 0 })
	stop()
	<-ran
	serve.Close()

	refused := sendOK(t, other, alice, "refused", SendOptions{})
	b := address(t, peer)
	if err := d.adm[b.Owner].Deprovision(context.Background(), b); err != nil {
		t.Fatal(err)
	}
	var log syncBuf
	a.Log = slog.New(slog.NewTextHandler(&log, nil))
	e := openOK(t, a)
	holdOK(t, e)
	eventually(t, "the refused mail confirmed", func() bool { return d.unconfirmed(t) == 0 })
	nothingWaits(t, e)
	if got, want := log.String(), fmt.Sprintf("refused message %d from ", refused); !strings.Contains(got, want) {
		t.Fatalf("the log: %s", got)
	}
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}

	read, err := endpoint.OpenClient(context.Background(), cfg) // as mash read does
	if err != nil {
		t.Fatal(err)
	}
	defer read.Close()
	if m, err := read.Read(context.Background(), kept); err != nil || string(m.Body) != "kept" {
		t.Errorf("read of what serve kept: %+v %v", m, err)
	}
	var no *endpoint.RefusedMessageError
	if m, err := read.Read(context.Background(), refused); !errors.As(err, &no) {
		t.Errorf("read of what the program refused: %q %v", m.Body, err)
	}
}
