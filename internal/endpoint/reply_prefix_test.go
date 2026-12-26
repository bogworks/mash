package endpoint

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/bogworks/mash/internal/store"
	"github.com/bogworks/mash/internal/testenv"
)

// replies notes the reply subject of every request that nc sees on subjects.
type replies struct {
	mu   sync.Mutex
	seen []string // subject and reply subject
}

func tapReplies(t *testing.T, nc *nats.Conn, subjects ...string) *replies {
	t.Helper()
	r := &replies{}
	for _, s := range subjects {
		if _, err := nc.Subscribe(s, func(m *nats.Msg) {
			r.mu.Lock()
			defer r.mu.Unlock()
			r.seen = append(r.seen, m.Subject+" "+m.Reply)
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := nc.Flush(); err != nil {
		t.Fatal(err)
	}
	return r
}

// of is the reply subjects of the requests on subjects that start with prefix.
func (r *replies) of(prefix string) (out []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, s := range r.seen {
		if subj, reply, _ := strings.Cut(s, " "); strings.HasPrefix(subj, prefix) {
			out = append(out, reply)
		}
	}
	return out
}

// connPrefix is the prefix under which the library puts nc's reply subjects.
func connPrefix(t *testing.T, e *Endpoint) string {
	t.Helper()
	p := e.nc.Opts.InboxPrefix
	secret, ok := strings.CutPrefix(p, e.ident.InboxPrefix()+".")
	if !ok || !s5Hex32.MatchString(secret) {
		t.Fatalf("the prefix %q is not the endpoint's own and 16 random bytes", p)
	}
	return p + "."
}

// No request that an endpoint sends where peers may listen, all but mail, names a subject under its connection's prefix,
// with the S5 switch on or off.
func TestPeersDoNotSeeTheConnectionsPrefix(t *testing.T) {
	for _, on := range []bool{false, true} {
		t.Run(fmt.Sprintf("switch %v", on), func(t *testing.T) {
			if on {
				s5Switch.Store(s5On())
				t.Cleanup(func() { s5Switch.Store(nil) })
			}
			f := newFixture(t, "a", "b")
			f.serve(t, "b", func(e *Endpoint, p PromptEvent) { _ = e.Reply(p.RequestID, "pong", true) })
			peer := tapReplies(t, f.e.ConnAs(t, f.creds["b"], tkey("b")), "$SRV.>", mustSubj(taddr("b")).Prompt, "agents.hb."+f.e.Owner+".*.*")
			all := tapReplies(t, f.e.Conn(t, f.e.AdminCreds), "$SRV.>", "agents.prompt.>", "agents.status.>", "agents.hb.>", "_INBOX.>")
			ctx := context.Background()
			a, err := OpenClientWith(ctx, f.cfg("a"), ClientOptions{FullDirectory: true})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(a.Close)
			f.serve(t, "a", noPrompt) // and what a session sends by itself
			if err := a.awaitPresence(ctx, a.startPresence()); err != nil {
				t.Fatal(err)
			}
			subj, err := Discover(ctx, a.nc, taddr("b"))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := a.DiscoverRecipient(ctx, tdot("b")); err != nil {
				t.Fatal(err)
			}
			var out bytes.Buffer
			if err := a.Prompt(ctx, subj, "ping", &out); err != nil || out.String() != "pong" {
				t.Fatalf("prompt: %q, %v", out.String(), err)
			}
			soon(t, "the requests", func() bool { return len(peer.of("$SRV.")) >= 3 && len(peer.of("agents.prompt.")) == 1 })
			soon(t, "a heartbeat", func() bool { return len(all.of(mustSubj(taddr("a")).HB)) > 0 })
			asked := 0
			for _, s := range append(peer.of(""), all.of("")...) {
				if strings.HasPrefix(s, connPrefix(t, a)) {
					t.Errorf("a peer sees the reply subject %q", s)
				}
				if s == "" {
					continue
				}
				asked++
				if tok := s[strings.LastIndex(s, ".")+1:]; strings.Count(s, ".") != 3 || !s5Hex32.MatchString(tok) {
					t.Errorf("the reply subject %q is not an endpoint's prefix and 16 random bytes", s)
				}
			}
			if asked < 8 { // each of the two taps has four
				t.Errorf("%d reply subjects seen", asked)
			}
		})
	}
}

// What only the server answers takes its reply subject under the connection's prefix, which no two connections share.
func TestServerRepliesGoWhereNobodyCanGuess(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFixture(t, "a", "b")
	tap := tapReplies(t, f.e.Conn(t, f.e.AdminCreds), "$JS.API.>", "agents.mail.>")
	var last string
	for range 2 {
		a := f.client(t, "a")
		secret := connPrefix(t, a)
		if secret == last {
			t.Fatalf("two connections have the prefix %q", secret)
		}
		last = secret
		if _, err := a.Send(ctx, tdot("a"), "to myself", 0); err != nil {
			t.Fatal(err)
		}
		if _, err := a.Read(ctx, 1); err != nil {
			t.Fatal(err)
		}
		js, err := jetstream.New(a.nc)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := js.Stream(ctx, taddr("a").InboxStream()); err != nil {
			t.Fatal(err)
		}
		for _, kind := range []string{"$JS.API.DIRECT.GET.inbox", "$JS.API.STREAM.INFO.", "agents.mail."} {
			soon(t, kind, func() bool {
				return slices.ContainsFunc(tap.of(kind), func(s string) bool { return strings.HasPrefix(s, secret) })
			})
		}
		a.Close()
	}
	for _, s := range append(tap.of("$JS.API.DIRECT.GET."), tap.of("agents.mail.")...) {
		if strings.HasPrefix(s, taddr("a").InboxPrefix()) && strings.Count(s, ".") < 5 {
			t.Errorf("the reply subject %q has no secret", s)
		}
	}
}

// Another endpoint has the server deliver its own mail to the reply subjects of this one, as far as it can work them
// out, while a read waits. The read returns the right message.
func TestAReadIsNotAnsweredFromAnotherInbox(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFixture(t, "a", "b")
	cfg := f.cfg("a")
	cfg.URL = testenv.NewRTTProxy(t, f.e.URL, 100*time.Millisecond).URL() // each read waits this long and more
	a, err := OpenClient(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.Close)
	b := f.client(t, "b")
	if _, err := b.Send(ctx, tdot("a"), "the right one", 0); err != nil {
		t.Fatal(err)
	}
	peer := f.e.ConnAs(t, f.creds["b"], tkey("b"))
	const n = 60
	for range n {
		if _, err := peer.Request(taddr("b").MailSubject(), []byte("not for a"), 10*time.Second); err != nil {
			t.Fatal(err)
		}
	}
	// The NUID comes after others of the process, which mail and heartbeats show.
	tok := strings.Split(a.nc.NewRespInbox(), ".")
	guess := taddr("a").InboxPrefix() + "." + tok[len(tok)-2] + ".x"
	// The server delivers only where somebody listens.
	heard := tapReplies(t, f.e.Conn(t, f.e.AdminCreds), guess)
	next := "$JS.API.CONSUMER.MSG.NEXT." + taddr("b").InboxStream() + "." + store.Consumer
	type read struct {
		text string
		err  error
	}
	got := make(chan read, 1)
	go func() {
		m, err := a.Read(ctx, 1)
		got <- read{string(m.Body), err}
	}()
	sent := 0
	for {
		select {
		case r := <-got:
			if r.err != nil || !strings.Contains(r.text, "the right one") {
				t.Errorf("after %d deliveries of another inbox's mail the read returns %q, %v", sent, r.text, r.err)
			}
			if len(heard.of("")) == 0 {
				t.Error("nothing was delivered: this test shows nothing")
			}
			return
		case <-time.After(5 * time.Millisecond):
			if sent < n {
				sent++
				if err := peer.PublishRequest(next, guess, []byte(`{"batch":1,"no_wait":true}`)); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
}
