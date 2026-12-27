package endpoint

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/micro"

	"github.com/bogworks/mash/internal/sap"
	"github.com/bogworks/mash/internal/sapsdk"
)

// serve runs name with its SAP service; prompts go to onPrompt.
func (f *fixture) serve(t *testing.T, name string, onPrompt func(*Endpoint, PromptEvent)) *Endpoint {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	ep, err := Open(ctx, f.cfg(name))
	if err != nil {
		t.Fatal(err)
	}
	if err := ep.StartService(ctx, func(p PromptEvent) { onPrompt(ep, p) }); err != nil {
		t.Fatal(err)
	}
	ev := &events{}
	done := make(chan struct{})
	go func() { _ = ep.Run(ctx, ev.deliver); close(done) }()
	t.Cleanup(func() { cancel(); <-done; ep.Close() })
	return ep
}

func noPrompt(*Endpoint, PromptEvent) {}

func TestRegistrationMetadata(t *testing.T) {
	f := newFixture(t, "a", "b")
	a := f.serve(t, "a", noPrompt)
	nc := f.e.ConnAs(t, f.creds["b"], tkey("b"))
	m, err := nc.Request("$SRV.INFO.agents", nil, 15*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	var info micro.Info
	if err := json.Unmarshal(m.Data, &info); err != nil {
		t.Fatal(err)
	}
	md := info.Metadata
	// agent stays the harness; the address is carried in owner, group and instance, and session is the flat key.
	if info.Name != "agents" || md["agent"] != "claude-code" || md["owner"] != f.e.Owner ||
		md["group"] != testGroup || md["instance"] != "a" || md["session"] != tkey("a") ||
		md["protocol_version"] != "0.3" || md["user_nkey"] != f.users["a"] || md["account"] != f.e.Account ||
		md["mail_subject"] != taddr("a").MailSubject() {
		t.Fatalf("service info %+v", info)
	}
	if _, ok := md["agent_token"]; ok {
		t.Fatalf("service info carries an agent_token: %+v", md)
	}
	if info.ID != a.Instance() {
		t.Fatalf("instance id %q vs %q", info.ID, a.Instance())
	}
	eps := map[string]micro.EndpointInfo{}
	for _, e := range info.Endpoints {
		eps[e.Name] = e
	}
	p, s := eps["prompt"], eps["status"]
	if p.Subject != mustSubj(taddr("a")).Prompt || p.QueueGroup != "agents" || p.Metadata["min_sender_trust"] != "signed" ||
		p.Metadata["max_payload"] != PromptMaxPayload() || p.Metadata["attachments_ok"] != "false" {
		t.Fatalf("prompt endpoint %+v", p)
	}
	if s.Subject != mustSubj(taddr("a")).Status || s.QueueGroup != "agents" {
		t.Fatalf("status endpoint %+v", s)
	}
	if _, ok := eps["mail"]; ok {
		t.Fatal("mail must be declared, not registered (it would answer the JetStream ack)")
	}
	if !sapsdk.VerifyIDSig(md["user_nkey"], md["account"], "claude-code", f.e.Owner, p.Subject, md["id_sig"]) {
		t.Fatal("id_sig does not verify")
	}
}

type hbPayload struct {
	Agent           string `json:"agent"`
	Owner           string `json:"owner"`
	Session         string `json:"session"`
	InstanceID      string `json:"instance_id"`
	TS              string `json:"ts"`
	IntervalS       int    `json:"interval_s"`
	ProtocolVersion string `json:"protocol_version"`
	Endpoints       map[string]struct {
		Subject  string            `json:"subject"`
		Metadata map[string]string `json:"metadata"`
	} `json:"endpoints"`
}

func TestHeartbeatSigned(t *testing.T) {
	f := newFixture(t, "a", "b")
	nc := f.e.ConnAs(t, f.creds["b"], tkey("b"))
	sub, err := nc.SubscribeSync(mustSubj(taddr("a")).HB)
	if err != nil {
		t.Fatal(err)
	}
	a := f.serve(t, "a", noPrompt)
	m, err := sub.NextMsg(3 * time.Second)
	if err != nil {
		t.Fatal("no heartbeat:", err)
	}
	var hb hbPayload
	if err := json.Unmarshal(m.Data, &hb); err != nil {
		t.Fatal(err)
	}
	if hb.Agent != "claude-code" || hb.Owner != "o" || hb.Session != tkey("a") || hb.InstanceID != a.Instance() ||
		hb.IntervalS != 30 || hb.ProtocolVersion != "0.3" ||
		hb.Endpoints["mail"].Subject != taddr("a").MailSubject() || hb.Endpoints["prompt"].Subject != mustSubj(taddr("a")).Prompt ||
		hb.Endpoints["prompt"].Metadata["min_sender_trust"] != "signed" {
		t.Fatalf("heartbeat %s", m.Data)
	}
	if res := sapsdk.VerifyLive(m.Header.Values(sap.HeaderName), m.Subject, m.Data, time.Now(), sapsdk.NewNonceSet(time.Minute), nil); res.Outcome != sapsdk.Admitted {
		t.Fatalf("heartbeat signature: %s", res.Outcome)
	}
}

func TestWhoShowsOnline(t *testing.T) {
	f := newFixture(t, "a", "b")
	f.serve(t, "a", noPrompt)
	b := f.serve(t, "b", noPrompt)
	// Presence is asked for, not heard: WhoFresh probes, and both running endpoints answer (ADR 0066).
	ps, err := b.WhoFresh(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if online := onlineSet(ps); !online["a"] || !online["b"] {
		t.Fatalf("presence %+v", ps)
	}
}

func TestStatusReply(t *testing.T) {
	f := newFixture(t, "a", "b")
	a := f.serve(t, "a", noPrompt)
	m, err := f.e.ConnAs(t, f.creds["b"], tkey("b")).Request(mustSubj(taddr("a")).Status, nil, 15*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	var hb hbPayload
	if err := json.Unmarshal(m.Data, &hb); err != nil || hb.InstanceID != a.Instance() || hb.Session != tkey("a") {
		t.Fatalf("status %s %v", m.Data, err)
	}
	if m.Header.Get(sap.HeaderName) != "" {
		t.Fatal("a status reply must not be signed (SAP §13.11)")
	}
}

func TestDiscoverAndPromptReply(t *testing.T) {
	f := newFixture(t, "a", "b")
	got := make(chan PromptEvent, 1)
	f.serve(t, "a", func(ep *Endpoint, p PromptEvent) {
		got <- p
		_ = ep.Reply(p.RequestID, "pong ", false)
		_ = ep.Reply(p.RequestID, "from a", true)
	})
	b := f.client(t, "b")
	subj, err := Discover(context.Background(), b.Conn(), taddr("a"))
	if err != nil || subj != mustSubj(taddr("a")).Prompt {
		t.Fatalf("discover: %q %v", subj, err)
	}
	var out bytes.Buffer
	if err := Prompt(context.Background(), b.Conn(), b.Identity(), tkey("b"), subj, "ping", &out); err != nil {
		t.Fatal(err)
	}
	if out.String() != "pong from a" {
		t.Fatalf("reply %q", out.String())
	}
	p := <-got
	if p.From != tkey("b") || p.Trust != sap.TrustVerified || p.Text != "ping" || p.RequestID == "" {
		t.Fatalf("event %+v", p)
	}
}

func TestPromptEnvelopeJSON(t *testing.T) {
	f := newFixture(t, "a", "b")
	got := make(chan PromptEvent, 1)
	f.serve(t, "a", func(ep *Endpoint, p PromptEvent) { got <- p; _ = ep.Reply(p.RequestID, "ok", true) })
	b := f.client(t, "b")
	chunks := promptRaw(t, b, mustSubj(taddr("a")).Prompt, []byte("  {\"prompt\":\"json hi\",\"extra\":1}"), true)
	if !strings.Contains(strings.Join(chunks, "|"), `"response"`) {
		t.Fatalf("chunks %q", chunks)
	}
	if p := <-got; p.Text != "json hi" {
		t.Fatalf("text %q", p.Text)
	}
}

// promptRaw sends a request (signed or not) and returns every reply message,
// rendering an error message as "ERR <code>" and the terminator as "END".
func promptRaw(t *testing.T, ep *Endpoint, subj string, payload []byte, sign bool) []string {
	t.Helper()
	nc := ep.Conn()
	inbox := nc.NewInbox()
	sub, err := nc.SubscribeSync(inbox)
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Unsubscribe()
	m := nats.NewMsg(subj)
	m.Reply = inbox
	m.Data = payload
	if sign {
		h, _ := ep.Identity().Sign(subj, payload, ep.Key(), time.Now(), "")
		m.Header.Set(sap.HeaderName, h.Encode())
	}
	if err := nc.PublishMsg(m); err != nil {
		t.Fatal(err)
	}
	var out []string
	for {
		r, err := sub.NextMsg(5 * time.Second)
		if err != nil {
			t.Fatalf("after %q: %v", out, err)
		}
		if code := r.Header.Get("Nats-Service-Error-Code"); code != "" {
			out = append(out, "ERR "+code)
			continue
		}
		if len(r.Data) == 0 && len(r.Header) == 0 {
			return append(out, "END")
		}
		out = append(out, string(r.Data))
	}
}

func TestPromptUnsigned401(t *testing.T) {
	f := newFixture(t, "a", "b")
	f.serve(t, "a", func(*Endpoint, PromptEvent) { t.Error("unsigned prompt reached the session") })
	got := promptRaw(t, f.client(t, "b"), mustSubj(taddr("a")).Prompt, []byte("hi"), false)
	if strings.Join(got, "|") != "ERR 401|END" {
		t.Fatalf("got %q", got)
	}
}

func TestPromptBadEnvelope400(t *testing.T) {
	f := newFixture(t, "a", "b")
	f.serve(t, "a", func(*Endpoint, PromptEvent) { t.Error("bad envelope reached the session") })
	b := f.client(t, "b")
	for _, body := range []string{`{"nope":1}`, `{bad json`, `{"prompt":"x","attachments":[{"filename":"f","content":"AA=="}]}`} {
		if got := promptRaw(t, b, mustSubj(taddr("a")).Prompt, []byte(body), true); strings.Join(got, "|") != "ERR 400|END" {
			t.Errorf("%s: got %q", body, got)
		}
	}
}

func TestPromptWorkingKeepaliveAndTimeout(t *testing.T) {
	oldK, oldT := PromptKeepalive, PromptTimeout
	PromptKeepalive, PromptTimeout = 50*time.Millisecond, 300*time.Millisecond
	t.Cleanup(func() { PromptKeepalive, PromptTimeout = oldK, oldT })
	f := newFixture(t, "a", "b")
	f.serve(t, "a", noPrompt) // never replies
	got := promptRaw(t, f.client(t, "b"), mustSubj(taddr("a")).Prompt, []byte("hello?"), true)
	joined := strings.Join(got, "|")
	if !strings.HasPrefix(joined, `{"type":"status","data":"ack"}`) || !strings.Contains(joined, `{"type":"status","data":"working"}`) ||
		!strings.HasSuffix(joined, "ERR 500|END") {
		t.Fatalf("got %q", got)
	}
}

func TestReplyUnknownRequest(t *testing.T) {
	f := newFixture(t, "a")
	a := f.serve(t, "a", noPrompt)
	if err := a.Reply("nope", "x", true); err == nil {
		t.Fatal("reply to an unknown request must fail")
	}
}

// Two final replies race: exactly one wins, and nothing follows the terminator.
func TestPromptNothingAfterTerminator(t *testing.T) {
	f := newFixture(t, "a", "b")
	results := make(chan error, 2)
	f.serve(t, "a", func(ep *Endpoint, p PromptEvent) {
		start := make(chan struct{})
		for i := 0; i < 2; i++ {
			go func(i int) { <-start; results <- ep.Reply(p.RequestID, fmt.Sprintf("answer %d", i), true) }(i)
		}
		close(start)
	})
	b := f.client(t, "b")
	nc := b.Conn()
	inbox := nc.NewInbox()
	sub, _ := nc.SubscribeSync(inbox)
	m := nats.NewMsg(mustSubj(taddr("a")).Prompt)
	m.Reply, m.Data = inbox, []byte("race")
	h, _ := b.Identity().Sign(m.Subject, m.Data, tkey("b"), time.Now(), "")
	m.Header.Set(sap.HeaderName, h.Encode())
	if err := nc.PublishMsg(m); err != nil {
		t.Fatal(err)
	}
	var seen []string
	ended := false
	for {
		r, err := sub.NextMsg(700 * time.Millisecond)
		if err != nil {
			break
		}
		if len(r.Data) == 0 && len(r.Header) == 0 {
			if ended {
				t.Fatal("two terminators")
			}
			ended = true
			continue
		}
		if ended {
			t.Fatalf("a chunk after the terminator: %s (stream %q)", r.Data, seen)
		}
		seen = append(seen, string(r.Data))
	}
	if !ended {
		t.Fatalf("no terminator: %q", seen)
	}
	ok := 0
	for i := 0; i < 2; i++ {
		if <-results == nil {
			ok++
		}
	}
	if ok != 1 {
		t.Fatalf("%d replies succeeded; exactly one may", ok)
	}
}

// A StartService that fails after registering (here the flush) leaves its service stopped: it would otherwise take
// prompts with no heartbeat (codex H1 on #20). It stays installed, so a callback from before the stop finds it.
func TestStartServiceFailureLeavesNoService(t *testing.T) {
	old := serviceFlush
	serviceFlush = func(context.Context, *nats.Conn) error { return errors.New("simulated flush timeout") }
	t.Cleanup(func() { serviceFlush = old })
	f := newFixture(t, "a", "b")
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	ep, err := Open(ctx, f.cfg("a"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(ep.Close)
	if err := ep.StartService(ctx, func(PromptEvent) {}); err == nil || !strings.Contains(err.Error(), "simulated flush timeout") {
		t.Fatalf("StartService: %v", err)
	}
	if s := ep.svc(); s == nil {
		t.Fatal("the failed service was removed: a prompt callback still running would find none")
	} else {
		select {
		case <-s.quit: // stopped: no heartbeat, no endpoints
		default:
			t.Fatal("the failed service was not stopped")
		}
	}
	nc := f.e.ConnAs(t, f.creds["b"], tkey("b"))
	if _, err := nc.Request("$SRV.INFO.agents", nil, 500*time.Millisecond); err == nil {
		t.Fatal("the failed service still answers $SRV.INFO")
	}
}

func TestPromptLimit(t *testing.T) {
	f := newFixture(t, "a", "b")
	got := make(chan PromptEvent, 4)
	a := f.serve(t, "a", func(ep *Endpoint, p PromptEvent) { got <- p; _ = ep.Reply(p.RequestID, "ok", true) })
	b := f.client(t, "b")

	at := strings.Repeat("x", MaxPromptBytes)
	var out bytes.Buffer
	if err := Prompt(context.Background(), b.Conn(), b.Identity(), tkey("b"), mustSubj(taddr("a")).Prompt, at, &out); err != nil || out.String() != "ok" {
		t.Fatalf("at the limit: %q %v", out.String(), err)
	}
	if p := <-got; p.Text != at {
		t.Fatalf("delivered %d bytes, want %d", len(p.Text), len(at))
	}

	over := at + "x"
	// Raw, past the client's own check: the service answers the error and nothing else, with no ack.
	if r := promptRaw(t, b, mustSubj(taddr("a")).Prompt, []byte(over), true); strings.Join(r, "|") != "ERR "+PromptTooLargeCode+"|END" {
		t.Fatalf("over the limit: %q", r)
	}
	// The same in an envelope.
	env, _ := json.Marshal(map[string]string{"prompt": over})
	if r := promptRaw(t, b, mustSubj(taddr("a")).Prompt, env, true); strings.Join(r, "|") != "ERR "+PromptTooLargeCode+"|END" {
		t.Fatalf("envelope over the limit: %q", r)
	}
	// What the caller's Prompt returns for the service's refusal.
	err := promptSend(context.Background(), b.Conn(), b.Identity(), tkey("b"), mustSubj(taddr("a")).Prompt, over, &out)
	want := "prompt_too_large: a live prompt is at most 32768 bytes; send the longer text as mail"
	if err == nil || !strings.Contains(err.Error(), PromptTooLargeCode) || !strings.Contains(err.Error(), want) {
		t.Fatalf("service refusal: %v", err)
	}
	// And the client's pre-check says the same before sending.
	if err := Prompt(context.Background(), b.Conn(), b.Identity(), tkey("b"), mustSubj(taddr("a")).Prompt, over, &out); err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("client pre-check: %v", err)
	}
	select {
	case p := <-got:
		t.Fatalf("the session was told of an oversized prompt (%d bytes)", len(p.Text))
	case <-time.After(200 * time.Millisecond):
	}
	svc := a.svc()
	svc.mu.Lock()
	open := len(svc.prompts)
	svc.mu.Unlock()
	if open != 0 {
		t.Fatalf("%d request ids are open after refused prompts", open)
	}
}

// parseMaxPayload reads SAP's max_payload grammar: a count and B, KB, MB or GB, base 1024.
func parseMaxPayload(t *testing.T, s string) int {
	t.Helper()
	m := regexp.MustCompile(`^(\d+)(B|KB|MB|GB)$`).FindStringSubmatch(s)
	if m == nil {
		t.Fatalf("max_payload %q is not SAP's \\d+(B|KB|MB|GB)", s)
	}
	n, _ := strconv.Atoi(m[1])
	return n * map[string]int{"B": 1, "KB": 1 << 10, "MB": 1 << 20, "GB": 1 << 30}[m[2]]
}

// The advertised max_payload and the enforced prompt limit are one number: a caller that trusts the advertisement
// is never refused for a prompt within it, and a prompt over MaxPromptBytes is still refused.
func TestPromptAdvertisedMaxPayloadMatchesTheLimit(t *testing.T) {
	f := newFixture(t, "a", "b")
	a := f.serve(t, "a", func(ep *Endpoint, p PromptEvent) { _ = ep.Reply(p.RequestID, "ok", true) })
	b := f.client(t, "b")

	nc := f.e.ConnAs(t, f.creds["b"], tkey("b"))
	m, err := nc.Request("$SRV.INFO.agents", nil, 15*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	var info micro.Info
	if err := json.Unmarshal(m.Data, &info); err != nil {
		t.Fatal(err)
	}
	var advertised string
	for _, e := range info.Endpoints {
		if e.Name == "prompt" {
			advertised = e.Metadata["max_payload"]
		}
	}
	got := parseMaxPayload(t, advertised)
	if advertised != "32KB" || got != MaxPromptBytes {
		t.Fatalf("advertised max_payload %q is %d bytes, want exactly MaxPromptBytes %d (\"32KB\")", advertised, got, MaxPromptBytes)
	}
	if parseMaxPayload(t, a.promptMetadata()["max_payload"]) != got {
		t.Fatalf("registered and built metadata differ")
	}

	// send publishes a signed request built as mash prompt builds it and returns the request and every reply.
	send := func(textLen int) (*nats.Msg, []string) {
		t.Helper()
		req, err := promptMsg(b.Identity(), tkey("b"), mustSubj(taddr("a")).Prompt, secretInbox(b.Conn()), strings.Repeat("x", textLen))
		if err != nil {
			t.Fatal(err)
		}
		if len(req.Header.Get(sap.HeaderName)) == 0 {
			t.Fatal("the request is not signed")
		}
		sub, err := b.Conn().SubscribeSync(req.Reply)
		if err != nil {
			t.Fatal(err)
		}
		defer sub.Unsubscribe()
		if err := b.Conn().PublishMsg(req); err != nil {
			t.Fatal(err)
		}
		var out []string
		for {
			r, err := sub.NextMsg(5 * time.Second)
			if err != nil {
				t.Fatalf("after %q: %v", out, err)
			}
			if code := r.Header.Get("Nats-Service-Error-Code"); code != "" {
				out = append(out, "ERR "+code)
				continue
			}
			if len(r.Data) == 0 && len(r.Header) == 0 {
				return req, append(out, "END")
			}
			out = append(out, string(r.Data))
		}
	}

	// No refused request fits: the smallest refused one (MaxPromptBytes+1 of text) is over the advertised size on
	// the wire (Msg.Size counts the subject, the reply and the headers as well as the payload).
	req, r := send(MaxPromptBytes + 1)
	if strings.Join(r, "|") != "ERR 413|END" {
		t.Fatalf("MaxPromptBytes+1: %q", r)
	}
	if size := req.Size(); size <= got {
		t.Fatalf("a refused prompt is %d bytes on the wire, within the advertised %d", size, got)
	}

	// A request sized to exactly the advertised limit on the wire (text shrunk to fit) is accepted.
	base, _ := promptMsg(b.Identity(), tkey("b"), mustSubj(taddr("a")).Prompt, secretInbox(b.Conn()), "")
	n := got - base.Size()
	if n <= 0 || n > MaxPromptBytes {
		t.Fatalf("headers take %d bytes of the %d advertised", base.Size(), got)
	}
	req, r = send(n)
	if size := req.Size(); size != got {
		t.Fatalf("sized request is %d bytes on the wire, want exactly %d", size, got)
	}
	if j := strings.Join(r, "|"); strings.Contains(j, "ERR") || !strings.Contains(j, `"type":"response"`) {
		t.Fatalf("a request of exactly the advertised size was refused or garbled: %q", r)
	}
}

// signedPromptReply sends "hello" to subj, signed by ep's identity at signedAt, and returns the first reply message.
func signedPromptReply(t *testing.T, ep *Endpoint, subj string, signedAt time.Time) *nats.Msg {
	t.Helper()
	nc := ep.Conn()
	inbox := nc.NewInbox()
	sub, err := nc.SubscribeSync(inbox)
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Unsubscribe()
	payload := []byte("hello")
	h, err := ep.Identity().Sign(subj, payload, "", signedAt, "")
	if err != nil {
		t.Fatal(err)
	}
	m := nats.NewMsg(subj)
	m.Reply = inbox
	m.Data = payload
	m.Header.Set(sap.HeaderName, h.Encode())
	if err := nc.PublishMsg(m); err != nil {
		t.Fatal(err)
	}
	r, err := sub.NextMsg(5 * time.Second)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// #1829: a prompt signed before the service started may be a replay of one an earlier process answered, so it is
// refused even though its nonce is unseen and its timestamp is within the 30 s skew; one signed after the start is
// answered. NEEDS A NATS SERVER (testenv.Start, in process).
func TestPromptSignedBeforeServiceStartIsRefused(t *testing.T) {
	f := newFixture(t, "a", "b")
	delivered := make(chan struct{}, 2)
	f.serve(t, "a", func(*Endpoint, PromptEvent) { delivered <- struct{}{} })
	b := f.client(t, "b")
	subj := mustSubj(taddr("a")).Prompt

	r := signedPromptReply(t, b, subj, time.Now().Add(-5*time.Second))
	if code, text := r.Header.Get("Nats-Service-Error-Code"), r.Header.Get("Nats-Service-Error"); code != "401" || text != promptPredatesStart {
		t.Fatalf("stale prompt: got %q %q", code, text)
	}
	select {
	case <-delivered:
		t.Fatal("a prompt signed before the start reached the session")
	default:
	}

	r = signedPromptReply(t, b, subj, time.Now())
	if code := r.Header.Get("Nats-Service-Error-Code"); code != "" {
		t.Fatalf("fresh prompt refused: %q %q", code, r.Header.Get("Nats-Service-Error"))
	}
	select {
	case <-delivered:
	case <-time.After(5 * time.Second):
		t.Fatal("a prompt signed after the start did not reach the session")
	}
}

// The sequence of a program that gives up taking its name while the service registers: the context ends and DropName
// stops the service. No subscription is taken after the stop, which nothing would remove, and no heartbeat is sent.
func TestStopServiceWhileItRegisters(t *testing.T) {
	f := newFixture(t, "a", "b")
	ctx := context.Background()
	ep, err := OpenClient(ctx, f.cfg("a"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(ep.Close)
	nc := f.e.ConnAs(t, f.creds["b"], tkey("b"))
	beats, err := nc.SubscribeSync(mustSubj(taddr("a")).HB)
	if err != nil {
		t.Fatal(err)
	}
	if err := nc.Flush(); err != nil {
		t.Fatal(err)
	}
	if err := ep.TakeName(ctx); err != nil {
		t.Fatal(err)
	}
	between, open := make(chan struct{}), make(chan struct{})
	letGo := sync.OnceFunc(func() { close(open) })
	defer letGo()
	hook := func() {
		close(between)
		<-open
	}
	promptAddedHook.Store(&hook)
	t.Cleanup(func() { promptAddedHook.Store(nil) })

	sctx, cancel := context.WithCancel(ctx)
	defer cancel()
	started := make(chan error, 1)
	go func() {
		started <- ep.StartServiceAs(sctx, Agent{Name: "mash", Description: "test"}, nil)
	}()
	select {
	case <-between:
	case err := <-started:
		t.Fatalf("StartServiceAs returned before the hook: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("the registration did not reach the hook")
	}
	cancel()
	dropped := make(chan struct{})
	go func() {
		ep.DropName()
		close(dropped)
	}()
	select {
	case <-dropped:
	case <-time.After(2 * time.Second):
		t.Fatal("DropName waits for the registration that is held")
	}
	letGo()
	select {
	case err := <-started:
		if err == nil {
			t.Error("StartServiceAs returned no error")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("StartServiceAs did not return")
	}
	ep.publishHeartbeat()
	if err := ep.Conn().Flush(); err != nil {
		t.Fatal(err)
	}
	for _, subj := range []string{mustSubj(taddr("a")).Prompt, mustSubj(taddr("a")).Status} {
		if _, err := nc.Request(subj, []byte("x"), 2*time.Second); !errors.Is(err, nats.ErrNoResponders) {
			t.Errorf("%s: %v, want no responders", subj, err)
		}
	}
	if m, err := beats.NextMsg(200 * time.Millisecond); err == nil {
		t.Errorf("a heartbeat after the stop: %s", m.Data)
	}
}

// A registration that was given up is still inside micro.AddService when the name is taken again and a second service
// starts. The late one must not take the second one's place.
func TestStartServiceGivenUpKeepsTheLaterService(t *testing.T) {
	f := newFixture(t, "a", "b")
	ctx := context.Background()
	ep, err := OpenClient(ctx, f.cfg("a"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(ep.Close)
	nc := f.e.ConnAs(t, f.creds["b"], tkey("b"))
	beats, err := nc.SubscribeSync(mustSubj(taddr("a")).HB)
	if err != nil {
		t.Fatal(err)
	}
	if err := nc.Flush(); err != nil {
		t.Fatal(err)
	}
	if err := ep.TakeName(ctx); err != nil {
		t.Fatal(err)
	}
	added, open := make(chan struct{}), make(chan struct{})
	letGo := sync.OnceFunc(func() { close(open) })
	defer letGo()
	hook := func() {
		close(added)
		<-open
	}
	serviceAddedHook.Store(&hook)
	t.Cleanup(func() { serviceAddedHook.Store(nil) })

	sctx, cancel := context.WithCancel(ctx)
	defer cancel()
	late := make(chan error, 1)
	go func() {
		late <- ep.StartServiceAs(sctx, Agent{Name: "mash", Description: "late"}, nil)
	}()
	select {
	case <-added:
	case err := <-late:
		t.Fatalf("StartServiceAs returned before the hook: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("the registration did not reach the hook")
	}
	serviceAddedHook.Store(nil) // the second one passes
	cancel()
	ep.DropName()
	if err := ep.TakeName(ctx); err != nil {
		t.Fatal(err)
	}
	if err := ep.StartServiceAs(ctx, Agent{Name: "mash", Description: "second"}, nil); err != nil {
		t.Fatal(err)
	}
	second := ep.svc()
	letGo()
	select {
	case err := <-late:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("the late StartServiceAs: %v, want context.Canceled", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("StartServiceAs did not return")
	}
	if ep.svc() != second {
		t.Error("the late service replaced the second one")
	}
	for { // the heartbeats sent so far
		if _, err := beats.NextMsg(200 * time.Millisecond); err != nil {
			break
		}
	}
	ep.publishHeartbeat()
	if _, err := beats.NextMsg(2 * time.Second); err != nil {
		t.Errorf("no heartbeat: %v", err)
	}
	inbox := nc.NewInbox()
	answers, err := nc.SubscribeSync(inbox)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := nc.Request(mustSubj(taddr("a")).Status, nil, 2*time.Second); err != nil {
		t.Errorf("no answer to the status request: %v", err)
	}
	// Every service that lives answers this one: the queue group gives a status request to only one of them.
	if err := nc.PublishRequest("$SRV.INFO.agents", inbox, nil); err != nil {
		t.Fatal(err)
	}
	var services []string
	for {
		m, err := answers.NextMsg(time.Second)
		if err != nil {
			break
		}
		services = append(services, string(m.Data))
	}
	if len(services) != 1 {
		t.Errorf("%d services answer, want the second only: %s", len(services), services)
	}
	ep.StopService()
	if err := ep.Conn().Flush(); err != nil {
		t.Fatal(err)
	}
	for _, subj := range []string{mustSubj(taddr("a")).Prompt, mustSubj(taddr("a")).Status} {
		if _, err := nc.Request(subj, []byte("x"), 2*time.Second); !errors.Is(err, nats.ErrNoResponders) {
			t.Errorf("%s after StopService: %v, want no responders", subj, err)
		}
	}
}

// A StopService that comes while micro.AddService is under way finds no service to stop. The one that is added must not
// be installed after it.
func TestStopServiceBeforeTheServiceIsInstalled(t *testing.T) {
	f := newFixture(t, "a", "b")
	ctx := context.Background()
	ep, err := OpenClient(ctx, f.cfg("a"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(ep.Close)
	nc := f.e.ConnAs(t, f.creds["b"], tkey("b"))
	beats, err := nc.SubscribeSync(mustSubj(taddr("a")).HB)
	if err != nil {
		t.Fatal(err)
	}
	if err := nc.Flush(); err != nil {
		t.Fatal(err)
	}
	if err := ep.TakeName(ctx); err != nil {
		t.Fatal(err)
	}
	added, open := make(chan struct{}), make(chan struct{})
	letGo := sync.OnceFunc(func() { close(open) })
	defer letGo()
	hook := func() {
		close(added)
		<-open
	}
	serviceAddedHook.Store(&hook)
	t.Cleanup(func() { serviceAddedHook.Store(nil) })

	started := make(chan error, 1)
	go func() {
		started <- ep.StartServiceAs(ctx, Agent{Name: "mash", Description: "test"}, nil)
	}()
	select {
	case <-added:
	case err := <-started:
		t.Fatalf("StartServiceAs returned before the hook: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("the registration did not reach the hook")
	}
	serviceAddedHook.Store(nil)
	ep.StopService()
	letGo()
	select {
	case err := <-started:
		if !errors.Is(err, errServiceStopped) {
			t.Errorf("StartServiceAs: %v, want errServiceStopped", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("StartServiceAs did not return")
	}
	if err := ep.Conn().Flush(); err != nil {
		t.Fatal(err)
	}
	for _, subj := range []string{mustSubj(taddr("a")).Prompt, mustSubj(taddr("a")).Status} {
		if _, err := nc.Request(subj, []byte("x"), 2*time.Second); !errors.Is(err, nats.ErrNoResponders) {
			t.Errorf("%s: %v, want no responders", subj, err)
		}
	}
	if m, err := beats.NextMsg(200 * time.Millisecond); err == nil {
		t.Errorf("a heartbeat after the stop: %s", m.Data)
	}
	// A start that begins after the stop works.
	if err := ep.StartServiceAs(ctx, Agent{Name: "mash", Description: "later"}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := beats.NextMsg(2 * time.Second); err != nil {
		t.Errorf("no heartbeat from the later service: %v", err)
	}
	if _, err := nc.Request(mustSubj(taddr("a")).Status, nil, 2*time.Second); err != nil {
		t.Errorf("no answer from the later service: %v", err)
	}
}
