package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/bogworks/mash/internal/admin"
	"github.com/bogworks/mash/internal/cliframe"
	"github.com/bogworks/mash/internal/sap"
	"github.com/bogworks/mash/internal/sapsdk"
	"github.com/bogworks/mash/internal/store"
	"github.com/bogworks/mash/internal/testenv"
)

var updateInspectGolden = flag.Bool("update-inspect", false, "rewrite cmd/mashctl/testdata/endpoint_inbox.golden.json")

func TestEndpointInboxArgs(t *testing.T) {
	type want struct {
		addr  string
		json  bool
		after uint64
		set   bool
		limit int
	}
	ok := []struct {
		args []string
		want want
	}{
		{[]string{"a.b.c"}, want{addr: "a.b.c"}},
		{[]string{"a.b.c", "--json", "--after", "3", "--limit", "5"}, want{addr: "a.b.c", json: true, after: 3, set: true, limit: 5}},
		{[]string{"a.b.c", "--after=0"}, want{addr: "a.b.c", set: true}},
		{[]string{"--limit=2", "x.y.z"}, want{addr: "x.y.z", limit: 2}},
	}
	for _, c := range ok {
		got, err := parseEpInput(endpointInboxSpec, c.args)
		if err != nil || (want{got.addr.String(), got.json, got.after, got.afterSet, got.limit}) != c.want {
			t.Errorf("%v: %+v %v, want %+v", c.args, got, err, c.want)
		}
	}
	for _, bad := range [][]string{nil, {"--json"}, {"a.b.c", "d.e.f"}, {"a.b.c", "--after"}, {"a.b.c", "--after", "x"}, {"a.b.c", "--after", "-1"}, {"a.b.c", "--from", "2"}, {"a.b.c", "--to", "2"}, {"a.b.c", "--limit", "0"},
		{"a.b.c", "--limit", "-1"}, {"a.b.c", "--frob"}, {"a.b.c", "--json=1"}, {"a.b.c", "--legacy"}, {"a_b_c"}, {"a/b/c"}, {"a.b"}} {
		_, err := parseEpInput(endpointInboxSpec, bad)
		var ce *cliframe.Error
		if err == nil || !errors.As(err, &ce) || ce.Code != 2 {
			t.Errorf("%v: %v, want a usage error", bad, err)
		}
	}
}

// The top-level inbox verb is gone; endpoint inbox is the one form, and its usage errors exit 2.
func TestInboxUsageAndOldVerb(t *testing.T) {
	f := newAuditEnv(t)
	for _, args := range [][]string{{"inbox"}, {"inbox", "inspect", "o.g.a"}} {
		if out, _, code := ctlRun(t, f.e, args...); code != 2 || out != "" {
			t.Errorf("%v: %d %q, want exit 2 and no output (an unknown command)", args, code, out)
		}
	}
	for _, args := range [][]string{{"endpoint", "inbox"}, {"endpoint", "inbox", "o.g.a", "--limit", "0"}, {"endpoint", "inbox", "o.g.a", "--bogus"}} {
		if out, errb, code := ctlRun(t, f.e, args...); code != 2 || out != "" || !strings.HasPrefix(errb, "error: ") || !strings.Contains(errb, "hint: mashctl endpoint inbox --help") && errb != "error: unknown flag --bogus\n" {
			t.Errorf("%v: %d %q %q", args, code, out, errb)
		}
	}
}

// TestEndpointInboxJSONGolden pins the bytes of the JSON with a fixed inspection.
func TestEndpointInboxJSONGolden(t *testing.T) {
	atTerminal(t) // expects the terminal form of --json (#1043)
	in := &admin.InboxInspection{
		Refused:   4,
		Malformed: 1,
		Stream:    admin.InspectedStream{Name: "inbox-acme_team1_alpha", FirstSeq: 1, LastSeq: 5, Messages: 5, Bytes: 812},
		Consumer:  &admin.InspectedConsumer{Name: "deliver", AckFloor: admin.Cursor{Stream: 1, Consumer: 1}, Delivered: admin.Cursor{Stream: 3, Consumer: 3}, NumPending: 1, NumRedelivered: 0, NumAckPending: 2},
	}
	ts := time.Date(2026, 11, 12, 10, 0, 0, 0, time.UTC)
	// claimed, forged and unknown-signer mail was not verified, so each has that class as its reason; a header fault is shown as
	// refused with its class and no sender (REQ-006, CHG-9); verified mail has no reason
	for i, tr := range []string{"verified", "claimed", "forged", "unknown-signer", "malformed"} {
		seq := uint64(i + 1)
		m := admin.InspectedMessage{Seq: seq, MsgID: fmt.Sprintf("id%d", seq), Sender: "acme_team1_bob", Trust: tr,
			StoredAt: ts.Add(time.Duration(i) * time.Minute), Size: 10 * (i + 1), Kind: "message", State: admin.DeliveryState(seq, in.Consumer)}
		switch tr {
		case "claimed", "forged", "unknown-signer":
			m.Reason = "not verified"
		case "malformed":
			m.Sender, m.Reason = "?", "control character in name"
		}
		in.Messages = append(in.Messages, m)
	}
	var buf strings.Builder
	writeJSON(&buf, buildInboxJSON(sap.Address{Owner: "acme", Group: "team1", Instance: "alpha"}, in))
	got := buf.String()
	golden := filepath.Join("testdata", "endpoint_inbox.golden.json")
	if *updateInspectGolden {
		if err := os.WriteFile(golden, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(golden)
	if err != nil {
		t.Fatal(err)
	}
	if got != string(want) {
		t.Fatalf("endpoint inbox --json differs from %s (run with -update-inspect after checking the diff)\n got: %s\nwant: %s", golden, got, want)
	}
	// when is the stored time in RFC 3339 and UTC
	var parsed inboxJSON
	if err := json.Unmarshal([]byte(got), &parsed); err != nil {
		t.Fatal(err)
	}
	for i, m := range parsed.Messages {
		w, err := time.Parse(time.RFC3339Nano, m.When)
		if err != nil || !strings.HasSuffix(m.When, "Z") || !w.Equal(ts.Add(time.Duration(i)*time.Minute)) {
			t.Errorf("message %d when %q, want RFC 3339 UTC %s", m.Number, m.When, ts.Add(time.Duration(i)*time.Minute).Format(time.RFC3339))
		}
	}
	// a stored time with a fraction keeps it (RFC 3339 with nanoseconds, trailing zeros dropped)
	frac := &admin.InboxInspection{Stream: admin.InspectedStream{Name: "inbox-o_g_a"}, Messages: []admin.InspectedMessage{
		{Seq: 1, StoredAt: time.Date(2026, 11, 26, 15, 4, 5, 120000000, time.UTC)},
		{Seq: 2, StoredAt: time.Date(2026, 11, 26, 15, 4, 5, 0, time.UTC)}}}
	fm := buildInboxJSON(sap.Address{Owner: "o", Group: "g", Instance: "a"}, frac).Messages
	if fm[0].When != "2026-11-26T15:04:05.12Z" || fm[1].When != "2026-11-26T15:04:05Z" {
		t.Errorf("fractional when = %q, whole-second when = %q", fm[0].When, fm[1].When)
	}
	// no consumer: every message is not delivered; the messages array is never null
	empty := buildInboxJSON(sap.Address{Owner: "o", Group: "g", Instance: "a"}, &admin.InboxInspection{Stream: admin.InspectedStream{Name: "inbox-o_g_a"}})
	eb, _ := json.Marshal(empty)
	for _, w := range []string{`"messages":[]`, `"address":"o.g.a"`, `"total":0`, `"undelivered":0`} {
		if !strings.Contains(string(eb), w) {
			t.Errorf("%s lacks %s", eb, w)
		}
	}
	for _, banned := range []string{"text", "body", "payload", "msg_id"} {
		if strings.Contains(got, `"`+banned+`"`) {
			t.Errorf("the JSON carries %q", banned)
		}
	}
}

// TestEndpointInboxTable pins the text table: the TRUST column, a header fault shown as refused (CHG-9) with its class as the
// REASON, not-verified mail with its own label and the class not verified, DELIVERED yes or no only.
func TestEndpointInboxTable(t *testing.T) {
	addr := sap.Address{Owner: "acme", Group: "demo", Instance: "bob"}
	now := time.Date(2026, 11, 19, 12, 0, 0, 0, time.UTC)
	in := &admin.InboxInspection{
		Stream:   admin.InspectedStream{Name: "inbox-acme_demo_bob", Messages: 3},
		Consumer: &admin.InspectedConsumer{Name: "deliver", Delivered: admin.Cursor{Stream: 3, Consumer: 3}, NumPending: 0},
		Messages: []admin.InspectedMessage{
			{Seq: 1, Sender: "acme_demo_alice", Trust: "verified", StoredAt: now.Add(-2 * time.Minute), Size: 48, Kind: "task", State: admin.DeliveryState(1, nil)},
			{Seq: 2, Sender: "acme_lab_mallet", Trust: "forged", StoredAt: now.Add(-time.Minute), Size: 61, Kind: "task", State: admin.DeliveryState(2, nil)},
			{Seq: 3, Sender: "?", Trust: "malformed", Reason: "control character in name and a very long tail of words that goes on past column seventy-nine", StoredAt: now.Add(-time.Minute), Size: 5, State: admin.DeliveryState(3, nil)},
			{Seq: 4, Sender: "acme_demo_alice", Trust: "", StoredAt: now.Add(-time.Minute), Size: 5, Kind: "task", State: admin.DeliveryState(4, in3())},
			{Seq: 5, Sender: "?", Trust: "absent", Reason: "not verified", StoredAt: now.Add(-time.Minute), Size: 7, Kind: "task", State: admin.DeliveryState(5, nil)},
			{Seq: 6, Sender: "?", Trust: "malformed", StoredAt: now.Add(-time.Minute), Size: 9, State: admin.DeliveryState(6, nil)},
		},
	}
	rep := buildInboxJSON(addr, in)
	var buf strings.Builder
	if err := writeInboxTable(&buf, addr, rep.Messages, in.Messages, now); err != nil {
		t.Fatal(err)
	}
	want := "\n" +
		"NUMBER  FROM             SENT    TRUST     DELIVERED  KIND  SIZE  REASON\n" +
		"1       alice            2m ago  verified  no         task  48 B\n" +
		"2       acme.lab.mallet  1m ago  forged    no         task  61 B\n" +
		"3       ?                1m ago  refused   no         -     5 B   control char\u2026\n" +
		"4       alice            1m ago  -         yes        task  5 B\n" +
		"5       ?                1m ago  absent    no         task  7 B   not verified\n" +
		"6       ?                1m ago  refused   no         -     9 B   unreadable s…\n"
	if buf.String() != want {
		t.Errorf("table:\n%s\nwant:\n%s", buf.String(), want)
	}
	if rep.Messages[1].Trust != "forged" || rep.Messages[1].Delivered || rep.Messages[2].Trust != "refused" || rep.Messages[2].Reason == "" || rep.Messages[1].Reason != "" ||
		rep.Messages[4].Trust != "absent" || rep.Messages[4].Reason != "not verified" || rep.Messages[5].Reason != "unreadable sender header" {
		t.Errorf("json rows: %+v", rep.Messages)
	}
}

// in3 is a consumer that delivered through message 4.
func in3() *admin.InspectedConsumer {
	return &admin.InspectedConsumer{Name: "deliver", Delivered: admin.Cursor{Stream: 4, Consumer: 4}}
}

func TestInboxWordsAndSizes(t *testing.T) {
	now := time.Date(2026, 11, 19, 12, 0, 0, 0, time.UTC)
	for d, want := range map[time.Duration]string{-time.Second: "0s ago", 40 * time.Second: "40s ago", 2 * time.Minute: "2m ago", 3 * time.Hour: "3h ago", 72 * time.Hour: "3d ago"} {
		if got := ago(now, now.Add(-d)); got != want {
			t.Errorf("ago(%v) = %q, want %q", d, got, want)
		}
	}
	for n, want := range map[int]string{0: "0 B", 48: "48 B", 1536: "1.5 KiB", 3 << 20: "3.0 MiB"} {
		if got := byteSize(n); got != want {
			t.Errorf("byteSize(%d) = %q, want %q", n, got, want)
		}
	}
	if senderAddress("acme_demo_alice") != "acme.demo.alice" || senderAddress("someone") != "someone" || senderAddress("?") != "?" {
		t.Error("senderAddress")
	}
}

const apiAdvisory = "$JS.EVENT.ADVISORY.API"

// recorder sees every subject published in the account by other connections.
type recorder struct {
	mu   sync.Mutex
	subj []string
	sub  *nats.Subscription
	nc   *nats.Conn
}

func record(t *testing.T, nc *nats.Conn) *recorder {
	t.Helper()
	r := &recorder{nc: nc}
	sub, err := nc.Subscribe(">", func(m *nats.Msg) {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.subj = append(r.subj, m.Subject)
		if m.Subject == apiAdvisory { // the server's record of an API request: the request's own subject is what it did
			var adv struct {
				Subject string `json:"subject"`
			}
			if json.Unmarshal(m.Data, &adv) == nil && adv.Subject != "" {
				r.subj = append(r.subj, adv.Subject)
			}
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	r.sub = sub
	if err := nc.Flush(); err != nil {
		t.Fatal(err)
	}
	return r
}

func (r *recorder) stop(t *testing.T) []string {
	t.Helper()
	_ = r.nc.Flush()
	time.Sleep(300 * time.Millisecond)
	_ = r.sub.Unsubscribe()
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string{}, r.subj...)
}

// onlyReads fails on any published subject that is not one of the read APIs the inspection is allowed.
func onlyReads(t *testing.T, subjects []string) {
	t.Helper()
	var info, get, cinfo int
	for _, s := range subjects {
		switch {
		case strings.HasPrefix(s, "_INBOX."), s == apiAdvisory:
		case strings.HasPrefix(s, "$JS.API.STREAM.INFO."):
			info++
		case strings.HasPrefix(s, "$JS.API.DIRECT.GET.") || strings.HasPrefix(s, "$JS.API.STREAM.MSG.GET."):
			get++
		case strings.HasPrefix(s, "$JS.API.CONSUMER.INFO.") && strings.HasSuffix(s, "."+store.Consumer):
			cinfo++
		default:
			t.Errorf("the inspection published %q: only STREAM.INFO, DIRECT.GET and CONSUMER.INFO of deliver are allowed", s)
		}
	}
	if info == 0 || get == 0 || cinfo == 0 {
		t.Errorf("the recorder saw info=%d get=%d consumer_info=%d: it is not recording", info, get, cinfo)
	}
}

type inboxSnap struct {
	State                                     jetstream.StreamState
	Config                                    jetstream.StreamConfig
	CFG                                       jetstream.ConsumerConfig
	Delivered, AckFloor                       jetstream.SequenceInfo
	NumAckPending, NumRedelivered, NumWaiting int
	NumPending                                uint64
	Consumers                                 int
}

func snapInbox(t *testing.T, js jetstream.JetStream, stream string) inboxSnap {
	t.Helper()
	ctx := context.Background()
	s, err := js.Stream(ctx, stream)
	if err != nil {
		t.Fatal(err)
	}
	si, err := s.Info(ctx)
	if err != nil {
		t.Fatal(err)
	}
	c, err := s.Consumer(ctx, store.Consumer)
	if err != nil {
		t.Fatal(err)
	}
	ci, err := c.Info(ctx)
	if err != nil {
		t.Fatal(err)
	}
	st := si.State
	st.LastTime = time.Time{}
	return inboxSnap{State: st, Config: si.Config, CFG: ci.Config, Delivered: ci.Delivered, AckFloor: ci.AckFloor,
		NumAckPending: ci.NumAckPending, NumRedelivered: ci.NumRedelivered, NumWaiting: ci.NumWaiting, NumPending: ci.NumPending, Consumers: si.State.Consumers}
}

// waitPending waits until the deliver consumer counts n messages as pending. The server acknowledges a publish before it
// adds the message to the consumer's count, so an inbox read right after a burst can show fewer as not delivered.
func waitPending(t *testing.T, js jetstream.JetStream, stream string, n uint64) {
	t.Helper()
	var got uint64
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		c, err := js.Consumer(context.Background(), stream, store.Consumer)
		if err != nil {
			t.Fatal(err)
		}
		if got = c.CachedInfo().NumPending; got == n {
			return
		}
	}
	t.Fatalf("the consumer of %s counts %d pending, want %d", stream, got, n)
}

func sendSigned(t *testing.T, js jetstream.JetStream, subject string, payload []byte, hdr nats.Header) {
	t.Helper()
	m := &nats.Msg{Subject: subject, Data: payload, Header: hdr}
	if _, err := js.PublishMsg(context.Background(), m); err != nil {
		t.Fatalf("publish: %v", err)
	}
}

func identityOf(t *testing.T, creds string) sapsdk.Identity {
	t.Helper()
	raw, err := os.ReadFile(creds)
	if err != nil {
		t.Fatal(err)
	}
	id, err := sapsdk.IdentityFromCredsAt(creds, raw)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func signedHdr(t *testing.T, id sapsdk.Identity, subject string, payload []byte, name string, at time.Time, msgID, kind string) nats.Header {
	t.Helper()
	h, err := id.Sign(subject, payload, name, at, msgID)
	if err != nil {
		t.Fatal(err)
	}
	hdr := nats.Header{}
	hdr.Set(sap.HeaderName, h.Encode())
	hdr.Set(jetstream.MsgIDHeader, msgID)
	hdr.Set("Mash-Kind", kind)
	return hdr
}

// inspectFixture: endpoint o.g.box holding six messages of every trust class; the deliver consumer has fetched
// four and acknowledged 1, 2 and 4 (so the ack floor is 2, and 3 and 4 are delivered above it).
// sndKey is the directory key the sender o.g.snd signs its messages with.
var sndKey = ad("snd").Flat()

func inspectFixture(t *testing.T) (*auditFixture, string) {
	f := newAuditEnv(t)
	f.endpoint(t, ad("box"))
	subject := ad("box").MailSubject()
	sndCreds, sndUser := f.e.Mint(t, ad("snd"))
	f.provision(t, ad("snd"), sndUser)
	snd := identityOf(t, sndCreds)
	ghostCreds, _ := f.e.Mint(t, ad("ghostsender")) // signs, but is not in the directory
	ghost := identityOf(t, ghostCreds)
	now := time.Now()

	p := func(s string) []byte { return []byte(s) }
	sendSigned(t, f.js, subject, p("one"), signedHdr(t, snd, subject, p("one"), sndKey, now, "msg-1", "message"))        // 1 verified
	sendSigned(t, f.js, subject, p("two!"), signedHdr(t, ghost, subject, p("two!"), sndKey, now, "msg-2", "reply"))      // 2 unknown-signer (name snd, other key)
	sendSigned(t, f.js, subject, p("three"), signedHdr(t, snd, subject, p("tampered"), sndKey, now, "msg-3", "message")) // 3 forged
	claimed := nats.Header{}
	claimed.Set(sap.HeaderName, `{"v":1,"account":"`+snd.Account+`","user":"`+snd.User+`","name":"someone"}`)
	claimed.Set(jetstream.MsgIDHeader, "msg-4")
	claimed.Set("Mash-Kind", "message")
	sendSigned(t, f.js, subject, p("four"), claimed)                                                                                // 4 claimed
	sendSigned(t, f.js, subject, p("five"), signedHdr(t, snd, subject, p("five"), sndKey, now.Add(-time.Hour), "msg-5", "message")) // 5 stale
	sendSigned(t, f.js, subject, p("six"), nats.Header{"Nats-Msg-Id": {"msg-6"}})                                                   // 6 no sender header

	c, err := f.js.Consumer(context.Background(), ad("box").InboxStream(), store.Consumer)
	if err != nil {
		t.Fatal(err)
	}
	b, err := c.Fetch(4, jetstream.FetchMaxWait(5*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	for m := range b.Messages() {
		md, _ := m.Metadata()
		if md.Sequence.Stream == 3 {
			continue // left unacknowledged
		}
		if err := m.DoubleAck(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	return f, ad("box").InboxStream()
}

// inboxRows is the numbers in the first column of the table of `endpoint inbox`, in order.
func inboxRows(out string) []string {
	var nums []string
	row := regexp.MustCompile(`^(\d+)\s+\S+\s+\d+[smhd] ago\s`)
	for _, l := range strings.Split(out, "\n") {
		if m := row.FindStringSubmatch(l); m != nil {
			nums = append(nums, m[1])
		}
	}
	return nums
}

func TestEndpointInboxLive(t *testing.T) {
	f, stream := inspectFixture(t)
	before := snapInbox(t, f.js, stream)
	rec := record(t, f.nc)
	out, errb, code := ctlRun(t, f.e, "endpoint", "inbox", "o.g.box", "--json")
	subjects := rec.stop(t)
	if code != 0 {
		t.Fatalf("exit %d: %q", code, errb)
	}
	onlyReads(t, subjects)

	var r struct {
		Address     string `json:"address"`
		Total       int    `json:"total"`
		Undelivered int    `json:"undelivered"`
		Messages    []struct {
			Number    uint64 `json:"number"`
			From      string `json:"from"`
			Delivered bool   `json:"delivered"`
			Kind      string `json:"kind"`
			Size      int    `json:"size"`
		} `json:"messages"`
	}
	if err := json.Unmarshal([]byte(out), &r); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if r.Address != "o.g.box" || r.Total != 6 || r.Undelivered != 2 || len(r.Messages) != 6 {
		t.Fatalf("header: %+v", r)
	}
	wantDelivered := []bool{true, true, true, true, false, false}
	wantSize := []int{3, 4, 5, 4, 4, 3}
	wantKind := []string{"message", "reply", "message", "message", "message", ""}
	wantFrom := []string{"o.g.snd", "o.g.snd", "o.g.snd", "someone", "o.g.snd", "?"}
	for i, m := range r.Messages {
		if m.Number != uint64(i+1) || m.Delivered != wantDelivered[i] || m.Size != wantSize[i] || m.Kind != wantKind[i] || m.From != wantFrom[i] {
			t.Errorf("message %d: %+v", i+1, m)
		}
	}
	for _, banned := range []string{"one", "two!", "tampered", "three", "five", "six"} { // no message text
		if strings.Contains(out, `"`+banned+`"`) {
			t.Errorf("the output carries message text %q", banned)
		}
	}
	// nothing changed
	if after := snapInbox(t, f.js, stream); !reflect.DeepEqual(before, after) {
		t.Fatalf("inbox changed the inbox:\nbefore %+v\nafter  %+v", before, after)
	}

	// text form
	inboxNow = func() time.Time { return time.Now().Add(2 * time.Minute) }
	t.Cleanup(func() { inboxNow = time.Now })
	txt, errb, code := ctlRun(t, f.e, "endpoint", "inbox", "o.g.box")
	if code != 0 || errb != "" || !strings.HasPrefix(txt, "6 messages for o.g.box, 2 not delivered.\n\nNUMBER  FROM") ||
		strings.Join(inboxRows(txt), ",") != "1,2,3,4,5,6" || !strings.Contains(txt, "2m ago") {
		t.Errorf("text: %d %q\n%s", code, errb, txt)
	}
	if lines := strings.Split(txt, "\n"); !strings.HasPrefix(lines[3], "1       snd   ") || !strings.Contains(lines[3], "yes") || !strings.Contains(lines[3], " 3 B") {
		t.Errorf("first row %q: the sender is the name in the endpoint's own owner and group", lines[3])
	}
	for _, banned := range []string{"tampered", "msg-1", "three"} {
		if strings.Contains(txt, banned) {
			t.Errorf("the text carries %q", banned)
		}
	}

	if !strings.Contains(txt, "TRUST") || !strings.Contains(txt, "verified") {
		t.Errorf("the text lacks the TRUST column:\n%s", txt)
	}

	// after and limit
	txt, _, code = ctlRun(t, f.e, "endpoint", "inbox", "o.g.box", "--after", "2", "--limit", "3")
	if code != 0 || strings.Join(inboxRows(txt), ",") != "3,4,5" {
		t.Errorf("--after 2 --limit 3: %d\n%s", code, txt)
	}
	for _, flag := range []string{"--from", "--to"} {
		if o, e, code := ctlRun(t, f.e, "endpoint", "inbox", "o.g.box", flag, "2"); code != 2 || o != "" || !strings.HasPrefix(e, "error: unknown ") {
			t.Errorf("%s: %d %q %q", flag, code, o, e)
		}
	}
	if o, e, code := ctlRun(t, f.e, "endpoint", "inbox", "o.g.box", "--after", "x"); code != 2 || o != "" || !strings.HasPrefix(e, "error: --after must be a whole number\nhint: mashctl endpoint inbox --help") {
		t.Errorf("--after x: %d %q %q", code, o, e)
	}
	out, _, _ = ctlRun(t, f.e, "endpoint", "inbox", "o.g.box", "--json", "--limit", "2")
	var r2 struct {
		Total    int `json:"total"`
		Messages []struct {
			Number uint64 `json:"number"`
		} `json:"messages"`
	}
	_ = json.Unmarshal([]byte(out), &r2)
	if r2.Total != 6 || len(r2.Messages) != 2 || r2.Messages[0].Number != 5 || r2.Messages[1].Number != 6 {
		t.Errorf("--limit 2 is the last two, oldest first, and total stays the stream's: %+v", r2)
	}
	if after := snapInbox(t, f.js, stream); !reflect.DeepEqual(before, after) {
		t.Fatalf("later runs changed the inbox")
	}
}

// What the CLI leaves out is still read: the sender's trust, the message id and the consumer's cursors, through the
// admin call the command uses.
func TestInspectInboxCallKeepsTrustAndCursors(t *testing.T) {
	f, stream := inspectFixture(t)
	adm, err := admin.New(f.e.Conn(t, f.e.AdminCreds), f.e.Owner, f.e.AccountKey())
	if err != nil {
		t.Fatal(err)
	}
	in, err := adm.InspectInbox(context.Background(), ad("box"), admin.InspectOptions{})
	if err != nil {
		t.Fatal(err)
	}
	wantTrust := []string{"verified", "unknown-signer", "forged", "claimed", "stale", "absent"}
	wantState := []string{admin.StateAcked, admin.StateAcked, admin.StateAckUnsure, admin.StateAckUnsure, admin.StateUndelivered, admin.StateUndelivered}
	if len(in.Messages) != 6 {
		t.Fatalf("%d messages", len(in.Messages))
	}
	if got := in.Messages[2]; got.Trust != "forged" || got.Reason != "not verified" {
		t.Errorf("forged message: trust %q, reason %q, want reason \"not verified\"", got.Trust, got.Reason)
	}
	for i, m := range in.Messages {
		if m.Seq != uint64(i+1) || m.Trust != wantTrust[i] || m.State != wantState[i] || m.MsgID != fmt.Sprintf("msg-%d", i+1) {
			t.Errorf("message %d: %+v, want trust %s state %s", i+1, m, wantTrust[i], wantState[i])
		}
		if m.StoredAt.IsZero() {
			t.Errorf("message %d has no store time", i+1)
		}
	}
	c := in.Consumer
	if c == nil || c.Name != "deliver" || c.NumAckPending != 1 || c.NumPending != 2 || c.NumRedelivered != 0 || c.AckFloor.Stream != 2 || c.Delivered.Stream != 4 || c.Delivered.Consumer != 4 {
		t.Errorf("consumer: %+v", c)
	}
	if in.Stream.Name != stream || in.Stream.FirstSeq != 1 || in.Stream.LastSeq != 6 || in.Stream.Messages != 6 || in.Stream.Bytes == 0 {
		t.Errorf("stream: %+v", in.Stream)
	}
}

func TestEndpointInboxNoConsumerAndRefusals(t *testing.T) {
	f := newAuditEnv(t)
	f.endpoint(t, ad("plain"))
	f.publish(t, ad("plain").MailSubject(), 2)
	if err := f.js.DeleteConsumer(context.Background(), ad("plain").InboxStream(), store.Consumer); err != nil {
		t.Fatal(err)
	}
	out, errb, code := ctlRun(t, f.e, "endpoint", "inbox", "o.g.plain", "--json")
	var r struct {
		Total, Undelivered int
		Messages           []struct{ Delivered bool }
	}
	if code != 0 || json.Unmarshal([]byte(out), &r) != nil || r.Total != 2 || r.Undelivered != 2 || len(r.Messages) != 2 || r.Messages[0].Delivered || r.Messages[1].Delivered {
		t.Fatalf("no consumer: %d %q %q", code, out, errb)
	}
	if txt, _, code := ctlRun(t, f.e, "endpoint", "inbox", "o.g.plain"); code != 0 || !strings.HasPrefix(txt, "2 messages for o.g.plain, 2 not delivered.\n") {
		t.Errorf("text without consumer: %d %q", code, txt)
	}
	for _, addr := range []string{"o.g.nobody", "no.such.endpoint"} {
		if out, errb, code := ctlRun(t, f.e, "endpoint", "inbox", addr); code != 1 || out != "" || !strings.HasPrefix(errb, "error: ") {
			t.Errorf("%q: %d %q %q, want exit 1 and a message", addr, code, out, errb)
		}
	}
	// not an address at all, or not the dotted form: usage, with the form to give
	for _, addr := range []string{"nobody", "has.two", "Bad Name", "o.g", "o_g_plain", "o/g/plain", "claude_o_nobody"} {
		if out, errb, code := ctlRun(t, f.e, "endpoint", "inbox", addr); code != 2 || out != "" || !strings.Contains(errb, "write owner.group.name") {
			t.Errorf("%q: %d %q %q, want exit 2 and the form to give", addr, code, out, errb)
		}
	}
	// a record without a stream is refused, not a connection failure
	if err := f.js.DeleteStream(context.Background(), ad("plain").InboxStream()); err != nil {
		t.Fatal(err)
	}
	if _, errb, code := ctlRun(t, f.e, "endpoint", "inbox", "o.g.plain"); code != 1 || errb != "error: o.g.plain has no inbox\nhint: mashctl doctor\n" {
		t.Errorf("no stream: %d %q", code, errb)
	}
}

func TestEndpointInboxAddressesAreDistinct(t *testing.T) {
	f := newAuditEnv(t)
	ops := sap.Address{Owner: testenv.Owner, Group: "team1", Instance: "ops1"}
	f.endpoint(t, ops)
	f.publish(t, ops.MailSubject(), 2)
	f.endpoint(t, ad("ops1")) // the same instance token in another group is another endpoint
	f.publish(t, ad("ops1").MailSubject(), 1)

	count := func(addr string) (string, int) {
		out, errb, code := ctlRun(t, f.e, "endpoint", "inbox", addr, "--json")
		if code != 0 {
			return errb, code
		}
		var r struct {
			Address  string
			Messages []any
		}
		if err := json.Unmarshal([]byte(out), &r); err != nil {
			t.Fatal(err)
		}
		return fmt.Sprintf("%s/%d", r.Address, len(r.Messages)), code
	}
	for _, c := range []struct{ addr, want string }{{"o.team1.ops1", "o.team1.ops1/2"}, {"o.g.ops1", "o.g.ops1/1"}} {
		if got, code := count(c.addr); code != 0 || got != c.want {
			t.Errorf("%v: %q (%d), want %s", c.addr, got, code, c.want)
		}
	}
	// an address in another group or owner does not name the endpoint
	if _, code := count("o.team9.ops1"); code != 1 {
		t.Errorf("wrong group: exit %d", code)
	}
	if _, code := count("other.team1.ops1"); code != 1 {
		t.Errorf("wrong owner: exit %d", code)
	}
}

func TestEndpointInboxCannotComplete(t *testing.T) {
	f := newAuditEnv(t)
	env := map[string]string{"HOME": t.TempDir(), "MASH_SERVER": "nats://127.0.0.1:1", "MASH_ENDPOINT": f.e.Owner + ".dev." + "x", "MASH_ADMIN_CREDS": f.e.AdminCreds, "MASH_DANGEROUSLY_SKIP_NATS_ENCRYPTION": "1"}
	var out, errb strings.Builder
	if code := runEnv([]string{"endpoint", "inbox", "o.g.x"}, func(k string) string { return env[k] }, &out, &errb); code != 1 || out.String() != "" || !strings.HasPrefix(errb.String(), "error: ") {
		t.Fatalf("exit %d, want 1: %q %q", code, out.String(), errb.String())
	}
}

// A window past the stream's last sequence lists nothing, but the header count is still the stream's: the refused mail
// is counted over the whole stream, not over the window.
func TestInspectCountsRefusedPastTheWindow(t *testing.T) {
	f, _ := inspectFixture(t)
	adm, err := admin.New(f.e.Conn(t, f.e.AdminCreds), f.e.Owner, f.e.AccountKey())
	if err != nil {
		t.Fatal(err)
	}
	whole, err := adm.InspectInbox(context.Background(), ad("box"), admin.InspectOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if whole.Refused == 0 {
		t.Fatalf("fixture has no refused mail: %+v", whole.Messages)
	}
	past, err := adm.InspectInbox(context.Background(), ad("box"), admin.InspectOptions{From: whole.Stream.LastSeq + 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(past.Messages) != 0 {
		t.Errorf("%d messages listed past the last sequence", len(past.Messages))
	}
	if past.Refused != whole.Refused {
		t.Errorf("refused %d past the window, want the stream's %d", past.Refused, whole.Refused)
	}
}

// The JSON refused count and the text header count only the mail mashctl finds malformed, not every message the endpoint
// would refuse.
func TestInboxRefusedCountIsMalformedOnly(t *testing.T) {
	in := &admin.InboxInspection{Refused: 4, Malformed: 1, Stream: admin.InspectedStream{Name: "inbox-o_g_a", Messages: 5}}
	if rep := buildInboxJSON(sap.Address{Owner: "o", Group: "g", Instance: "a"}, in); rep.Refused != 1 {
		t.Errorf("refused %d, want 1 (the malformed count)", rep.Refused)
	}
	if got := malformedPart(in.Malformed, false); got != ", 1 refused as malformed" {
		t.Errorf("header part %q", got)
	}
}

// A malformed message's headers are the sender's claims: its Mash-Kind is not shown. The inspection carries no kind for
// it, the JSON leaves it empty and the table prints "-".
func TestInspectInboxMalformedMessageHasNoKind(t *testing.T) {
	f := newAuditEnv(t)
	f.endpoint(t, ad("box"))
	subject := ad("box").MailSubject()
	h := nats.Header{}
	h.Set(sap.HeaderName, "{not json")
	h.Set(jetstream.MsgIDHeader, "msg-1")
	h.Set("Mash-Kind", "task")
	sendSigned(t, f.js, subject, []byte("bad"), h)
	adm, err := admin.New(f.e.Conn(t, f.e.AdminCreds), f.e.Owner, f.e.AccountKey())
	if err != nil {
		t.Fatal(err)
	}
	in, err := adm.InspectInbox(context.Background(), ad("box"), admin.InspectOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(in.Messages) != 1 || in.Messages[0].Trust != "malformed" || in.Messages[0].Kind != "" {
		t.Fatalf("messages %+v: want one malformed message with no kind", in.Messages)
	}
	rep := buildInboxJSON(ad("box"), in)
	if rep.Messages[0].Kind != "" {
		t.Errorf("JSON kind %q, want empty", rep.Messages[0].Kind)
	}
	var buf strings.Builder
	if err := writeInboxTable(&buf, ad("box"), rep.Messages, in.Messages, time.Now()); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(buf.String(), "task") || !regexp.MustCompile(`refused\s+no\s+-\s`).MatchString(buf.String()) {
		t.Errorf("table:\n%s\nwant kind -", buf.String())
	}
}

// Past 1000 stored messages the header count is the newest 1000 and says so with a "+"; the JSON keeps refused as the
// number and adds refused_capped. Under the cap neither changes.
func TestEndpointInboxRefusedCap(t *testing.T) {
	f := newAuditEnv(t)
	f.endpoint(t, ad("box"))
	subject := ad("box").MailSubject()
	bad := func(id string) nats.Header {
		h := nats.Header{}
		h.Set(sap.HeaderName, "{not json")
		h.Set(jetstream.MsgIDHeader, id)
		return h
	}
	sendSigned(t, f.js, subject, []byte("old"), bad("old-1")) // sequence 1: outside the newest 1000 once 1001 are stored
	f.publish(t, subject, 998)
	sendSigned(t, f.js, subject, []byte("new"), bad("new-1")) // sequence 1000
	waitPending(t, f.js, ad("box").InboxStream(), 1000)

	out, _, code := ctlRun(t, f.e, "endpoint", "inbox", "o.g.box", "--limit", "1")
	if code != 0 || !strings.Contains(out, "1000 messages for o.g.box, 1000 not delivered, 2 refused as malformed.") {
		t.Fatalf("under the cap: exit %d\n%s", code, out)
	}
	js1, _, _ := ctlRun(t, f.e, "endpoint", "inbox", "o.g.box", "--limit", "1", "--json")
	var r struct {
		Refused       int   `json:"refused"`
		RefusedCapped *bool `json:"refused_capped"`
	}
	if err := json.Unmarshal([]byte(js1), &r); err != nil || r.Refused != 2 || r.RefusedCapped == nil || *r.RefusedCapped {
		t.Fatalf("under the cap json: %+v %v\n%s", r, err, js1)
	}

	f.publish(t, subject, 1) // 1001 stored: sequence 1 is no longer counted
	waitPending(t, f.js, ad("box").InboxStream(), 1001)
	out, _, code = ctlRun(t, f.e, "endpoint", "inbox", "o.g.box", "--limit", "1")
	if code != 0 || !strings.Contains(out, "1001 messages for o.g.box, 1001 not delivered, 1+ refused as malformed.") {
		t.Fatalf("over the cap: exit %d\n%s", code, out)
	}
	js2, _, _ := ctlRun(t, f.e, "endpoint", "inbox", "o.g.box", "--limit", "1", "--json")
	r.RefusedCapped = nil
	if err := json.Unmarshal([]byte(js2), &r); err != nil || r.Refused != 1 || r.RefusedCapped == nil || !*r.RefusedCapped {
		t.Fatalf("over the cap json: %+v %v\n%s", r, err, js2)
	}
	// a window over the old message is judged on its own row and leaves the count alone
	out, _, code = ctlRun(t, f.e, "endpoint", "inbox", "o.g.box", "--after", "0", "--limit", "1")
	if code != 0 || !strings.Contains(out, "1+ refused as malformed") || !regexp.MustCompile(`(?m)^1\s+\?\s.*refused`).MatchString(out) {
		t.Fatalf("old window: exit %d\n%s", code, out)
	}
}

func TestMalformedPartCapped(t *testing.T) {
	for _, c := range []struct {
		n      int
		capped bool
		want   string
	}{{0, false, ""}, {3, false, ", 3 refused as malformed"}, {0, true, ", 0 refused as malformed in the newest 1000"}, {2, true, ", 2+ refused as malformed"}} {
		if got := malformedPart(c.n, c.capped); got != c.want {
			t.Errorf("malformedPart(%d, %v) = %q, want %q", c.n, c.capped, got, c.want)
		}
	}
}

func TestInboxSummary(t *testing.T) {
	long := "acme.development." + strings.Repeat("a", 45)
	for _, tc := range []struct {
		name      string
		total     uint64
		und       uint64
		addr      string
		malformed int
		capped    bool
		want      string
		lines     int
	}{
		{"short unchanged", 3, 1, "acme.dev.alice", 0, false, "3 messages for acme.dev.alice, 1 not delivered.", 1},
		{"singular", 1, 1, "acme.dev.alice", 0, false, "1 message for acme.dev.alice, 1 not delivered.", 1},
		{"wraps", 1010, 1010, "acme.dev.alice", 1000, true, "1010 messages for acme.dev.alice,\n  1010 not delivered, 1000+ refused as malformed.", 2},
		{"long address", 1010, 1010, long, 1000, true, "1010 messages for\n  " + long + ",\n  1010 not delivered, 1000+ refused as malformed.", 3},
		{"singular long address", 1, 1, long, 5, false, "1 message for " + long + ",\n  1 not delivered, 5 refused as malformed.", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := inboxSummary(tc.total, tc.und, tc.addr, tc.malformed, tc.capped)
			if got != tc.want {
				t.Errorf("got %q, want %q", got, tc.want)
			}
			lines := strings.Split(got, "\n")
			if len(lines) != tc.lines {
				t.Errorf("got %d lines, want %d", len(lines), tc.lines)
			}
			for _, l := range lines {
				if n := len([]rune(l)); n > 79 {
					t.Errorf("line is %d columns: %q", n, l)
				}
			}
		})
	}
}

func TestInboxEmptyWraps(t *testing.T) {
	// the longest valid address: three tokens of 32, 16 and 14 characters, 64 with the dots
	long := "acme-international-holdings-corp.development-team.night-shift-ro"
	if _, err := sap.ParseAddress(long); err != nil || len(long) != sap.MaxIdentityLen {
		t.Fatalf("not a maximum-length address: %v, %d", err, len(long))
	}
	for _, tc := range []struct{ name, addr, want string }{
		{"short unchanged", "acme.demo.bob", "No messages for acme.demo.bob."},
		{"longest valid", long, "No messages for\n  " + long + "."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := inboxEmpty(tc.addr)
			if got != tc.want {
				t.Errorf("got %q, want %q", got, tc.want)
			}
			for _, l := range strings.Split(got, "\n") {
				if n := len([]rune(l)); n > 79 {
					t.Errorf("line is %d columns: %q", n, l)
				}
			}
		})
	}
}
