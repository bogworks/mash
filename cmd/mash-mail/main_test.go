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
	ch := make(chan mailmode.Batch)
	got := make(chan mailmode.Batch, 1)
	go func() { got <- <-ch }()
	// The receiver holds the batch without Take; the wait runs out.
	err := offer(context.Background(), ch, []mailmode.Header{{Number: 1}}, 30*time.Millisecond)
	if err == nil {
		t.Fatal("an untaken batch was reported as shown")
	}
	b := <-got
	if b.Take() {
		t.Error("a withdrawn batch was taken: it would be shown and acked twice")
	}
}

func TestOfferShownIsAckedOnceDoneIsCalled(t *testing.T) {
	ch := make(chan mailmode.Batch)
	go func() { b := <-ch; time.Sleep(10 * time.Millisecond); b.Take(); b.Done(nil) }()
	if err := offer(context.Background(), ch, nil, time.Second); err != nil {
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

func TestDeliverShowsARefusedReadAsARefusedRowAndSkipsAGoneOne(t *testing.T) {
	arrivals := make(chan mailmode.Batch, 1)
	b := &box{ctx: context.Background(), arrivals: arrivals, arrived: map[int]bool{},
		read: func(_ context.Context, r endpoint.MsgRef) (render.Mail, error) {
			switch r.Seq {
			case 4:
				return render.Mail{}, &endpoint.RefusedMessageError{Seq: 4, Class: "malformed"}
			case 5:
				return render.Mail{}, &endpoint.NoMessageError{Seq: 5, Endpoint: "x"}
			case 6:
				return render.Mail{}, &endpoint.RefusedMessageError{Seq: 6}
			}
			return render.Mail{}, errors.New("unexpected")
		}}
	go func() {
		bt := <-arrivals
		bt.Take()
		bt.Done(nil)
	}()
	if err := b.deliver("", map[string]string{"seqs": "4,5,6"}); err != nil {
		t.Fatal(err)
	}
	if !b.arrived[4] || !b.arrived[6] || b.arrived[5] {
		t.Fatalf("arrived = %v: want 4 and 6 marked, 5 not", b.arrived)
	}
	// The same rows List shows.
	h := b.header(render.Mail{Seq: 4, Refused: "malformed"}, true)
	if h.From != "?" || h.Trust != "refused" || h.Kind != "-" || h.Preview != "malformed" || !h.At.IsZero() {
		t.Fatalf("header = %+v", h)
	}
}

func TestDeliverOfferedRefusedHeadersAreNotDropped(t *testing.T) {
	arrivals := make(chan mailmode.Batch, 1)
	b := &box{ctx: context.Background(), arrivals: arrivals, arrived: map[int]bool{},
		read: func(_ context.Context, r endpoint.MsgRef) (render.Mail, error) {
			if r.Seq == 5 {
				return render.Mail{}, &endpoint.NoMessageError{Seq: 5, Endpoint: "x"}
			}
			return render.Mail{}, &endpoint.RefusedMessageError{Seq: r.Seq, Class: "malformed"}
		}}
	got := make(chan []mailmode.Header, 1)
	go func() {
		bt := <-arrivals
		bt.Take()
		got <- bt.Headers
		bt.Done(nil)
	}()
	if err := b.deliver("", map[string]string{"seqs": "4,5"}); err != nil {
		t.Fatal(err)
	}
	hs := <-got
	if len(hs) != 1 || hs[0].Number != 4 || hs[0].Trust != "refused" || hs[0].From != "?" || hs[0].Preview != "malformed" || !hs[0].New {
		t.Fatalf("offered %+v: want one refused row for 4", hs)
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
