package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nats-io/jwt/v2"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nkeys"

	"github.com/bogworks/mash/internal/cliframe"
	"github.com/bogworks/mash/internal/config"
	"github.com/bogworks/mash/internal/endpoint"
)

// A credential delivery at a shell (ADR 0218): mash inbox and mash read take it under the checks of serve, report it
// once on stderr, and never show its JWT.

func (w *world) mailCredential(t *testing.T, to, body, version string) {
	t.Helper()
	m := nats.NewMsg(tAddr(to).MailSubject())
	m.Data = []byte(body)
	m.Header.Set("Mash-Credential", version)
	m.Header.Set("Mash-Kind", "fyi")
	if _, err := w.e.Conn(t, w.e.AdminCreds).RequestMsg(m, testWait); err != nil {
		t.Fatalf("publish: %v", err)
	}
}

func credFileOf(t *testing.T, w *world, name string) (raw []byte, iat int64) {
	t.Helper()
	raw, err := os.ReadFile(w.env[name]["MASH_CREDS"])
	if err != nil {
		t.Fatal(err)
	}
	tok, err := nkeys.ParseDecoratedJWT(raw)
	if err != nil {
		t.Fatal(err)
	}
	uc, err := jwt.DecodeUserClaims(tok)
	if err != nil {
		t.Fatal(err)
	}
	return raw, uc.IssuedAt
}

// cliSplit runs a command and returns stdout and stderr apart.
func (w *world) cliSplit(t *testing.T, as string, args ...string) (stdout, stderr string, code int) {
	t.Helper()
	var out, errb bytes.Buffer
	code = run(args, envFrom(w.env[as]), strings.NewReader(""), &out, &errb)
	return out.String(), withoutPlainWarning(errb.String()), code
}

func TestInboxTakesACredentialOnceAndNeverShowsItsJWT(t *testing.T) {
	w := newWorld(t, "a")
	raw0, iat0 := credFileOf(t, w, "a")
	tok := w.e.Reissue(t, w.env["a"]["MASH_CREDS"], tAddr("a").String(), iat0+5)
	w.mailCredential(t, "a", tok, "1")

	out, errs, code := w.cliSplit(t, "a", "inbox")
	if code != 0 {
		t.Fatalf("inbox: %d %q %q", code, out, errs)
	}
	raw1, iat1 := credFileOf(t, w, "a")
	if iat1 != iat0+5 || bytes.Equal(raw0, raw1) {
		t.Fatalf("the creds file was not swapped: iat %d, want %d", iat1, iat0+5)
	}
	if !strings.Contains(errs, "mash took a new credential for this endpoint (issued ") {
		t.Fatalf("report: %q", errs)
	}
	if strings.Contains(out+errs, tok) || strings.Contains(out+errs, "eyJ") {
		t.Fatalf("the JWT is shown: %q %q", out, errs)
	}
	if !strings.Contains(out, "credential taken") || !strings.Contains(out, "mash") {
		t.Fatalf("listing: %q", out)
	}
	for _, l := range strings.Split(out, "\n") {
		if len(l) > 79 {
			t.Errorf("line over 79 columns: %q", l)
		}
	}

	// a later command: silent, nothing replaced, still no JWT
	out2, errs2, _ := w.cliSplit(t, "a", "inbox")
	if errs2 != "" || !strings.Contains(out2, "credential taken") || strings.Contains(out2, "eyJ") {
		t.Fatalf("later inbox: %q %q", out2, errs2)
	}
	if raw2, _ := credFileOf(t, w, "a"); !bytes.Equal(raw1, raw2) {
		t.Fatal("a later command replaced the creds file")
	}

	// --json: a structured field and no JWT
	js, jerrs, _ := w.cliSplit(t, "a", "inbox", "--json")
	if jerrs != "" || strings.Contains(js, "eyJ") {
		t.Fatalf("json: %q %q", js, jerrs)
	}
	var doc struct {
		Messages []struct {
			Number     int `json:"number"`
			Credential *struct {
				Issued  string `json:"issued"`
				Taken   bool   `json:"taken"`
				Refused string `json:"refused"`
			} `json:"credential"`
		} `json:"messages"`
	}
	if err := json.Unmarshal([]byte(js), &doc); err != nil || len(doc.Messages) != 1 || doc.Messages[0].Credential == nil {
		t.Fatalf("json: %v %q", err, js)
	}
	c := doc.Messages[0].Credential
	if !c.Taken || c.Refused != "" || c.Issued != time.Unix(iat0+5, 0).UTC().Format(time.RFC3339) {
		t.Fatalf("credential: %+v", c)
	}

	// mash read shows the same entry, text and --json
	rd, _, _ := w.cliSplit(t, "a", "read", "1")
	rj, _, _ := w.cliSplit(t, "a", "read", "1", "--json")
	if strings.Contains(rd+rj, "eyJ") || !strings.Contains(rd, "> credential taken\n> issued ") || !strings.Contains(rj, `"credential"`) {
		t.Fatalf("read: %q %q", rd, rj)
	}
}

func TestReadTakesAPendingCredential(t *testing.T) {
	w := newWorld(t, "a")
	_, iat0 := credFileOf(t, w, "a")
	tok := w.e.Reissue(t, w.env["a"]["MASH_CREDS"], tAddr("a").String(), iat0+5)
	w.mailCredential(t, "a", tok, "1")
	out, errs, code := w.cliSplit(t, "a", "read", "1")
	if code != 0 || strings.Contains(out+errs, "eyJ") || !strings.Contains(out, "credential taken") || !strings.Contains(errs, "mash took a new credential") {
		t.Fatalf("read: %d %q %q", code, out, errs)
	}
	if _, iat := credFileOf(t, w, "a"); iat != iat0+5 {
		t.Fatalf("iat %d", iat)
	}
}

func TestInboxRefusesForgedCredentialDeliveries(t *testing.T) {
	w := newWorld(t, "a")
	creds := w.env["a"]["MASH_CREDS"]
	raw0, iat0 := credFileOf(t, w, "a")
	other, _ := nkeys.CreateUser()
	otherPub, _ := other.PublicKey()
	otherAcct, _ := nkeys.CreateAccount()
	otherAcctPub, _ := otherAcct.PublicKey()

	sign := func(userPub, name, acct string, kp nkeys.KeyPair, iat int64) string {
		uc := jwt.NewUserClaims(userPub)
		uc.Name = name
		uc.IssuerAccount = acct
		tok, err := uc.Encode(kp)
		if err != nil {
			t.Fatal(err)
		}
		return w.e.SetIssuedAtBy(t, kp, tok, iat)
	}
	good := w.e.Reissue(t, creds, tAddr("a").String(), iat0+5)
	userPub := userPubOf(t, good)
	cases := []struct {
		name, body, version, check string
	}{
		{"other key", sign(otherPub, tAddr("a").String(), w.e.Account, w.e.SigningKey(t), iat0+5), "1", "wrong key"},
		{"other account", sign(userPub, tAddr("a").String(), otherAcctPub, otherAcct, iat0+5), "1", "wrong account"},
		{"other name", w.e.Reissue(t, creds, tAddr("b").String(), iat0+5), "1", "wrong name"},
		{"unknown version", good, "2", "wrong version"},
		{"older", w.e.Reissue(t, creds, tAddr("a").String(), iat0-10), "1", "not newer"},
	}
	for _, c := range cases {
		w.mailCredential(t, "a", c.body, c.version)
	}
	out, errs, code := w.cliSplit(t, "a", "inbox", "--limit", "10")
	if code != 0 {
		t.Fatalf("inbox: %d %q %q", code, out, errs)
	}
	if raw, _ := credFileOf(t, w, "a"); !bytes.Equal(raw, raw0) {
		t.Fatal("a forged delivery replaced the creds file")
	}
	all := out + errs
	for _, c := range cases {
		if strings.Contains(all, c.body) {
			t.Errorf("%s: the JWT is shown", c.name)
		}
		if !strings.Contains(out, "credential refused: "+c.check) {
			t.Errorf("%s: no refused entry for it in %q", c.name, out)
		}
	}
	if strings.Contains(all, "eyJ") {
		t.Errorf("a JWT is shown: %q", all)
	}
	// reported once per run, except the older one, which counts as already handled
	if n := strings.Count(errs, "mash refused"); n != 4 || strings.Contains(errs, "not issued later") {
		t.Errorf("reports: %q", errs)
	}
	// a later command does not report them again (the cursor passed them) and replaces nothing
	_, errs2, _ := w.cliSplit(t, "a", "inbox")
	if strings.Count(errs2, "mash refused") != 0 {
		t.Errorf("later reports: %q", errs2)
	}
	if raw, _ := credFileOf(t, w, "a"); !bytes.Equal(raw, raw0) {
		t.Fatal("a later command replaced the creds file")
	}
	js, _, _ := w.cliSplit(t, "a", "inbox", "--json", "--limit", "10")
	if strings.Contains(js, "eyJ") || !strings.Contains(js, `"refused":"wrong key"`) {
		t.Fatalf("json: %q", js)
	}
}

func userPubOf(t *testing.T, tok string) string {
	t.Helper()
	uc, err := jwt.DecodeUserClaims(tok)
	if err != nil {
		t.Fatal(err)
	}
	return uc.Subject
}

// The MCP tools never show the body of a delivery either: serve takes it, and the tools list and read mash's entry.
func TestMCPInboxAndReadNeverShowACredentialJWT(t *testing.T) {
	t.Parallel()
	w := newWorld(t, "a")
	s := startServe(t, w.env["a"])
	s.initialize(t)
	_, iat0 := credFileOf(t, w, "a")
	tok := w.e.Reissue(t, w.env["a"]["MASH_CREDS"], tAddr("a").String(), iat0+5)
	w.mailCredential(t, "a", tok, "1")
	eventually(t, testWait, "serve took the credential", func() bool {
		_, iat := credFileOf(t, w, "a")
		return iat == iat0+5
	})
	id := 100
	for _, call := range []struct{ tool, args string }{{"inbox", `{}`}, {"inbox", `{"wide":true}`}, {"read", `{"number":1}`}} {
		// serve reconnects after it swaps the creds file, so a call may land while it is disconnected
		var r map[string]any
		eventually(t, testWait, "serve reconnected", func() bool {
			id++
			r = s.call(t, id, call.tool, call.args)
			return !strings.Contains(resultText(r), "disconnected")
		})
		b, _ := json.Marshal(r)
		if strings.Contains(string(b), "eyJ") || strings.Contains(string(b), tok) {
			t.Errorf("%s: the JWT is shown: %s", call.tool, b)
		}
		if !strings.Contains(resultText(r), "credential") {
			t.Errorf("%s: no credential entry: %q", call.tool, resultText(r))
		}
	}
}

// A delivery followed by more ordinary messages than any scan window held is still taken: the scan reaches every message
// the inbox retains.
func TestInboxTakesACredentialBeneathManyOrdinaryMessages(t *testing.T) {
	w := newWorld(t, "a")
	_, iat0 := credFileOf(t, w, "a")
	w.mailCredential(t, "a", w.e.Reissue(t, w.env["a"]["MASH_CREDS"], tAddr("a").String(), iat0+5), "1")
	nc := w.e.Conn(t, w.e.AdminCreds)
	for range 1100 {
		m := nats.NewMsg(tAddr("a").MailSubject())
		m.Data = []byte("ordinary")
		m.Header.Set("Mash-Kind", "fyi")
		if _, err := nc.RequestMsg(m, testWait); err != nil {
			t.Fatalf("publish: %v", err)
		}
	}
	// Reading this many messages can take longer than the default call timeout on a busy machine (#3092).
	w.env["a"]["MASH_CALL_TIMEOUT"] = "5m"
	out, errs, code := w.cliSplit(t, "a", "inbox", "--limit", "1")
	if code != 0 || !strings.Contains(errs, "mash took a new credential") {
		t.Fatalf("inbox: %d %q %q", code, out, errs)
	}
	if _, iat := credFileOf(t, w, "a"); iat != iat0+5 {
		t.Fatalf("iat %d, want %d", iat, iat0+5)
	}
}

// A failed scan fails the command: the reports collected before it are printed, then the error, and the listing is not
// shown as though nothing waited.
func TestTakeCredentialsFailsWhenTheScanFails(t *testing.T) {
	w := newWorld(t, "a")
	w.mailCredential(t, "a", "not a jwt", "1") // the scan has a message to read
	env := envFrom(w.env["a"])
	cfg, err := config.Load(config.LookupFromFunc(env), env("HOME"))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), testWait)
	defer cancel()
	ep, err := endpoint.OpenClientWith(ctx, cfg, endpoint.ClientOptions{Inbox: true})
	if err != nil {
		t.Fatal(err)
	}
	ep.Close() // the scan has no connection to read through
	var errb bytes.Buffer
	err = (&cliSvc{cfg: cfg, stderr: &errb}).takeCredentials(ctx, ep)
	if err == nil || !strings.HasPrefix(err.Error(), "inbox: ") {
		t.Fatalf("takeCredentials: %v, want an inbox error", err)
	}
	var out bytes.Buffer
	if code := cliframe.Report(&out, &errb, err, false); code != 1 || !strings.HasPrefix(errb.String(), "error: inbox: ") {
		t.Fatalf("report: %d %q", code, errb.String())
	}
}

// A scan that runs out of its own time does not fail the command: one warning goes to stderr, the inbox is listed as
// usual, and the exit code is 0.
func TestInboxWarnsWhenTheCredentialScanRunsOutOfTime(t *testing.T) {
	w := newWorld(t, "a")
	w.mailCredential(t, "a", "not a jwt", "1")
	defer endpoint.SetCredentialScanBudgetForTest(time.Nanosecond)()
	out, errs, code := w.cliSplit(t, "a", "inbox")
	if code != 0 || !strings.Contains(errs, "warning: not all mail was checked for a new credential in time") ||
		strings.Contains(errs, "error:") || !strings.Contains(out, "mash") {
		t.Fatalf("inbox: %d %q %q", code, out, errs)
	}
}

// The scan reads the stream with next_by_subj on the endpoint's own mail subject, so the server skips any sequence
// that holds no message on it. (The inbox stream may not delete messages, so the skip itself cannot be shown here; the
// requests the scan sends can.)
func TestTakeCredentialsAsksForTheMailSubjectOnly(t *testing.T) {
	w := newWorld(t, "a")
	_, iat0 := credFileOf(t, w, "a")
	w.mailCredential(t, "a", w.e.Reissue(t, w.env["a"]["MASH_CREDS"], tAddr("a").String(), iat0+5), "1")
	admin := w.e.Conn(t, w.e.AdminCreds)
	for range 20 {
		m := nats.NewMsg(tAddr("a").MailSubject())
		m.Data = []byte("ordinary")
		m.Header.Set("Mash-Kind", "fyi")
		if _, err := admin.RequestMsg(m, testWait); err != nil {
			t.Fatalf("publish: %v", err)
		}
	}
	env := envFrom(w.env["a"])
	cfg, err := config.Load(config.LookupFromFunc(env), env("HOME"))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), testWait)
	defer cancel()
	ep, err := endpoint.OpenClientWith(ctx, cfg, endpoint.ClientOptions{Inbox: true})
	if err != nil {
		t.Fatal(err)
	}
	defer ep.Close()
	var gets, plain atomic.Int64
	for _, subj := range []string{"$JS.API.DIRECT.GET.>", "$JS.API.STREAM.MSG.GET.>"} {
		sub, err := admin.Subscribe(subj, func(m *nats.Msg) {
			gets.Add(1)
			var req struct {
				Seq     uint64 `json:"seq"`
				NextFor string `json:"next_by_subj"`
			}
			if json.Unmarshal(m.Data, &req) != nil || req.NextFor != tAddr("a").MailSubject() || req.Seq == 0 {
				plain.Add(1)
			}
		})
		if err != nil {
			t.Fatal(err)
		}
		defer sub.Unsubscribe()
	}
	if err := admin.Flush(); err != nil {
		t.Fatal(err)
	}
	reports, err := ep.TakeCredentials(ctx)
	if err != nil || len(reports) != 1 || !strings.Contains(reports[0], "mash took a new credential") {
		t.Fatalf("TakeCredentials: %v %q", err, reports)
	}
	eventually(t, testWait, "a get is observed", func() bool { return gets.Load() > 0 })
	time.Sleep(300 * time.Millisecond) // any further get arrives
	if gets.Load() == 0 || plain.Load() != 0 {
		t.Fatalf("%d gets, %d of them without next_by_subj on the mail subject", gets.Load(), plain.Load())
	}
}
