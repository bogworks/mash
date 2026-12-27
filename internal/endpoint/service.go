package endpoint

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/micro"
	"github.com/nats-io/nuid"

	"github.com/bogworks/mash/internal/echo"
	"github.com/bogworks/mash/internal/sap"
	"github.com/bogworks/mash/internal/sapsdk"
	"github.com/bogworks/mash/internal/storedmsg"
	"github.com/bogworks/mash/internal/version"
)

// CurrentVersion is version.CurrentVersion.
func CurrentVersion() string { return version.CurrentVersion() }

// SetVersion is version.SetVersion.
func SetVersion(v string) { version.SetVersion(v) }

// Commit is the VCS revision of this build ("" when unknown), read and written like the version.
var Commit string

var commitMu sync.RWMutex

// CurrentCommit is the revision to report.
func CurrentCommit() string {
	commitMu.RLock()
	defer commitMu.RUnlock()
	return Commit
}

// SetCommit replaces it (done once, at startup, from the ldflag or the build info).
func SetCommit(c string) {
	commitMu.Lock()
	Commit = c
	commitMu.Unlock()
}

// build is the version and commit this endpoint reports (ClientOptions.Version).
func (e *Endpoint) build() (version, commit string) {
	if e.version != "" {
		return e.version, e.commit
	}
	return CurrentVersion(), CurrentCommit()
}

// DevVersion is version.DevVersion.
const DevVersion = version.DevVersion

// Timings (spec 7.4). Variables so tests can shorten them.
var (
	HeartbeatInterval = 30 * time.Second
	PromptKeepalive   = 30 * time.Second
	PromptTimeout     = 10 * time.Minute
)

// MaxPromptBytes is the most bytes of text a live prompt may carry (the decoded text, before any escaping). A longer
// prompt is refused to its caller before it is acknowledged, so the session is never shown a cut-off request and no
// caller waits on one; the longer text goes as mail. The session's channel notice (cmd/mash PromptTextMax) uses this
// same number, so the notice never has to cut.
const MaxPromptBytes = 32 << 10

// PromptTooLargeCode is the stable error code of a refused oversized prompt; its description starts with
// "prompt_too_large:".
const PromptTooLargeCode = "413"

// promptPredatesStart is the 401 text for a prompt signed before this endpoint started: the nonce set is in memory, so
// such a prompt could be a replay of one an earlier process answered (#1829).
const promptPredatesStart = "this endpoint restarted after the prompt was signed: send the prompt again"

// promptTooLarge is the error description a caller gets for a prompt over MaxPromptBytes.
var promptTooLarge = fmt.Sprintf("prompt_too_large: a live prompt is at most %d bytes; send the longer text as mail", MaxPromptBytes)

// PromptEvent is a verified live SAP prompt for the session to answer.
type PromptEvent struct {
	RequestID string
	From      string
	Trust     sap.Trust
	Text      string
	Done      <-chan struct{} // closed once the prompt was answered, refused or has timed out
}

// NoOpenPromptError is an answer to a prompt that is not open: it was answered or has timed out, or there never was
// one.
type NoOpenPromptError struct{ RequestID string }

func (e *NoOpenPromptError) Error() string {
	return fmt.Sprintf("mash: no open prompt %s (already answered or timed out)", echo.Quote(e.RequestID))
}

// AnswerTooLargeError is an answer that does not fit one message: Size is the bytes of the response chunk as it is
// published, Limit what the server takes.
type AnswerTooLargeError struct{ Size, Limit int64 }

func (e *AnswerTooLargeError) Error() string {
	return fmt.Sprintf("mash: the answer is %d bytes as it is sent and the limit is %d", e.Size, e.Limit)
}

// answerFlushLimit is how long one Reply waits, in all, for the server to have what it published: the chunk, and the
// 503 end when there is one. A variable so tests can shorten it.
var answerFlushLimit = 5 * time.Second

// answerUnconfirmed ends a prompt whose answer may have lost a part with a broken connection.
const answerUnconfirmed = "the answer could not be confirmed as sent; it may be missing"

// answerUnconfirmedAsker is what the asker is told: a second prompt could have the work done twice.
const answerUnconfirmedAsker = answerUnconfirmed + ". The other side has the prompt and may have acted on it"

// openPrompt is one live prompt. mu serialises everything published on its
// reply subject, so nothing can follow the terminator (SAP §6.5).
type openPrompt struct {
	from   string // the asker's directory key: the identity a reply answers
	reply  string
	done   chan struct{}
	mu     sync.Mutex
	closed bool
	// replyMu lets one Reply at a time run, its flush included; it guards the fields below. It is taken before mu,
	// never under it.
	replyMu sync.Mutex
	lost    bool   // a part of the answer may not have reached the server
	kept    bool   // a chunk was published while not connected, and no flush has confirmed it since
	keptAt  uint64 // the reconnect count from before the latest such chunk
}

// confirmed follows a flush that succeeded on connection number at. What was kept while cut off went out on the first
// connection that came up. That is number keptAt+1, unless a try in between failed or the connection broke.
func (p *openPrompt) confirmed(at uint64) {
	if p.kept && at != p.keptAt && at != p.keptAt+1 {
		p.lost = true
	}
	p.kept = false
}

// keep follows a chunk published while not connected: was and now are the reconnect counts from before and after it.
// The client still holds all it kept only if no connection was made since. The last chunk has no later check.
func (p *openPrompt) keep(was, now uint64, done bool) {
	if (p.kept && p.keptAt != now) || (done && was != now) {
		p.lost = true
	}
	p.kept, p.keptAt = true, was
}

// flushedSince waits, no longer than ctx allows, until the server has what was published, and says whether the
// connection is still the one it was when was was read: what went to an earlier one may be lost.
func (e *Endpoint) flushedSince(ctx context.Context, was uint64) error {
	if err := e.nc.FlushWithContext(ctx); err != nil {
		return err
	}
	if e.nc.Stats().Reconnects != was {
		return errMadeAnew
	}
	return nil
}

var errMadeAnew = fmt.Errorf("the connection was made anew while the answer was sent: %w", nats.ErrDisconnected)

// stillOn says whether the connection is up and still the one it was when was was read. Status is read first: the
// client counts a reconnect before it says CONNECTED.
func (e *Endpoint) stillOn(was uint64) error {
	if e.nc.Status() != nats.CONNECTED || e.nc.Stats().Reconnects != was {
		return errMadeAnew
	}
	return nil
}

// answer publishes one chunk of p's answer; done ends the prompt. open is false when the prompt had ended. A chunk
// that was not published leaves the prompt open. While cut off nothing is waited for: the client keeps the chunk and
// the end, and sends both on the next connection.
func (e *Endpoint) answer(p *openPrompt, data []byte, done bool) (open bool, err error) {
	p.replyMu.Lock()
	defer p.replyMu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), answerFlushLimit) // one limit for both flushes
	defer cancel()
	// The count is read first: what is published while not connected goes out on a later connection than this one.
	was := e.nc.Stats().Reconnects
	connected := e.nc.Status() == nats.CONNECTED
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return false, nil
	}
	if err := e.nc.Publish(p.reply, data); err != nil {
		p.mu.Unlock()
		return true, fmt.Errorf("mash: the answer was not sent: %w", err)
	}
	if done { // closed before the flush, so that nothing else ends or follows the answer
		p.closed = true
		close(p.done)
	}
	p.mu.Unlock()
	if !connected {
		p.keep(was, e.nc.Stats().Reconnects, done)
	} else {
		if h := answerSentHook.Load(); h != nil {
			(*h)()
		}
		if err = e.flushedSince(ctx, was); err != nil {
			p.lost = true
		} else {
			p.confirmed(was)
		}
	}
	if done {
		return true, e.endAnswer(ctx, p)
	}
	if err != nil {
		return true, fmt.Errorf("mash: this part of the answer could not be confirmed as sent; at its end the asker is told that "+
			"the answer may be missing: %w", err)
	}
	return true, nil
}

// endAnswer publishes the end of p's answer: the plain end, or the 503 end when a part may be lost. The caller holds
// p.replyMu and has closed p; ctx is what is left of the Reply's time limit.
func (e *Endpoint) endAnswer(ctx context.Context, p *openPrompt) error {
	if !p.lost {
		if err := e.nc.Publish(p.reply, nil); err != nil {
			return fmt.Errorf("mash: the end of the answer was not sent: %w", err)
		}
		return nil
	}
	if !e.endError(p.reply, "503", answerUnconfirmedAsker)(ctx) {
		return fmt.Errorf("mash: %s; the prompt has ended without a confirmed end", answerUnconfirmed)
	}
	return fmt.Errorf("mash: %s; the prompt has ended", answerUnconfirmed)
}

// endError publishes the error that ends a prompt, at once. The function it returns waits, no longer than its ctx
// allows, until the server has the error, and then publishes the empty end; false: no end was published.
func (e *Endpoint) endError(reply, code, desc string) func(context.Context) bool {
	was := e.nc.Stats().Reconnects
	connected := e.nc.Status() == nats.CONNECTED
	sent := e.publishError(reply, code, desc) == nil
	return func(ctx context.Context) bool {
		switch {
		case !sent:
		case connected:
			if h := answerSentHook.Load(); h != nil {
				(*h)()
			}
			sent = e.flushedSince(ctx, was) == nil
		default:
			sent = e.nc.Stats().Reconnects == was
		}
		// An empty end without the error before it would pass for a whole answer. With neither, the asker's own time
		// limit ends the prompt with an error.
		if sent {
			_ = e.nc.Publish(reply, nil) // §6.5 terminator: no body, no headers
		}
		return sent
	}
}

// send publishes a chunk unless the prompt of service s is closed; final also ends it with the error, exactly once.
func (e *Endpoint) send(s *service, p *openPrompt, data []byte, final bool, code, desc string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return false
	}
	if data != nil {
		_ = e.nc.Publish(p.reply, data)
	}
	if final {
		p.closed = true
		close(p.done)
		e.endBeside(s, p.reply, code, desc)
	}
	return true
}

type service struct {
	svc       micro.Service
	agent     string // the agent name it was registered under
	mu        sync.Mutex
	prompts   map[string]*openPrompt
	nonces    sapsdk.NonceSet
	startedAt time.Time     // a prompt signed before this cannot have been seen by this service's nonce set (#1829)
	quit      chan struct{} // closed by stop: ends the heartbeat
	// stopMu orders stop against what must not come after it: a new endpoint, which micro would still add, and a
	// heartbeat.
	stopMu  sync.Mutex
	stopped bool // guarded by stopMu
	// ending counts the goroutines of endBeside; one is added only under stopMu while noWaits, which Close alone sets,
	// is false. waits is how many run now.
	ending  sync.WaitGroup
	noWaits bool // guarded by stopMu
	waits   atomic.Int32
	// PromptKeepalive and PromptTimeout as they were when StartServiceAs ran: the goroutine of a prompt reads these, so a
	// test that changes the variables does not race with one an earlier test left behind.
	keepalive, promptTimeout time.Duration
}

// stop deregisters the SAP service and ends the heartbeat. Idempotent.
// serviceFlush waits until the server has the service's subscriptions, for at most 5 s and no longer than ctx: serve's
// ctx ends when its stdin closes, so a connection that is reconnecting cannot hold up the exit. A seam for tests.
var serviceFlush = func(ctx context.Context, nc *nats.Conn) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	return nc.FlushWithContext(ctx)
}

func (s *service) stop() {
	s.stopMu.Lock()
	defer s.stopMu.Unlock()
	if s.stopped {
		return
	}
	s.stopped = true
	close(s.quit)
	if s.svc != nil {
		_ = s.svc.Stop()
	}
}

var errServiceStopped = errors.New("the service was stopped")

// unlessStopped runs do while the service cannot be stopped, or returns errServiceStopped if it was already.
func (s *service) unlessStopped(do func() error) error {
	s.stopMu.Lock()
	defer s.stopMu.Unlock()
	if s.stopped {
		return errServiceStopped
	}
	return do()
}

// answerSentHook, set only by tests, runs between the publish of an answer's chunk and its flush.
var answerSentHook atomic.Pointer[func()]

// promptAddedHook, set only by tests, runs between the registration of the prompt and the status endpoint.
var promptAddedHook atomic.Pointer[func()]

// serviceAddedHook, set only by tests, runs after micro has added a service and before it is installed.
var serviceAddedHook atomic.Pointer[func()]

// answerCheckedHook, set only by tests, runs between the size check of an AnswerPrompt and its publish.
var answerCheckedHook atomic.Pointer[func()]

// answerFlushedHook, set only by tests, runs after the last flush of an AnswerPrompt.
var answerFlushedHook atomic.Pointer[func()]

// StopService deregisters this endpoint's SAP service and stops its heartbeat.
func (e *Endpoint) StopService() {
	e.mu.Lock()
	e.svcStops++
	s := e.service
	e.mu.Unlock()
	if s != nil {
		s.stop()
	}
}

func chunk(typ string, data any) []byte {
	b, _ := json.Marshal(struct {
		Type string `json:"type"`
		Data any    `json:"data"`
	}{typ, data})
	return b
}

// svc returns the SAP service once StartServiceAs has registered it.
func (e *Endpoint) svc() *service {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.service
}

// Instance is the SAP instance id (the micro service id once registered).
func (e *Endpoint) Instance() string {
	if s := e.svc(); s != nil {
		return s.svc.Info().ID
	}
	return e.instance
}

func (e *Endpoint) promptMetadata() map[string]string {
	return map[string]string{"max_payload": PromptMaxPayload(), "attachments_ok": "false", "min_sender_trust": "signed"}
}

// PromptMaxPayload is the max_payload the prompt endpoint advertises, in the SAP grammar (a count and B, KB, MB or
// GB, base 1024; SAP section 2.1): exactly MaxPromptBytes, the text cap the endpoint enforces. SAP counts the whole
// request on the wire against max_payload, the Agent-Sender header included (SAP section 5.4), so a request within
// it carries at most MaxPromptBytes of text and is never refused for size. A caller that obeys the advertisement
// gets a little less text room than the endpoint accepts (the headers count), which is the safe direction.
func PromptMaxPayload() string {
	return formatMaxPayload(MaxPromptBytes)
}

// formatMaxPayload writes n bytes as SAP's \d+(B|KB|MB|GB) with the largest unit that divides n evenly.
func formatMaxPayload(n int) string {
	for _, u := range []struct {
		name string
		size int
	}{{"GB", 1 << 30}, {"MB", 1 << 20}, {"KB", 1 << 10}} {
		if n >= u.size && n%u.size == 0 {
			return fmt.Sprintf("%d%s", n/u.size, u.name)
		}
	}
	return fmt.Sprintf("%dB", n)
}

// heartbeat builds the SAP §8.3 payload (also the status reply).
func (e *Endpoint) heartbeat() []byte {
	type ep struct {
		Subject  string            `json:"subject"`
		Metadata map[string]string `json:"metadata"`
	}
	agent := sap.AgentName
	if s := e.svc(); s != nil {
		agent = s.agent
	}
	b, _ := json.Marshal(struct {
		Agent           string        `json:"agent"`
		Owner           string        `json:"owner"`
		Session         string        `json:"session"`
		InstanceID      string        `json:"instance_id"`
		TS              string        `json:"ts"`
		IntervalS       int           `json:"interval_s"`
		ProtocolVersion string        `json:"protocol_version"`
		Endpoints       map[string]ep `json:"endpoints"`
	}{agent, e.cfg.Owner, e.key, e.Instance(), time.Now().UTC().Format("2006-01-02T15:04:05Z"),
		int(HeartbeatInterval / time.Second), sap.ProtocolVersion, map[string]ep{
			"prompt": {e.subj.Prompt, e.promptMetadata()},
			"mail":   {e.subj.Mail, map[string]string{"durable": "true"}},
		}})
	return b
}

func (e *Endpoint) publishHeartbeat() {
	payload := e.heartbeat()
	var hb struct {
		TS string `json:"ts"`
	}
	_ = json.Unmarshal(payload, &hb)
	ts, _ := time.Parse(time.RFC3339, hb.TS)
	h, err := e.sid.Sign(e.subj.HB, payload, e.key, ts, "")
	if err != nil {
		e.log.Printf("heartbeat: %v", err)
		return
	}
	m := nats.NewMsg(e.subj.HB)
	m.Data = payload
	m.Header.Set(sap.HeaderName, h.Encode())
	publish := func() error { return e.nc.PublishMsg(m) }
	if s := e.svc(); s != nil {
		err = s.unlessStopped(publish)
	} else {
		err = publish()
	}
	if err != nil && !errors.Is(err, errServiceStopped) {
		e.log.Printf("heartbeat: %v", err)
	}
}

// Agent is the agent a service shows.
type Agent struct {
	Name, Description string
}

// TakePrompts gives the prompts of a service that was started with a nil onPrompt to on from now on, also of one that
// runs already. on runs on the subscription's goroutine, so it must not block.
func (e *Endpoint) TakePrompts(on func(PromptEvent)) { e.takePrompts.Store(&on) }

// StartServiceAs registers this endpoint as a SAP 0.3 agent (spec 7.4), shown as agent, and
// starts the signed heartbeat. Prompts that pass verification go to onPrompt. With a nil onPrompt the service takes
// none until TakePrompts: such a prompt is refused before the ack, with 503. When ctx has ended, or StopService was
// called, by the time micro has added the service, it is stopped again, the service installed before is not replaced,
// and the error wraps ctx's error or errServiceStopped.
func (e *Endpoint) StartServiceAs(ctx context.Context, agent Agent, onPrompt func(PromptEvent)) error {
	e.mu.RLock()
	stops := e.svcStops
	e.mu.RUnlock()
	idSig, err := e.sid.IDSig(agent.Name, e.ident.Owner, e.subj.Prompt)
	if err != nil {
		return err
	}
	s := &service{agent: agent.Name, prompts: map[string]*openPrompt{}, nonces: sapsdk.NewNonceSet(2 * sapsdk.LiveSkew), startedAt: time.Now(), quit: make(chan struct{}), keepalive: PromptKeepalive, promptTimeout: PromptTimeout}
	version, _ := e.build()
	svc, err := micro.AddService(e.nc, micro.Config{
		Name:        sap.ServiceName,
		Version:     version,
		Description: agent.Description,
		Metadata: map[string]string{
			"agent": agent.Name, "owner": e.ident.Owner, "group": e.ident.Group, "instance": e.ident.Instance, "session": e.key,
			"protocol_version": sap.ProtocolVersion, "user_nkey": e.id.User, "account": e.id.Account,
			"id_sig": idSig, "mail_subject": e.subj.Mail,
		},
	})
	if err != nil {
		return fmt.Errorf("mash: SAP registration: %w", err)
	}
	s.svc = svc
	if hp := serviceAddedHook.Load(); hp != nil {
		(*hp)()
	}
	// A registration that was given up or stopped must not be installed. StopService counts and reads e.service in one
	// hold of e.mu: it finds s, or the count has changed here. The caller of a given up one ends ctx before it drops the
	// name, so a later service is not replaced either.
	e.mu.Lock()
	ended := ctx.Err()
	if ended == nil && e.svcStops != stops {
		ended = errServiceStopped
	}
	if ended == nil {
		e.service = s
	}
	e.mu.Unlock()
	if ended != nil {
		s.stop()
		return fmt.Errorf("mash: SAP registration given up: %w", ended)
	}
	// Any failure from here stops the service, as StopService does: it would otherwise take prompts with no
	// heartbeat, and the endpoint would look offline while it answered (codex H1 on #20). It stays installed, stopped,
	// so a prompt callback still running from before the stop finds it (codex H1 on #20, round 2).
	started := false
	defer func() {
		if !started {
			s.stop()
		}
	}()
	// micro lets an endpoint be added to a stopped service, and nothing would remove it: StopService can come from
	// another goroutine while this one registers.
	if err := s.unlessStopped(func() error {
		return svc.AddEndpoint("prompt", micro.HandlerFunc(func(r micro.Request) { e.handlePrompt(r, s, onPrompt) }),
			micro.WithEndpointSubject(e.subj.Prompt), micro.WithEndpointQueueGroup(sap.QueueGroup),
			micro.WithEndpointMetadata(e.promptMetadata()))
	}); err != nil {
		return fmt.Errorf("mash: prompt endpoint: %w", err)
	}
	if hp := promptAddedHook.Load(); hp != nil {
		(*hp)()
	}
	status := micro.HandlerFunc(func(r micro.Request) {
		// Listed senders only record a nonce, as on the prompt path (REQ-020).
		if res := sapsdk.VerifyLive(r.Headers().Values(sap.HeaderName), r.Subject(), r.Data(), time.Now(), s.nonces, e.listed); res.Trust != sap.TrustVerified && res.Trust != sap.TrustAbsent {
			e.log.Printf("status probe with a %s sender header", res.Trust)
		}
		_ = r.Respond(e.heartbeat())
	})
	if err := s.unlessStopped(func() error {
		return svc.AddEndpoint("status", status, micro.WithEndpointSubject(e.subj.Status),
			micro.WithEndpointQueueGroup(sap.QueueGroup))
	}); err != nil {
		return fmt.Errorf("mash: status endpoint: %w", err)
	}
	// The endpoints' subscriptions reach the server before StartServiceAs returns, so a prompt sent from another
	// connection right after it finds a responder (#19: "no responders" under load).
	if err := serviceFlush(ctx, e.nc); err != nil {
		return fmt.Errorf("mash: service registration: %w", err)
	}
	started = true
	e.publishHeartbeat()
	go func() {
		t := time.NewTicker(HeartbeatInterval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-s.quit:
				return
			case <-t.C:
				e.publishHeartbeat()
			}
		}
	}()
	return nil
}

func (e *Endpoint) publishError(reply, code, desc string) error {
	m := nats.NewMsg(reply)
	m.Header.Set("Nats-Service-Error-Code", code)
	m.Header.Set("Nats-Service-Error", desc)
	return e.nc.PublishMsg(m)
}

// promptText applies the §5.3 discrimination rule.
func promptText(data []byte) (string, error) {
	trimmed := bytes.TrimLeft(data, "\t\n\r ")
	if len(data) == 0 {
		return "", errors.New("empty request")
	}
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return string(data), nil
	}
	var env struct {
		Prompt      *string           `json:"prompt"`
		Attachments []json.RawMessage `json:"attachments"`
	}
	if err := json.Unmarshal(trimmed, &env); err != nil || env.Prompt == nil || *env.Prompt == "" {
		return "", errors.New("the envelope has no prompt")
	}
	if len(env.Attachments) > 0 {
		return "", errors.New("attachments are not accepted (attachments_ok=false)")
	}
	return *env.Prompt, nil
}

// listed is the directory check of the live path: the sender's key belongs to an endpoint of this owner.
func (e *Endpoint) listed(user, _ string) bool {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.byUser[user] != ""
}

// notSent words a signing refusal as TO-8 draws it: "not sent: could not sign: <class>". The cause is mash's class
// words, never SDK text; nothing was sent.
func notSent(err error) error { return fmt.Errorf("not sent: %w", err) }

// handlePrompt serves one prompt for the service s it was registered with, never the endpoint's current one.
func (e *Endpoint) handlePrompt(r micro.Request, s *service, onPrompt func(PromptEvent)) {
	reply := r.Reply()
	if reply == "" {
		return
	}
	refuse := func(code, desc string) { e.endBeside(s, reply, code, desc) } // does not wait: see endBeside
	// REQ-020: verify without recording, check the directory, and only then record the nonce. Every Agent-Sender
	// value goes in (REQ-005); the reply status and text are the SDK adapter's (400 malformed, 401 not verified or over
	// the nonce cap, 403 not listed).
	res := sapsdk.VerifyLive(r.Headers().Values(sap.HeaderName), r.Subject(), r.Data(), time.Now(), s.nonces, e.listed)
	if res.Outcome != sapsdk.Admitted {
		refuse(strconv.Itoa(res.Status()), res.Reason())
		return
	}
	h := res.Header
	// ts has second resolution, so a prompt signed in the second the service started is not stale.
	if ts, err := time.Parse(time.RFC3339Nano, h.TS); err != nil || ts.Before(s.startedAt.Truncate(time.Second)) {
		refuse("401", promptPredatesStart)
		return
	}
	e.mu.RLock()
	from := e.byUser[h.User]
	e.mu.RUnlock()
	if from == "" || (h.Name != "" && h.Name != from) {
		refuse("403", "the sender is not a mash endpoint")
		return
	}
	// The name rule applies to the asker too: a peer on an older client may not have checked it on its side.
	if err := e.checkKey(pointPromptAsker, from); err != nil {
		refuse("403", err.Error())
		return
	}
	text, err := promptText(r.Data())
	if err != nil {
		refuse("400", err.Error())
		return
	}
	if len(text) > MaxPromptBytes {
		refuse(PromptTooLargeCode, promptTooLarge)
		return
	}
	if onPrompt == nil {
		taken := e.takePrompts.Load()
		if taken == nil {
			refuse("503", "this program takes no prompts")
			return
		}
		onPrompt = *taken
	}
	_ = e.nc.Publish(reply, chunk("status", "ack"))
	id := nuid.Next()
	p := &openPrompt{from: from, reply: reply, done: make(chan struct{})}
	s.mu.Lock()
	s.prompts[id] = p
	s.mu.Unlock()
	go func() {
		keep := time.NewTicker(s.keepalive)
		defer keep.Stop()
		timeout := time.NewTimer(s.promptTimeout)
		defer timeout.Stop()
		for {
			select {
			case <-p.done:
				return
			case <-keep.C:
				e.send(s, p, chunk("status", "working"), false, "", "")
			case <-timeout.C:
				e.send(s, p, nil, true, "500", "no reply from the session")
				s.forget(id)
				return
			}
		}
	}()
	onPrompt(PromptEvent{RequestID: id, From: from, Trust: res.Trust, Text: text, Done: p.done})
}

// forget removes a finished prompt from the open set.
func (s *service) forget(id string) {
	s.mu.Lock()
	delete(s.prompts, id)
	s.mu.Unlock()
}

// Reply answers a live prompt with a response chunk; done ends the stream.
// Nothing is sent once the prompt has ended (answered or timed out). An error says that the chunk was not sent, or
// may not have arrived; with done, the asker is then
// told so, or its own time limit ends the prompt with an error; it is not given a whole answer.
func (e *Endpoint) Reply(requestID, text string, done bool) error {
	svc := e.svc()
	if svc == nil {
		return errors.New("mash: no live prompts (SAP service not started)")
	}
	p, err := e.answerable(svc, requestID)
	if err != nil {
		return err
	}
	if p == nil {
		return &NoOpenPromptError{RequestID: requestID}
	}
	open, err := e.answer(p, chunk("response", text), done)
	if !open {
		return &NoOpenPromptError{RequestID: requestID}
	}
	if done {
		select {
		case <-p.done: // the prompt has ended, confirmed or not; a chunk that was not published left it open
			svc.forget(requestID)
		default:
		}
	}
	return err
}

func (s *service) open(id string) *openPrompt {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.prompts[id]
}

// answerable is the open prompt requestID, nil when there is none. The identity being answered is checked first: a
// refused one is told why (the prompt ends with the rule's error) and the caller gets the same error.
func (e *Endpoint) answerable(svc *service, requestID string) (*openPrompt, error) {
	p := svc.open(requestID)
	if p == nil {
		return nil, nil
	}
	if err := e.checkKey(pointReply, p.from); err != nil {
		e.send(svc, p, nil, true, "403", err.Error())
		svc.forget(requestID)
		return nil, err
	}
	return p, nil
}

// AnswerPrompt is Reply with done for a caller that has to know the outcome. A text that does not fit one message is an
// *AnswerTooLargeError and the prompt stays open; no open prompt is a *NoOpenPromptError. It returns nil only once the
// server has the answer and the terminator, and is known not to have refused them; ErrAnswerUnknown says that this
// could not be learned. An answer not known to have arrived before the terminator was sent is followed by an error to
// the asker instead; the empty message after the error may be sent after AnswerPrompt has returned (endBeside). ctx
// must have a deadline.
func (e *Endpoint) AnswerPrompt(ctx context.Context, requestID, text string) error {
	return e.AnswerPromptUnless(ctx, requestID, text, new(atomic.Bool))
}

// AnswerPromptUnless is AnswerPrompt for a caller that may give up waiting for it. Whoever changes taken from false to
// true first decides: this call, just before it publishes the answer, or the caller. When the caller was first, the
// answer is never published, the prompt stays open and the error is ErrAnswerNotSent.
func (e *Endpoint) AnswerPromptUnless(ctx context.Context, requestID, text string, taken *atomic.Bool) error {
	svc := e.svc()
	if svc == nil {
		return &NoOpenPromptError{RequestID: requestID}
	}
	p, err := e.answerable(svc, requestID)
	if err != nil {
		return err
	}
	if p == nil {
		return &NoOpenPromptError{RequestID: requestID}
	}
	data := chunk("response", text)
	tooLarge := func() error { return &AnswerTooLargeError{Size: int64(len(data)), Limit: e.nc.MaxPayload()} }
	if int64(len(data)) > e.nc.MaxPayload() {
		return tooLarge()
	}
	if hp := answerCheckedHook.Load(); hp != nil {
		(*hp)()
	}
	was := e.nc.Stats().Reconnects
	before := e.nc.LastError()
	refused, release, err := e.sendLast(ctx, p, requestID, data, taken)
	if errors.Is(err, nats.ErrMaxPayload) { // the limit became smaller through a reconnect
		return tooLarge()
	}
	if err != nil {
		return err
	}
	settled := false
	defer func() { release(settled) }()
	svc.forget(requestID)
	if hp := answerSentHook.Load(); hp != nil {
		(*hp)()
	}
	if err := e.flushedSince(ctx, was); err != nil {
		// No plain terminator: the asker would take a lost answer for an empty one.
		e.endBeside(svc, p.reply, "503", answerUnconfirmedAsker)
		return err
	}
	if err := e.nc.Publish(p.reply, nil); err != nil { // §6.5 terminator
		return err
	}
	if err := e.flushedSince(ctx, was); err != nil {
		return err
	}
	if hp := answerFlushedHook.Load(); hp != nil {
		(*hp)()
	}
	// The client clears its last error when it connects again, so that is read before the connection is looked at.
	last := e.nc.LastError()
	err = e.stillOn(was)
	if err == nil && mayBeRefused(before, last) {
		// A refusal comes on the error handler's goroutine, so the flushes alone do not show it. Only the sentinel
		// says that every earlier one has been handled.
		came := e.refusals.sentinelCame(ctx)
		switch err = e.stillOn(was); {
		case came:
		case ctx.Err() != nil:
			err = ctx.Err()
		case err == nil:
			err = ErrAnswerUnknown
		}
	}
	settled = err == nil
	select {
	case <-refused:
		return errAnswerRefused
	default:
	}
	return err
}

// maxEndWaits is how many of endBeside's goroutines a service has at once. A variable so tests can lower it.
var maxEndWaits int32 = 1024

// barEndWaits keeps endBeside from starting a goroutine from now on, so that ending may be waited for.
func (s *service) barEndWaits() {
	s.stopMu.Lock()
	defer s.stopMu.Unlock()
	s.noWaits = true
}

// endBeside is endError for a caller that must not wait, or whose time may be up: the error goes out at once, the wait
// for the server runs beside it, for at most answerFlushLimit. A stopped service still does so: the connection is open.
// Close waits for it a while and then closes the connection, which cuts it short. Where no goroutine is started the
// asker has the error alone, which ends its prompt too: once Close bars them, as it is about to wait, and with
// maxEndWaits of them.
func (e *Endpoint) endBeside(s *service, reply, code, desc string) {
	finish, limit := e.endError(reply, code, desc), answerFlushLimit
	s.stopMu.Lock()
	defer s.stopMu.Unlock()
	if s.noWaits || s.waits.Load() >= maxEndWaits {
		return
	}
	s.waits.Add(1)
	s.ending.Add(1)
	go func() {
		defer s.ending.Done()
		defer s.waits.Add(-1)
		ctx, cancel := context.WithTimeout(context.Background(), limit)
		defer cancel()
		finish(ctx)
	}()
}

var errAnswerRefused = fmt.Errorf("mash: the server did not let this endpoint publish to the asker, so the asker "+
	"does not have the answer: %w", nats.ErrPermissionViolation)

// mayBeRefused reports whether the server can have refused a publish between two readings of LastError, the second one
// after a flush: the client sets it before that flush returns. Only then is settle needed, which costs a round trip and
// a violation in the server's log. Each violation is an error value of its own; other errors can be shared values, so an
// unchanged one does not show that no violation came between.
func mayBeRefused(before, last error) bool {
	return last != nil && (last != before || !errors.Is(last, nats.ErrPermissionViolation))
}

// ErrAnswerUnknown is from AnswerPrompt when the answer was sent and a refusal of it may not have been heard yet.
var ErrAnswerUnknown = errors.New("mash: the answer was sent, but it is not known whether the server let it through")

// ErrAnswerNotSent is from AnswerPrompt when the client took nothing of the answer: the connection is down or closed,
// the context ended first, or the caller gave up first. The cause, where there is one, is wrapped too.
var ErrAnswerNotSent = errors.New("mash: the answer was not sent")

// sendLast publishes the last chunk of p and ends p for everybody else; the caller sends what ends the asker's stream.
// refused is signalled when the server refuses a publish to the asker; release is then to be called. A chunk that the
// client did not take leaves p open.
func (e *Endpoint) sendLast(ctx context.Context, p *openPrompt, requestID string, data []byte, taken *atomic.Bool) (refused <-chan struct{}, release func(settled bool), err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return nil, nil, &NoOpenPromptError{RequestID: requestID}
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, fmt.Errorf("%w: %w", ErrAnswerNotSent, err)
	}
	// The subject is this prompt's own, so there is no earlier send on it for refusals.begin to wait for.
	refused, release = e.refusals.register(p.reply, false)
	if err := ctx.Err(); err != nil { // it can end during the wait for register's lock
		release(true)
		return nil, nil, fmt.Errorf("%w: %w", ErrAnswerNotSent, err)
	}
	if !taken.CompareAndSwap(false, true) {
		release(true)
		return nil, nil, ErrAnswerNotSent
	}
	if err := e.nc.Publish(p.reply, data); err != nil {
		release(true)
		// The client returns these before it writes. Any other may come after bytes have left.
		if errors.Is(err, nats.ErrReconnectBufExceeded) || errors.Is(err, nats.ErrConnectionClosed) ||
			errors.Is(err, nats.ErrConnectionDraining) {
			err = fmt.Errorf("%w: %w", ErrAnswerNotSent, err)
		}
		return nil, nil, err
	}
	p.closed = true
	close(p.done)
	return refused, release, nil
}

// RefusePrompt ends an open prompt with 503 and desc.
func (e *Endpoint) RefusePrompt(requestID, desc string) {
	svc := e.svc()
	if svc == nil {
		return
	}
	if p := svc.open(requestID); p != nil {
		e.send(svc, p, nil, true, "503", desc)
		svc.forget(requestID)
	}
}

// DiscoverRecipient is Discover for a recipient argument: the dotted address owner.group.instance as who shows it, or
// its flat key owner_group_instance. Any other argument is an error that names the form to give.
func DiscoverRecipient(ctx context.Context, nc *nats.Conn, arg string) (string, error) {
	a, err := parseRecipient(sap.KeyOf(arg))
	if err != nil {
		return "", err
	}
	return Discover(ctx, nc, a)
}

// Discover finds the prompt subject of the endpoint at a from $SRV.INFO.agents (SAP §4.3). It matches the prompt
// subject alone, so an endpoint hosted by any SAP SDK is found by its T3.T4.T5; metadata is not read for routing.
func Discover(ctx context.Context, nc *nats.Conn, a sap.Address) (string, error) {
	s, err := a.Subjects()
	if err != nil {
		return "", err
	}
	return discoverSubject(ctx, nc, s.Prompt, a.Flat())
}

func discoverSubject(ctx context.Context, nc *nats.Conn, want, name string) (string, error) {
	inbox := secretInbox(nc)
	sub, err := nc.SubscribeSync(inbox)
	if err != nil {
		return "", err
	}
	defer sub.Unsubscribe()
	if err := nc.PublishRequest("$SRV.INFO."+sap.ServiceName, inbox, nil); err != nil {
		return "", err
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		m, err := sub.NextMsg(time.Until(deadline))
		if err != nil {
			break
		}
		var info micro.Info
		if json.Unmarshal(m.Data, &info) != nil {
			continue
		}
		for _, ep := range info.Endpoints {
			if ep.Name == "prompt" {
				// Any peer can answer the broadcast: accept only the subject SAP derives from the target's name, so
				// a forged answer can neither redirect the prompt nor name a subject its sender could read.
				if ep.Subject == want {
					return want, nil
				}
			}
		}
	}
	return "", &NotOnlineError{Name: name}
}

// Prompt sends a signed live prompt to subject and writes the streamed reply
// to out (SAP §5-§6, §13). It fails on an error chunk or 60 s of silence.
func Prompt(ctx context.Context, nc *nats.Conn, id sapsdk.Identity, name, subject, text string, out io.Writer) error {
	return promptRefs(ctx, nc, nil, id, name, subject, text, out, false)
}

// Prompt is the package-level Prompt on this endpoint's connection. A prompt the server refuses by permissions fails
// at once with a *RefusedError, as a refused mail does (refusal.go), instead of after the reply timeout. With
// ClientOptions.EndDiscoveryWithContext, nothing is published once ctx has ended (*PromptUnsentError).
func (e *Endpoint) Prompt(ctx context.Context, subject, text string, out io.Writer) error {
	return promptRefs(ctx, e.nc, e.refusals, e.Identity(), e.Key(), subject, text, out, e.endDiscovery)
}

func promptRefs(ctx context.Context, nc *nats.Conn, refs *refusals, id sapsdk.Identity, name, subject, text string, out io.Writer, stopIfEnded bool) error {
	if len(text) > MaxPromptBytes {
		return fmt.Errorf("mash: prompt refused: %s %s (this one is %d)", PromptTooLargeCode, promptTooLarge, len(text))
	}
	return promptSendRefs(ctx, nc, refs, id, name, subject, text, out, stopIfEnded)
}

// promptSend is Prompt without the size pre-check, so a test can send what the service must refuse.
func promptSend(ctx context.Context, nc *nats.Conn, id sapsdk.Identity, name, subject, text string, out io.Writer) error {
	return promptSendRefs(ctx, nc, nil, id, name, subject, text, out, false)
}

// promptSendRefs is promptSend with the connection's refusals tracker (nil: no refusal detection, timeout only).
// stopIfEnded publishes nothing when ctx has ended.
func promptSendRefs(ctx context.Context, nc *nats.Conn, refs *refusals, id sapsdk.Identity, name, subject, text string, out io.Writer, stopIfEnded bool) (err error) {
	inbox := secretInbox(nc)
	sub, err := nc.SubscribeSync(inbox)
	if err != nil {
		return err
	}
	defer sub.Unsubscribe()
	m, err := promptMsg(id, name, subject, inbox, text)
	if err != nil {
		return notSent(err)
	}
	var denied chan struct{} // closed when the server refuses the publish; nil when untracked
	published := false
	if refs != nil {
		// A denied publish gets no reply, only a violation on the connection's error handler (refusal.go): register
		// for the subject before publishing, as mail does, and end the reply wait at once when it is refused.
		refused, release, berr := refs.begin(ctx, subject)
		if berr != nil {
			if stopIfEnded && ctx.Err() != nil {
				return &PromptUnsentError{Err: berr}
			}
			return berr
		}
		denied = make(chan struct{})
		settled := true
		defer func() { release(settled) }()
		stop := make(chan struct{})
		defer close(stop)
		go func() {
			select {
			case <-refused:
				close(denied)
				_ = sub.Unsubscribe() // wakes the NextMsg below
			case <-stop:
			}
		}()
		defer func() {
			if published && err != nil && (errors.Is(err, nats.ErrTimeout) || errors.Is(err, context.Canceled)) {
				settled = false
				refs.markDirty(subject)
			}
		}()
	}
	// Here, because waiting to register (refs.begin) can use up the rest of the context and still succeed.
	if stopIfEnded && ctx.Err() != nil {
		return &PromptUnsentError{Err: ctx.Err()}
	}
	published = true
	return promptChunks(ctx, nc, denied, sub, m, out)
}

// promptChunks publishes m and writes the streamed reply chunks to out; refused (nil when untracked) ends the wait.
func promptChunks(ctx context.Context, nc *nats.Conn, refused <-chan struct{}, sub *nats.Subscription, m *nats.Msg, out io.Writer) (err error) {
	if err := nc.PublishMsg(m); err != nil {
		return err
	}
	for {
		wait := 60 * time.Second
		if d, ok := ctx.Deadline(); ok && time.Until(d) < wait {
			wait = time.Until(d)
		}
		silence, cancel := context.WithTimeout(ctx, wait)
		r, err := sub.NextMsgWithContext(silence)
		cancel()
		if err != nil {
			select {
			case <-refused: // nil when not tracked: never ready
				return refusedPrompt(m.Subject)
			default:
			}
			if errors.Is(err, context.DeadlineExceeded) {
				err = nats.ErrTimeout // the text the commands have always printed
			}
			return &PromptSilentError{Wait: wait, Err: err, Ctx: ctx.Err()}
		}
		if code := r.Header.Get("Nats-Service-Error-Code"); code != "" {
			return &PromptRefusedError{Code: code, Desc: r.Header.Get("Nats-Service-Error")}
		}
		if len(r.Data) == 0 && len(r.Header) == 0 {
			return nil
		}
		var c struct {
			Type string          `json:"type"`
			Data json.RawMessage `json:"data"`
		}
		if json.Unmarshal(r.Data, &c) != nil || c.Type != "response" {
			continue // status chunks and unknown types are ignored (§6.6)
		}
		var s string
		if json.Unmarshal(c.Data, &s) != nil {
			var obj struct {
				Text string `json:"text"`
			}
			_ = json.Unmarshal(c.Data, &obj)
			s = obj.Text
		}
		if _, err := io.WriteString(out, s); err != nil {
			return err
		}
	}
}

// promptMsg is the signed request a prompt sends: the text as the payload and the Agent-Sender header.
func promptMsg(id sapsdk.Identity, name, subject, inbox, text string) (*nats.Msg, error) {
	payload := []byte(text)
	h, err := id.Sign(subject, payload, name, time.Now(), "")
	if err != nil {
		return nil, err
	}
	m := nats.NewMsg(subject)
	m.Reply = inbox
	m.Data = payload
	m.Header.Set(sap.HeaderName, h.Encode())
	return m, nil
}

// tokenRand is the test seam of the reply token's random source. It is nil in production, which reads crypto/rand.
// It is atomic so that a test can swap it while an endpoint goroutine of an earlier test still draws a token; a test
// swaps this seam and never crypto/rand's global source, which a live nats-server reads on every accepted connection.
var tokenRand atomic.Pointer[io.Reader]

// tokenSource is the reader the reply token is drawn from: the test seam when set, else crypto/rand.Reader.
func tokenSource() io.Reader {
	if r := tokenRand.Load(); r != nil {
		return *r
	}
	return rand.Reader
}

// secretInbox is a reply subject that no peer can guess, for a request that peers receive: _INBOX.<owner>.<flat> and a
// token of its own. The connection's prefix has one more token, which it must not show (storedmsg.PrivateInboxes).
func secretInbox(nc *nats.Conn) string {
	t := strings.Split(storedmsg.Inbox(nc, tokenSource()), ".")
	return strings.Join(append(t[:min(len(t)-1, 3)], t[len(t)-1]), ".")
}

// BuildRevision is version.BuildRevision.
func BuildRevision(ldflags string, bi *debug.BuildInfo) string {
	return version.BuildRevision(ldflags, bi)
}

// refusedPrompt is the refusal of a prompt to subject, naming the recipient the subject belongs to.
func refusedPrompt(subject string) error {
	to := subject
	if a, _, ok := sap.AddressFromSubject(subject); ok {
		to = a.Flat()
	}
	return &RefusedError{To: to, Subject: subject, Prompt: true}
}
