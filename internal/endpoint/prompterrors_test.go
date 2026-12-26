package endpoint

import (
	"bytes"
	"context"
	"errors"
	"regexp"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
)

// The commands print these texts.
func TestPromptErrorTexts(t *testing.T) {
	for _, c := range []struct {
		err  error
		want string
	}{
		{&NotOnlineError{Name: "o_dev_zed"}, "mash: o.dev.zed is not online (no SAP registration answered)"},
		{&NotOnlineError{Name: "o_dev_zed", Cause: context.DeadlineExceeded},
			"mash: o.dev.zed is not online (no SAP registration answered)"},
		{&PromptRefusedError{Code: "500", Desc: "no reply from the session"},
			"mash: prompt refused: 500 no reply from the session"},
		{&PromptSilentError{Wait: time.Minute, Err: nats.ErrTimeout, Ctx: context.DeadlineExceeded},
			"mash: prompt: no reply chunk within 1m0s: nats: timeout"},
	} {
		if got := c.err.Error(); got != c.want {
			t.Errorf("got %q\nwant %q", got, c.want)
		}
	}
}

func TestPromptWaitsEndWithTheContext(t *testing.T) {
	setS5Hook(t, s5On()) // the discovery with the checks on
	f := newFixture(t, "a", "b", "c")
	got := make(chan struct{}, 2)
	f.serve(t, "a", func(*Endpoint, PromptEvent) { got <- struct{}{} })
	b := f.client(t, "b")
	subj := mustSubj(taddr("a")).Prompt

	// c's genuine answer, taken while c serves. c stops with the subtest, so only the relay below answers for it.
	var genuine []byte
	t.Run("registration", func(t *testing.T) {
		f.serve(t, "c", noPrompt)
		inbox := secretInbox(b.Conn())
		sub, err := b.Conn().SubscribeSync(inbox)
		if err != nil {
			t.Fatal(err)
		}
		defer sub.Unsubscribe()
		if err := b.Conn().PublishRequest("$SRV.INFO.agents", inbox, nil); err != nil {
			t.Fatal(err)
		}
		for genuine == nil {
			m, err := sub.NextMsg(15 * time.Second)
			if err != nil {
				t.Fatal(err)
			}
			if bytes.Contains(m.Data, []byte(mustSubj(taddr("c")).Prompt)) {
				genuine = m.Data
			}
		}
	})
	if genuine == nil {
		t.Fatal("no registration of c")
	}

	// discover asks ep for c. The relay calls asked when the request arrives and answers after delay.
	discover := func(ctx context.Context, ep *Endpoint, delay time.Duration, asked func()) (string, error) {
		peer := f.e.Conn(t, f.e.AdminCreds)
		relay, err := peer.Subscribe("$SRV.INFO.agents", func(m *nats.Msg) {
			asked()
			time.Sleep(delay)
			_ = m.Respond(genuine)
		})
		if err != nil {
			t.Fatal(err)
		}
		defer relay.Unsubscribe()
		if err := peer.Flush(); err != nil {
			t.Fatal(err)
		}
		return ep.DiscoverRecipient(ctx, taddr("c").Flat())
	}

	// With EndDiscoveryWithContext the context ends the wait: a good answer that comes after that is not waited for.
	ending, err := OpenClientWith(context.Background(), f.cfg("b"),
		ClientOptions{FullDirectory: true, EndDiscoveryWithContext: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(ending.Close)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_, err = discover(ctx, ending, 200*time.Millisecond, cancel)
	var offline *NotOnlineError
	if !errors.As(err, &offline) || !errors.Is(err, context.Canceled) {
		t.Errorf("discovery that ends with the context: %v", err)
	}

	// Without it, as `mash prompt` has it, an answer after the context's deadline and inside the 2 s is still found.
	ctx, cancel = context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	found, err := discover(ctx, b, 700*time.Millisecond, func() {})
	if err != nil || found != mustSubj(taddr("c")).Prompt {
		t.Errorf("discovery that outlasts the context: %q, %v", found, err)
	}
	if ctx.Err() == nil {
		t.Error("the answer came before the deadline: nothing was tested")
	}

	// No answer in time: the text mash prompt has printed, and the deadline for errors.Is.
	ctx, cancel = context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	var out bytes.Buffer
	err = b.Prompt(ctx, subj, "x", &out)
	text := regexp.MustCompile(`^mash: prompt: no reply chunk within [0-9.]+(µs|ms|s): nats: timeout$`)
	if !errors.Is(err, context.DeadlineExceeded) || !errors.Is(err, nats.ErrTimeout) || !text.MatchString(err.Error()) {
		t.Errorf("deadline: %v", err)
	}

	// A cancel ends the wait, and the send is one that ended without a known outcome.
	ctx, cancel = context.WithCancel(context.Background())
	defer cancel()
	for len(got) > 0 {
		<-got
	}
	go func() {
		<-got
		cancel()
	}()
	b.refusals.mu.Lock()
	clear(b.refusals.dirty)
	b.refusals.mu.Unlock()
	done := make(chan error, 1)
	go func() { done <- b.Prompt(ctx, subj, "x", &out) }()
	select {
	case err = <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("Prompt did not end")
	}
	if !errors.Is(err, context.Canceled) {
		t.Errorf("cancel: %v", err)
	}
	b.refusals.mu.Lock()
	defer b.refusals.mu.Unlock()
	if b.refusals.dirty[subj] != 1 {
		t.Errorf("dirty %d", b.refusals.dirty[subj])
	}
}

func TestReload(t *testing.T) {
	f := newFixture(t, "a", "b")
	e := f.client(t, "a")
	if err := e.Reload(context.Background()); err != nil {
		t.Fatal(err)
	}
	fail := func(key string) error {
		if key == tkey("b") {
			return errors.New("no")
		}
		return nil
	}
	fetchRecordHook.Store(&fail)
	defer fetchRecordHook.Store(nil)
	err := e.Reload(context.Background())
	var p *PartialDirectoryError
	if !errors.As(err, &p) || p.Failed != 1 || p.Total < 2 {
		t.Fatalf("got %v", err)
	}
}
