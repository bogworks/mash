package main

import (
	"bytes"
	"context"
	"errors"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/bogworks/mash/internal/cmdcore"
	"github.com/bogworks/mash/internal/config"
	"github.com/bogworks/mash/internal/endpoint"
	"github.com/bogworks/mash/internal/mailmode"
	"github.com/bogworks/mash/internal/render"
)

// The test imports mash only for the variable and the line it names; the
// import boundary test looks at non-test files.

func TestHelpStillWarnsWhenEncryptionIsOff(t *testing.T) {
	t.Setenv(config.SkipEncryptionEnv, "1")
	var out, errb bytes.Buffer
	if code := run([]string{"--help"}, strings.NewReader(""), &out, &errb); code != 0 {
		t.Fatalf("exit %d", code)
	}
	if got := strings.Count(errb.String(), config.SkipEncryptionWarning); got != 1 {
		t.Errorf("warning printed %d times, stderr: %q", got, errb.String())
	}
	if !strings.Contains(out.String(), "Usage: mash-mail") {
		t.Errorf("help missing: %q", out.String())
	}
}

func TestBadArgumentsWarnOnce(t *testing.T) {
	t.Setenv(config.SkipEncryptionEnv, "1")
	var errb bytes.Buffer
	if code := run([]string{"x"}, strings.NewReader(""), &bytes.Buffer{}, &errb); code != 2 {
		t.Fatalf("exit %d", code)
	}
	if got := strings.Count(errb.String(), config.SkipEncryptionWarning); got != 1 {
		t.Errorf("warning printed %d times, stderr: %q", got, errb.String())
	}
}

func TestStartupFailureWrapsAndKeepsTheHintOnItsOwnLine(t *testing.T) {
	e := cmdcore.NoCredentials("acme.dev.alice", "~/.config/mash/"+strings.Repeat("endpoints/", 12)+"alice.creds")
	got := startupLines(e.Msg, e.Hint)
	lines := strings.Split(strings.TrimSuffix(got, "\n"), "\n")
	for _, l := range lines {
		if len([]rune(l)) > 80 {
			t.Errorf("line over 80: %q", l)
		}
	}
	if lines[len(lines)-1] != "mash doctor" || !strings.HasPrefix(lines[0], "mash-mail: acme.dev.alice has no credentials") {
		t.Errorf("lines: %q", lines)
	}
}

func TestSeveralEndpointsSaysWhatToSet(t *testing.T) {
	e := cmdcore.NoEndpoint(cmdcore.SeveralInstalled, "inbox", []string{"acme.dev.bob", "acme.dev.alice"})
	got := startupLines(e.Msg, "set MASH_ENDPOINT=<address> and run mash-mail again")
	if !strings.HasSuffix(got, "\nset MASH_ENDPOINT=<address> and run mash-mail again\n") {
		t.Errorf("got %q", got)
	}
}

func TestRelayShowsTheDottedOrigin(t *testing.T) {
	if got := relayDisplay("acme_dev_bob #9"); got != "acme.dev.bob #9" {
		t.Errorf("got %q", got)
	}
	if got := relayDisplay("team-a #9"); got != "team-a #9" {
		t.Errorf("got %q", got)
	}
}

func TestOfferWithdrawsABatchNobodyTakes(t *testing.T) {
	ch := make(chan mailmode.Batch)
	err := offer(context.Background(), ch, []mailmode.Header{{Number: 1}}, 30*time.Millisecond)
	if err == nil {
		t.Fatal("a batch nobody took was reported as shown")
	}
	select {
	case b := <-ch:
		t.Fatalf("batch still offered: %+v", b)
	case <-time.After(20 * time.Millisecond):
	}
}

func TestOfferedBatchTakenAfterWithdrawalIsRefusedOnce(t *testing.T) {
	// The buffer is the receiver that holds the batch without Take: no
	// goroutine has to be scheduled in time for the batch to be sent.
	ch := make(chan mailmode.Batch, 1)
	// On a loaded host the wait can run out before the send: offer again,
	// for longer, until the batch is held.
	for wait := 30 * time.Millisecond; wait < time.Minute; wait *= 2 {
		if err := offer(context.Background(), ch, []mailmode.Header{{Number: 1}}, wait); err == nil {
			t.Fatal("an untaken batch was reported as shown")
		}
		select {
		case b := <-ch:
			if b.Take() {
				t.Error("a withdrawn batch was taken: it would be shown and acked twice")
			}
			return
		default:
		}
	}
	t.Fatal("offer never sent the batch")
}

func TestOfferShownIsAckedOnceDoneIsCalled(t *testing.T) {
	ch := make(chan mailmode.Batch)
	go func() { b := <-ch; time.Sleep(10 * time.Millisecond); b.Take(); b.Done(nil) }()
	// offer returns as soon as Done is called; the long wait is only a bound.
	if err := offer(context.Background(), ch, nil, time.Minute); err != nil {
		t.Fatal(err)
	}
}

func TestToIntHoldsAtTheLargestInt(t *testing.T) {
	if got := toInt(7); got != 7 {
		t.Fatalf("toInt(7) = %d", got)
	}
	if got := toInt(math.MaxUint64); got != math.MaxInt {
		t.Fatalf("toInt(MaxUint64) = %d, want MaxInt", got)
	}
}

func TestDeliverOfARefusedReadReturnsAnErrorSoNothingIsAcked(t *testing.T) {
	var refused *endpoint.RefusedMessageError
	arrivals := make(chan mailmode.Batch, 1)
	b := &box{ctx: context.Background(), arrivals: arrivals, arrived: map[int]bool{},
		read: func(_ context.Context, r endpoint.MsgRef) (render.Mail, error) {
			switch r.Seq {
			case 4:
				return render.Mail{Seq: 4, From: "a"}, nil
			case 5:
				return render.Mail{}, &endpoint.RefusedMessageError{Seq: 5, Class: "malformed"}
			}
			return render.Mail{}, errors.New("unexpected")
		}}
	err := b.deliver("", map[string]string{"seqs": "4,5"})
	if !errors.As(err, &refused) {
		t.Fatalf("deliver = %v: want the refused error, so the endpoint naks the batch", err)
	}
	if len(b.arrived) != 0 || len(arrivals) != 0 {
		t.Fatalf("arrived %v, offered %d: a batch with a refused re-read is not offered or marked", b.arrived, len(arrivals))
	}
}

func TestDeliverSkipsAGoneMessageAndOffersTheRest(t *testing.T) {
	arrivals := make(chan mailmode.Batch, 1)
	b := &box{ctx: context.Background(), arrivals: arrivals, arrived: map[int]bool{},
		read: func(_ context.Context, r endpoint.MsgRef) (render.Mail, error) {
			if r.Seq == 5 {
				return render.Mail{}, &endpoint.NoMessageError{Seq: 5, Endpoint: "x"}
			}
			return render.Mail{Seq: r.Seq, From: "a"}, nil
		}}
	got := make(chan []mailmode.Header, 1)
	go func() {
		bt := <-arrivals
		bt.Take()
		got <- bt.Headers
		bt.Done(nil)
	}()
	if err := b.deliver("", map[string]string{"seqs": "4,5,6"}); err != nil {
		t.Fatal(err)
	}
	var hs []mailmode.Header
	select {
	case hs = <-got:
	case <-time.After(10 * time.Second):
		t.Fatal("deliver returned without offering a batch")
	}
	if len(hs) != 2 || hs[0].Number != 4 || hs[1].Number != 6 || !b.arrived[4] || !b.arrived[6] || b.arrived[5] {
		t.Fatalf("offered %+v, arrived %v: want 4 and 6 only", hs, b.arrived)
	}
}

func TestDeliverOfAllGoneOffersNothing(t *testing.T) {
	b := &box{ctx: context.Background(), arrived: map[int]bool{},
		read: func(_ context.Context, r endpoint.MsgRef) (render.Mail, error) {
			return render.Mail{}, &endpoint.NoMessageError{Seq: r.Seq, Endpoint: "x"}
		}}
	if err := b.deliver("", map[string]string{"seqs": "5"}); err != nil || len(b.arrived) != 0 {
		t.Fatalf("err %v arrived %v", err, b.arrived)
	}
}

// After a command on an arrived message, the list marks it N only if it has not been displayed (REQ-007).
// The real loop drives the real Read and then List.
func TestOnlyADisplayClearsTheNewMark(t *testing.T) {
	for _, c := range []struct {
		name, in string
		isNew    bool
	}{
		{"not read", "h\n", true},
		{"typed", "1\nh\n", false},
		{"next", "n\nh\n", false},
		{"reply with an empty body", "r 1\n\n.\nh\n", true},
		{"reply abandoned", "R 1\n", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			b := &box{ctx: context.Background(), owner: "acme", arrived: map[int]bool{1: true},
				read: func(_ context.Context, r endpoint.MsgRef) (render.Mail, error) {
					return render.Mail{Seq: r.Seq, From: "acme_dev_bob", Body: []byte("hello")}, nil
				},
				inbox: func(_ context.Context, q endpoint.InboxQuery) (endpoint.InboxRead, error) {
					r := endpoint.InboxRead{State: endpoint.InboxState{Total: 1, AckFloor: 1}}
					if q.After < 1 { // List(0), the headers command
						r.Mail = []render.Mail{{Seq: 1, From: "acme_dev_bob", Body: []byte("hello")}}
					}
					return r, nil
				}}
			// "reply abandoned" ends the input while the kind is asked for, so it lists afterwards.
			var out bytes.Buffer
			mailmode.Run(b, strings.NewReader(c.in), &out, nil)
			hs, err := b.List(0)
			if err != nil || len(hs) != 1 {
				t.Fatalf("list %+v, %v", hs, err)
			}
			if hs[0].New != c.isNew {
				t.Errorf("new = %v, want %v:\n%s", hs[0].New, c.isNew, out.String())
			}
		})
	}
}

// A display whose write failed is not a display.
func TestAFailedDisplayKeepsTheNewMark(t *testing.T) {
	b := &box{ctx: context.Background(), owner: "acme", arrived: map[int]bool{1: true},
		read: func(_ context.Context, r endpoint.MsgRef) (render.Mail, error) {
			return render.Mail{Seq: r.Seq, From: "acme_dev_bob", Body: []byte("hello")}, nil
		},
		inbox: func(context.Context, endpoint.InboxQuery) (endpoint.InboxRead, error) {
			return endpoint.InboxRead{}, nil
		}}
	mailmode.Run(b, strings.NewReader("1\n"), failingWriter{}, nil)
	if !b.arrived[1] {
		t.Error("a message that could not be written lost its new mark")
	}
}

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, errors.New("closed") }
