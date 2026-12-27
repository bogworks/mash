package mash

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/nats-io/nats.go/micro"

	"github.com/bogworks/mash/internal/endpoint"
	"github.com/bogworks/mash/internal/store"
	"github.com/bogworks/mash/internal/testenv"
)

// holdPair is a server, the options of alice and an open endpoint of another of hers, to look from.
func holdPair(t *testing.T) (d *deployment, a, b Options, other *Endpoint) {
	t.Helper()
	d = start(t, testenv.Options{})
	a, _ = d.add(t, alice)
	b, _ = d.add(t, peer)
	return d, a, b, openOK(t, b)
}

// shortWatch makes a lost name be noticed soon. Call it before any Open, so that it is restored after every Close.
func shortWatch(t *testing.T) {
	t.Helper()
	old := endpoint.LeaseWatchEvery
	endpoint.LeaseWatchEvery = 100 * time.Millisecond
	t.Cleanup(func() { endpoint.LeaseWatchEvery = old })
}

func holdOK(t *testing.T, e *Endpoint) {
	t.Helper()
	if err := e.Hold(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func holdFails(t *testing.T, e *Endpoint, ctx context.Context, want error, says ...string) error {
	t.Helper()
	err := e.Hold(ctx)
	if err == nil {
		t.Fatal("holds")
	}
	wantKind(t, err, want)
	for _, s := range says {
		if !strings.Contains(err.Error(), s) {
			t.Errorf("%q does not say %q", err, s)
		}
	}
	for _, s := range []string{"lease", "session"} {
		if strings.Contains(err.Error(), s) {
			t.Errorf("%q says %q", err, s)
		}
	}
	return err
}

// online reports whether from's Who shows address as online.
func online(t *testing.T, from *Endpoint, address string) bool {
	t.Helper()
	peers, err := from.Who(within(t, 10*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range peers {
		if p.Address == address {
			return p.Online
		}
	}
	t.Fatalf("%s is not listed: %+v", address, peers)
	return false
}

// registrations is what the services answer to a discovery, asked as the endpoint of o.
func (d *deployment) registrations(t *testing.T, o Options) (out []micro.Info) {
	t.Helper()
	nc := d.env.ConnAs(t, o.Credentials, address(t, o.Address).Flat())
	inbox := nc.NewInbox()
	sub, err := nc.SubscribeSync(inbox)
	if err != nil {
		t.Fatal(err)
	}
	if err := nc.PublishRequest("$SRV.INFO.agents", inbox, nil); err != nil {
		t.Fatal(err)
	}
	for {
		m, err := sub.NextMsg(time.Second)
		if err != nil || len(m.Data) == 0 { // no more, or nobody
			return out
		}
		var info micro.Info
		if err := json.Unmarshal(m.Data, &info); err != nil {
			t.Fatal(err)
		}
		out = append(out, info)
	}
}

func TestHoldShowsTheProgramOnline(t *testing.T) {
	d, a, b, other := holdPair(t)
	e := openOK(t, a)
	if online(t, other, alice) {
		t.Error("online before Hold")
	}
	holdOK(t, e)
	if !online(t, other, alice) {
		t.Error("offline while held")
	}
	got := d.registrations(t, b)
	if len(got) != 1 || got[0].Metadata["agent"] != "mash" || got[0].Description != "mash program: "+alice {
		t.Errorf("registrations %+v", got)
	}
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}
	if online(t, other, alice) {
		t.Error("online after Close")
	}
	holdFails(t, e, context.Background(), nil, "closed")
}

// A new key for the address while the old connection stays up: it does not take the name.
func TestHoldAfterAReissue(t *testing.T) {
	d := start(t, testenv.Options{})
	a, user := d.add(t, alice)
	b, _ := d.add(t, peer)
	other := openOK(t, b)
	e := openOK(t, a)

	creds, newUser := d.env.Mint(t, address(t, alice))
	raw, err := os.ReadFile(creds)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, a.Credentials, raw)
	_, err = d.adm["alice"].SetUser(context.Background(), address(t, alice), d.env.Account, user, newUser)
	if err != nil {
		t.Fatal(err)
	}

	holdFails(t, e, context.Background(), ErrCredentials,
		"the endpoint has another key now; Close this Endpoint and Open a new one")
	if online(t, other, alice) {
		t.Error("online after a Hold that failed")
	}
	wantKind(t, e.holding(), ErrNotHeld)
	holdOK(t, openOK(t, a))
}

// The two are in one program and in one session of Claude Code, which would let a later mash serve take the name over.
func TestHoldOfAHeldName(t *testing.T) {
	t.Setenv("CLAUDE_CODE_SESSION_ID", "sess-1")
	_, a, _, _ := holdPair(t)
	first, second := openOK(t, a), openOK(t, a)
	wantKind(t, first.holding(), ErrNotHeld)
	holdOK(t, first)
	holdFails(t, second, context.Background(), ErrNameHeld, "another program holds the name "+alice, "host ", "pid ",
		"since ", "at most 90 seconds")
	wantKind(t, second.holding(), ErrNotHeld)
	if err := first.holding(); err != nil {
		t.Errorf("the first: %v", err)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	holdOK(t, second)
}

func TestHoldAgainAndAtOnce(t *testing.T) {
	d, a, b, _ := holdPair(t)
	e := openOK(t, a)
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			if err := e.Hold(context.Background()); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	holdOK(t, e)
	holdOK(t, e)
	if got := d.registrations(t, b); len(got) != 1 {
		t.Errorf("%d registrations", len(got))
	}
}

func TestHoldLeavesMail(t *testing.T) {
	d, a, _, other := holdPair(t)
	e := openOK(t, a)
	sendOK(t, other, alice, "before", SendOptions{})
	holdOK(t, e)
	sendOK(t, other, alice, "after", SendOptions{})
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}
	js, err := jetstream.New(d.env.Conn(t, d.env.AdminCreds))
	if err != nil {
		t.Fatal(err)
	}
	c, err := js.Consumer(context.Background(), address(t, alice).InboxStream(), store.ConsumerConfig().Durable)
	if err != nil {
		t.Fatal(err)
	}
	if i := c.CachedInfo(); int(i.NumPending)+i.NumAckPending != 2 {
		t.Errorf("%d mails wait and %d are not confirmed; want 2 together", i.NumPending, i.NumAckPending)
	}
}

func TestHoldNameTaken(t *testing.T) {
	shortWatch(t)
	d, a, _, other := holdPair(t)
	e := openOK(t, a)
	holdOK(t, e)

	js, err := jetstream.New(d.env.Conn(t, d.env.AdminCreds))
	if err != nil {
		t.Fatal(err)
	}
	kv, err := js.KeyValue(context.Background(), store.LeaseBucket)
	if err != nil {
		t.Fatal(err)
	}
	key := address(t, alice).Flat()
	val := []byte(`{"instance_id":"other","host":"h","pid":"1","since":"x"}`)
	if _, err := kv.Put(context.Background(), key, val); err != nil {
		t.Fatal(err)
	}
	eventually(t, "lost", func() bool { return e.holding() != nil })
	holdFails(t, e, context.Background(), ErrNameHeld, "took the name "+alice, "Open a new one")
	// With the service still there the answer would be that this program takes no prompts.
	eventually(t, "the service gone", func() bool {
		_, err := other.Ask(within(t, 2*time.Second), alice, "there?")
		return errors.Is(err, ErrNotOnline)
	})
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}
	got, err := kv.Get(context.Background(), key)
	if err != nil || !bytes.Equal(got.Value(), val) {
		t.Errorf("the other holder's entry: %v", err)
	}
}

func TestHoldRemovedEndpoint(t *testing.T) {
	for _, when := range []string{"before Hold", "while held"} {
		t.Run(when, func(t *testing.T) {
			shortWatch(t)
			d := start(t, testenv.Options{})
			a, _ := d.add(t, alice)
			e := openOK(t, a)
			if when == "while held" {
				holdOK(t, e)
			}
			if err := d.adm["alice"].Deprovision(context.Background(), address(t, alice)); err != nil {
				t.Fatal(err)
			}
			if when == "while held" {
				eventually(t, "lost", func() bool { return e.holding() != nil })
			}
			holdFails(t, e, context.Background(), ErrCredentials, "was removed", "administrator")
		})
	}
}

// gated is a proxy to the server that holds back what the server says from the moment the client sends a line that
// holds at, until release is called.
func gated(t *testing.T, url, at string) (addr string, stalled <-chan struct{}, release func()) {
	t.Helper()
	hit, open := make(chan struct{}), make(chan struct{})
	var once, opened sync.Once
	release = func() { opened.Do(func() { close(open) }) }
	t.Cleanup(release)
	return "nats://" + listen(t, func(c net.Conn) {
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
					once.Do(func() { close(hit) })
				}
				seen = seen[max(0, len(seen)-len(at)):]
				if _, werr := s.Write(buf[:n]); err != nil || werr != nil {
					_ = s.Close()
					return
				}
			}
		}()
		go func() {
			buf := make([]byte, 64<<10)
			for {
				n, err := s.Read(buf)
				select {
				case <-hit:
					<-open
				default:
				}
				if _, werr := c.Write(buf[:n]); err != nil || werr != nil {
					_ = c.Close()
					return
				}
			}
		}()
	}), hit, release
}

func TestCloseWhileHoldRuns(t *testing.T) {
	for _, tc := range []struct{ name, at string }{
		{"taking the name", "$KV." + store.LeaseBucket + "."},
		{"starting the service", "SUB $SRV.PING"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := start(t, testenv.Options{})
			a, _ := d.add(t, alice)
			slow := a
			addr, stalled, release := gated(t, d.env.URL, tc.at)
			slow.Servers = []string{addr}
			e := openOK(t, slow)
			held, closed := make(chan error, 1), make(chan struct{})
			go func() { held <- e.Hold(within(t, 30*time.Second)) }()
			select {
			case <-stalled:
			case err := <-held:
				t.Fatalf("Hold did not stall: %v", err)
			case <-time.After(15 * time.Second):
				t.Fatal("Hold did not stall")
			}
			var wg sync.WaitGroup
			for range 2 {
				wg.Go(func() { _ = e.Close() })
			}
			go func() { wg.Wait(); close(closed) }()
			eventually(t, "closing", e.closed.Load)
			release()
			select {
			case err := <-held:
				if !errors.Is(err, errClosed) {
					t.Errorf("Hold: %v", err)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("Hold did not end")
			}
			select {
			case <-closed:
			case <-time.After(10 * time.Second):
				t.Fatal("Close did not end")
			}
			holdOK(t, openOK(t, a))
		})
	}
}

func TestAskAProgramThatTakesNoPrompts(t *testing.T) {
	_, a, _, other := holdPair(t)
	holdOK(t, openOK(t, a))
	_, err := askFails(t, other, within(t, 10*time.Second), alice, "hello", nil, "takes no prompts")
	if strings.Contains(err.Error(), mayHaveIt) {
		t.Errorf("%q: the program did not take it", err)
	}
}

// Hold reads the directory before it takes prompts: a sender provisioned since Open is known from the first prompt on.
func TestHoldKnowsASenderAddedSinceOpen(t *testing.T) {
	old := endpoint.DirectoryPoll
	endpoint.DirectoryPoll = time.Hour // set before any Open, so restored after every Close
	t.Cleanup(func() { endpoint.DirectoryPoll = old })
	d := start(t, testenv.Options{})
	a, _ := d.add(t, alice)
	e := openOK(t, a)
	b, _ := d.add(t, peer)
	other := openOK(t, b)
	holdOK(t, e)
	_, _ = askFails(t, other, within(t, 10*time.Second), alice, "hello", nil, "takes no prompts")
}

func TestHoldAcrossALostConnection(t *testing.T) {
	d, a, b, other := holdPair(t)
	e := openOK(t, a)
	holdOK(t, e)
	nc := e.ep.Conn()
	if err := nc.ForceReconnect(); err != nil {
		t.Fatal(err)
	}
	eventually(t, "reconnected", func() bool { return nc.Stats().Reconnects > 0 && nc.Status() == nats.CONNECTED })
	eventually(t, "answering", func() bool { return len(d.registrations(t, b)) == 1 })
	holdOK(t, e)
	if !online(t, other, alice) {
		t.Error("offline")
	}
	holdFails(t, openOK(t, a), context.Background(), ErrNameHeld)
}

func TestHoldFailures(t *testing.T) {
	d := start(t, testenv.Options{})
	a, _ := d.add(t, alice)
	e := openOK(t, a)
	gone, cancel := context.WithCancel(context.Background())
	cancel()
	if err := holdFails(t, e, gone, nil); !errors.Is(err, context.Canceled) {
		t.Errorf("%v", err)
	}
	holdOK(t, e)

	f := openOK(t, a)
	d.env.Shutdown()
	eventually(t, "disconnected", func() bool { return !f.ep.Conn().IsConnected() })
	// Nothing can be sent, so it does not wait for the deadline.
	began := time.Now()
	err := holdFails(t, f, within(t, 30*time.Second), ErrUnreachable)
	quickly(t, began)
	if errors.Is(err, context.Canceled) {
		t.Errorf("%v", err)
	}
}

// A context that ends while the connection is up says nothing of the server: no kind, as with Who and Ask.
func TestHoldContextEndsOnAHealthyServer(t *testing.T) {
	for _, tc := range []struct{ name, at string }{
		{"taking the name", "$KV." + store.LeaseBucket + "."},
		{"starting the service", "SUB $SRV.PING"},
	} {
		for _, how := range []string{"deadline", "cancel", "call_timeout"} {
			t.Run(tc.name+", "+how, func(t *testing.T) {
				d := start(t, testenv.Options{})
				a, _ := d.add(t, alice)
				addr, stalled, release := gated(t, d.env.URL, tc.at)
				a.Servers = []string{addr}
				if how == "call_timeout" {
					a.callTimeout = time.Second
				}
				e := openOK(t, a)
				t.Cleanup(release) // before Close
				ctx, want := context.Background(), context.DeadlineExceeded
				switch how {
				case "deadline":
					ctx = within(t, time.Second)
				case "cancel":
					var cancel context.CancelFunc
					ctx, cancel = context.WithCancel(ctx)
					t.Cleanup(cancel)
					want = context.Canceled
					go func() {
						<-stalled
						cancel()
					}()
				}
				var kind error
				if how == "call_timeout" { // mash's own limit: Hold may be called again
					kind = ErrUnreachable
				}
				err := holdFails(t, e, ctx, kind)
				select {
				case <-stalled:
				default:
					t.Fatal("Hold did not stall")
				}
				says := "mash: the context ended while Hold took the name: " + want.Error()
				if !errors.Is(err, want) || err.Error() != says {
					t.Errorf("%q, want %q", err, says)
				}
				wantKind(t, e.holding(), ErrNotHeld)
				release()
				noneAbandoned(t)
			})
		}
	}
}

// A context that has ended is an error every time, also while the name is held, and the name stays held.
func TestHoldWithAnEndedContext(t *testing.T) {
	d := start(t, testenv.Options{})
	a, _ := d.add(t, alice)
	e := openOK(t, a)
	holdOK(t, e)
	gone, cancel := context.WithCancel(context.Background())
	cancel()
	for range 50 {
		if err := e.Hold(gone); !errors.Is(err, context.Canceled) {
			t.Fatalf("Hold with an ended context: %v", err)
		}
	}
	if err := e.holding(); err != nil {
		t.Errorf("not held any more: %v", err)
	}
}

// The connection is cut while Hold takes the name and the next server says nothing: the client holds its lock, and
// Hold returns at the end of its context all the same.
func TestHoldWhileTheClientReconnects(t *testing.T) {
	for _, tc := range []struct {
		name, mark string
		// A lease that was written with its answer lost stays until this Endpoint takes it back, or it expires.
		free bool
	}{
		{"before the write", "$JS.API.STREAM.INFO.KV_" + store.LeaseBucket, true},
		{"after the write", "$KV." + store.LeaseBucket + ".", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := start(t, testenv.Options{})
			a, _ := d.add(t, alice)
			g := newCutter(t, d.env.URL)
			through := a
			through.Servers = g.urls
			through.openTimeout = 5 * time.Second // the client's connect timeout
			e := openOK(t, through)
			t.Cleanup(func() { g.set(gateRefuses) }) // before Close, which waits for that lock
			g.mark.Store(&tc.mark)
			began := time.Now()
			err := holdFails(t, e, within(t, 200*time.Millisecond), ErrUnreachable)
			quickly(t, began)
			if g.mark.Load() != nil {
				t.Fatal("never cut")
			}
			if !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
				t.Errorf("%v", err)
			}
			// The abandoned take still has the turn.
			if err := e.Hold(within(t, 100*time.Millisecond)); err == nil ||
				!strings.Contains(err.Error(), "waited for another Hold") {
				t.Errorf("a second Hold: %v", err)
			}
			wantKind(t, e.holding(), ErrNotHeld)

			g.set(gateOpen)
			noneAbandoned(t)
			eventually(t, "back", func() bool { return !e.ep.Down() })
			wantKind(t, e.holding(), ErrNotHeld)
			if tc.free {
				other := openOK(t, a)
				holdOK(t, other)
				if err := other.Close(); err != nil {
					t.Fatal(err)
				}
			}
			holdOK(t, e)
		})
	}
}

// Close ends a Hold that waits for the client.
func TestCloseWhileTheClientHoldsHold(t *testing.T) {
	d := start(t, testenv.Options{})
	a, _ := d.add(t, alice)
	g := newCutter(t, d.env.URL)
	a.Servers = g.urls
	a.openTimeout = 5 * time.Second
	e := openOK(t, a)
	mark := "$JS.API.STREAM.INFO.KV_" + store.LeaseBucket
	g.mark.Store(&mark)
	held, closed := make(chan error, 1), make(chan time.Duration, 1)
	go func() { held <- e.Hold(within(t, 30*time.Second)) }()
	eventually(t, "cut", func() bool { return g.mark.Load() == nil && e.ep.Down() })
	go func() {
		began := time.Now()
		_ = e.Close()
		closed <- time.Since(began)
	}()
	select {
	case err := <-held:
		if !errors.Is(err, errClosed) {
			t.Errorf("Hold: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Hold did not end")
	}
	t.Logf("Close took %v", <-closed)
	noneAbandoned(t)
}

func TestHoldWritesNoFile(t *testing.T) {
	d := start(t, testenv.Options{})
	o, _ := d.add(t, alice)
	b, _ := d.add(t, peer)
	other := openOK(t, b)
	home, dir := emptyEnv(t)
	state, cwd := t.TempDir(), t.TempDir()
	t.Setenv("MASH_STATE_DIR", state)
	t.Chdir(cwd)
	raw, err := os.ReadFile(o.Credentials)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, dir+"/"+alice+".creds", raw)
	t.Setenv("MASH_SERVER", d.env.URL)
	t.Setenv("MASH_DANGEROUSLY_SKIP_NATS_ENCRYPTION", "1")

	before := files(t, home, state, cwd)
	e := openOK(t, fromEnv(t))
	holdOK(t, e)
	sendOK(t, other, alice, "hello", SendOptions{})
	_, _ = other.Ask(within(t, 10*time.Second), alice, "hello")
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}
	if after := files(t, home, state, cwd); !reflect.DeepEqual(before, after) {
		t.Errorf("files before:\n%v\nafter:\n%v", before, after)
	}
}

// A loss with no holder named says only that another may have had the name: nobody may have taken it.
func TestLossWithoutAHolderNamed(t *testing.T) {
	_, a, _, _ := holdPair(t)
	e := openOK(t, a)
	for _, c := range []struct {
		lost endpoint.LeaseLostError
		want error
		says string
	}{
		{endpoint.LeaseLostError{Key: "k"}, ErrNotHeld,
			"mash: the name " + alice + " was given up because another program may have used it; " +
				"Close this Endpoint and Open a new one"},
		{endpoint.LeaseLostError{Key: "k", Host: "h", PID: "1"}, ErrNameHeld,
			"mash: another program took the name " + alice + " over; Close this Endpoint and Open a new one"},
	} {
		err := e.lossError(&c.lost)
		wantKind(t, err, c.want)
		if err.Error() != c.says {
			t.Errorf("host %q, pid %q: %q, want %q", c.lost.Host, c.lost.PID, err, c.says)
		}
		saidNothingInternal(t, err)
	}
}

// The mailbox is made anew: the name is given up and nobody is named. Hold returns that loss and takes nothing.
func TestHoldAfterALossWithoutAHolderDoesNotTakeTheName(t *testing.T) {
	d, a, _, other := holdPair(t)
	e := openOK(t, a)
	holdOK(t, e)
	sendOK(t, other, alice, "one", SendOptions{})
	old := receiveOK(t, e)
	js, ci := d.inbox(t, alice)
	ctx := context.Background()
	st, err := js.Stream(ctx, ci.Stream)
	if err != nil {
		t.Fatal(err)
	}
	if err := js.DeleteStream(ctx, ci.Stream); err != nil {
		t.Fatal(err)
	}
	if _, err := js.CreateStream(ctx, st.CachedInfo().Config); err != nil {
		t.Fatal(err)
	}
	if _, err := js.CreateConsumer(ctx, ci.Stream, ci.Config); err != nil {
		t.Fatal(err)
	}
	sendOK(t, other, alice, "new", SendOptions{})
	select {
	case <-e.kept:
	case <-time.After(90 * time.Second):
		t.Fatal("the name was not given up")
	}
	lost := e.holding()
	wantKind(t, lost, ErrNotHeld)
	wantKind(t, e.Confirm(within(t, 5*time.Second), old), ErrNotHeld)
	if err := e.Hold(within(t, 5*time.Second)); err != lost {
		t.Errorf("Hold: %v, want the loss", err)
	}
	holdOK(t, openOK(t, a)) // nobody has the name
}
