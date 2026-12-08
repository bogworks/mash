//go:build e2e

package policye2e

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"regexp"
	"strings"
	"testing"
	"time"
)

// token is a fresh word, so a message is told from every other by its text.
func token(prefix string) string {
	var b [4]byte
	_, _ = rand.Read(b[:])
	return prefix + "-" + hex.EncodeToString(b[:])
}

var refusedRE = regexp.MustCompile(`(?i)refused by policy|permissions? violation|not allowed|permission`)

// refused says whether a send or prompt result is the permission error of the server, shown to the sender.
func refused(r result) bool { return r.RC != 0 && refusedRE.MatchString(r.Out) }

type inboxRow struct {
	Number  int    `json:"number"`
	From    string `json:"from"`
	Trust   string `json:"trust"`
	Preview string `json:"preview"`
}

// inbox lists the messages in the mailbox of addr, read from its own mash.
func (d *deployment) inbox(ctx context.Context, t *testing.T, addr string) []inboxRow {
	t.Helper()
	r := d.mash_(ctx, addr, "inbox", "--json")
	if r.RC != 0 {
		t.Fatalf("mash inbox as %s failed", addr)
	}
	var v struct {
		Messages []inboxRow `json:"messages"`
	}
	if err := json.Unmarshal([]byte(r.Out), &v); err != nil {
		t.Fatalf("mash inbox as %s: %v", addr, err)
	}
	return v.Messages
}

// delivered says whether the mailbox of to holds the message with this text from from, and its trust label.
func (d *deployment) delivered(ctx context.Context, t *testing.T, to, from, text string) (bool, string) {
	t.Helper()
	for _, m := range d.inbox(ctx, t, to) {
		if m.From == from && strings.HasPrefix(m.Preview, text) {
			return true, m.Trust
		}
	}
	return false, ""
}

// mail sends text from from to to with the real mash and returns the result.
func (d *deployment) mail(ctx context.Context, from, to, text string) result {
	return d.mash_(ctx, from, "send", to, text)
}

// expectMail requires the mail to be delivered, signed (verified), at the receiver.
func (d *deployment) expectMail(ctx context.Context, t *testing.T, from, to string) {
	t.Helper()
	tok := token("mail")
	r := d.mail(ctx, from, to, tok)
	if r.RC != 0 {
		t.Errorf("mail %s -> %s: the sender got an error (exit %d), want delivered", from, to, r.RC)
		return
	}
	ok, trust := d.delivered(ctx, t, to, from, tok)
	if !ok {
		t.Errorf("mail %s -> %s: the sender was told it was sent but %s's inbox does not hold it", from, to, to)
	} else if trust != "verified" {
		t.Errorf("mail %s -> %s: delivered with trust %q, want verified (signed)", from, to, trust)
	} else {
		step(t, "mail %s -> %s: delivered, trust verified", from, to)
	}
}

// expectMailRefused requires the sender to get the permission error and the receiver to hold nothing.
func (d *deployment) expectMailRefused(ctx context.Context, t *testing.T, from, to string) {
	t.Helper()
	tok := token("mail")
	r := d.mail(ctx, from, to, tok)
	if !refused(r) {
		t.Errorf("mail %s -> %s: sender result (exit %d) is not a permission error", from, to, r.RC)
	}
	if ok, _ := d.delivered(ctx, t, to, from, tok); ok {
		t.Errorf("mail %s -> %s: the message reached %s's inbox", from, to, to)
		return
	}
	if refused(r) {
		step(t, "mail %s -> %s: refused with a permission error at the sender; nothing in %s's inbox", from, to, to)
	}
}

// promptRun starts a prompt from from to to in the background.
func (d *deployment) promptRun(ctx context.Context, from, to, text string) <-chan result {
	ch := make(chan result, 1)
	go func() {
		// the receiver's registration answers a moment after its connection: retry while it is not yet there
		var r result
		for i := 0; i < 10; i++ {
			r = d.mash_(ctx, from, "prompt", to, text)
			if !strings.Contains(r.Out, "is not online") {
				break
			}
			time.Sleep(2 * time.Second)
		}
		ch <- r
	}()
	return ch
}

// waitPrompt waits for a live prompt event at the receiver's serve whose text holds tok.
func waitPrompt(p *serveProc, tok string, wait time.Duration) (event, bool) {
	deadline := time.After(wait)
	for {
		select {
		case e := <-p.Events:
			if e.RequestID != "" && strings.Contains(e.Text, tok) {
				return e, true
			}
		case <-deadline:
			return event{}, false
		}
	}
}

// expectPrompt requires the prompt to reach the receiver, signed, and its answer to come back to the sender.
func (d *deployment) expectPrompt(ctx context.Context, t *testing.T, from, to string) {
	t.Helper()
	rcv := d.startServe(ctx, t, to)
	tok := token("prompt")
	res := d.promptRun(ctx, from, to, tok)
	e, ok := waitPrompt(rcv, tok, 30*time.Second)
	if !ok {
		t.Errorf("prompt %s -> %s: the prompt did not reach %s", from, to, to)
		return
	}
	if !strings.Contains(e.Text, "verified") {
		t.Errorf("prompt %s -> %s: the prompt at the receiver is not labelled verified: %q", from, to, e.Text)
	}
	ans := "answer-" + tok
	if _, isErr, err := rcv.call(ctx, "reply", map[string]any{"request_id": e.RequestID, "text": ans}); err != nil || isErr {
		t.Errorf("prompt %s -> %s: the receiver's reply failed (%v)", from, to, err)
	}
	select {
	case r := <-res:
		if r.RC != 0 || !strings.Contains(r.Out, ans) {
			t.Errorf("prompt %s -> %s: the sender did not get the answer (exit %d)", from, to, r.RC)
			return
		}
		step(t, "prompt %s -> %s: delivered, trust verified, answered", from, to)
	case <-time.After(30 * time.Second):
		t.Errorf("prompt %s -> %s: no result at the sender", from, to)
	}
}

// promptRefusedBound is how long a refused prompt may take to fail at the sender.
const promptRefusedBound = 10 * time.Second

// expectPromptRefused requires the sender to get the permission error and the receiver to see no prompt.
func (d *deployment) expectPromptRefused(ctx context.Context, t *testing.T, from, to string) {
	t.Helper()
	rcv := d.startServe(ctx, t, to)
	tok := token("prompt")
	start := time.Now()
	r := <-d.promptRun(ctx, from, to, tok)
	if !refused(r) {
		t.Errorf("prompt %s -> %s: sender result (exit %d) is not a permission error", from, to, r.RC)
	}
	// AT-002: a denied prompt is a permission error at the client at once, not a timeout after the reply wait.
	if took := time.Since(start); took > promptRefusedBound {
		t.Errorf("prompt %s -> %s: the refusal took %v, more than %v", from, to, took.Round(time.Second), promptRefusedBound)
	}
	if !strings.Contains(r.Out, "refused by policy") {
		t.Errorf("prompt %s -> %s: the sender did not get the refusal error (exit %d)", from, to, r.RC)
	}
	if _, got := waitPrompt(rcv, tok, 3*time.Second); got {
		t.Errorf("prompt %s -> %s: the prompt reached %s", from, to, to)
		return
	}
	if refused(r) {
		step(t, "prompt %s -> %s: refused with a permission error at the sender; %s saw no prompt", from, to, to)
	}
}
