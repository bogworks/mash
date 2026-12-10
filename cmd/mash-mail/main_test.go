package main

import (
	"bytes"
	"context"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/bogworks/mash/internal/cmdcore"
	"github.com/bogworks/mash/internal/config"
	"github.com/bogworks/mash/internal/mailmode"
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

// A message that came through Run is new until it is read, and not after (#2528).
func TestAReadMessageIsNoLongerNew(t *testing.T) {
	b := &box{arrived: map[int]bool{1: true, 2: true}}
	if !b.shown(1) {
		t.Error("message 1 arrived and was not new when it was read")
	}
	if b.shown(1) {
		t.Error("message 1 is still new after it was read")
	}
	if !b.arrived[2] {
		t.Error("reading message 1 cleared message 2")
	}
}
