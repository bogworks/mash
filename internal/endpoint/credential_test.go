package endpoint

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nats-io/jwt/v2"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/nats-io/nkeys"

	"github.com/bogworks/mash/internal/credswap"
	"github.com/bogworks/mash/internal/natsauth"
	"github.com/bogworks/mash/internal/sap"
	"github.com/bogworks/mash/internal/store"
)

func credMust[T any](t *testing.T) func(T, error) T {
	return func(v T, err error) T {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
}

// credIssue is a user JWT signed by signer, issued at iat: Encode stamps the current time, so the claim is set after.
func credIssue(t *testing.T, signer nkeys.KeyPair, acctPub, userPub, name string, iat int64) string {
	t.Helper()
	return credIssueExp(t, signer, acctPub, userPub, name, iat, 0)
}

// credIssueExp is credIssue with an expiry (unix seconds; 0 is none).
func credIssueExp(t *testing.T, signer nkeys.KeyPair, acctPub, userPub, name string, iat, exp int64) string {
	t.Helper()
	uc := jwt.NewUserClaims(userPub)
	uc.Name = name
	uc.IssuerAccount = acctPub
	tok := credMust[string](t)(uc.Encode(signer))
	parts := strings.Split(tok, ".")
	var claims map[string]any
	if err := json.Unmarshal(credMust[[]byte](t)(base64.RawURLEncoding.DecodeString(parts[1])), &claims); err != nil {
		t.Fatal(err)
	}
	claims["iat"] = iat
	if exp != 0 {
		claims["exp"] = exp
	}
	payload := credMust[[]byte](t)(json.Marshal(claims))
	input := parts[0] + "." + base64.RawURLEncoding.EncodeToString(payload)
	return input + "." + base64.RawURLEncoding.EncodeToString(credMust[[]byte](t)(signer.Sign([]byte(input))))
}

type credWorld struct {
	addr         sap.Address
	acct, signer nkeys.KeyPair
	userPub      string
	path         string
	before       []byte
}

func newCredWorld(t *testing.T) *credWorld {
	t.Helper()
	w := &credWorld{addr: taddr("a")}
	w.acct = credMust[nkeys.KeyPair](t)(nkeys.CreateAccount())
	w.signer = credMust[nkeys.KeyPair](t)(nkeys.CreateAccount())
	user := credMust[nkeys.KeyPair](t)(nkeys.CreateUser())
	w.userPub = credMust[string](t)(user.PublicKey())
	seed := credMust[[]byte](t)(user.Seed())
	old := credIssue(t, w.signer, credMust[string](t)(w.acct.PublicKey()), w.userPub, w.addr.String(), 1000)
	w.before = credMust[[]byte](t)(jwt.FormatUserConfig(old, seed))
	w.path = filepath.Join(t.TempDir(), "a.creds")
	if err := os.WriteFile(w.path, w.before, 0o600); err != nil {
		t.Fatal(err)
	}
	return w
}

func (w *credWorld) jwt(t *testing.T, name string, iat int64) string {
	return credIssue(t, w.signer, credMust[string](t)(w.acct.PublicKey()), w.userPub, name, iat)
}

func credHdr(version string) nats.Header {
	h := nats.Header{}
	h.Set(KindHeader, "fyi")
	if version != "" {
		h.Set(CredentialHeader, version)
	}
	return h
}

func (w *credWorld) unchanged(t *testing.T) {
	t.Helper()
	if now := credMust[[]byte](t)(os.ReadFile(w.path)); !bytes.Equal(now, w.before) {
		t.Fatal("the creds file was replaced")
	}
}

func TestTakeCredentialGoodDeliverySwapsAndReports(t *testing.T) {
	w := newCredWorld(t)
	tok := w.jwt(t, w.addr.String(), 2000)
	taken, report, err := TakeCredential(w.path, w.addr, credHdr(CredentialVersion), []byte(tok))
	if !taken || err != nil {
		t.Fatalf("taken=%v err=%v report=%q", taken, err, report)
	}
	want := "mash took a new credential for this endpoint (issued " + time.Unix(2000, 0).UTC().Format(time.RFC3339) + ")"
	if report != want {
		t.Fatalf("report %q, want %q", report, want)
	}
	got := credMust[[]byte](t)(os.ReadFile(w.path))
	if jt := credMust[string](t)(nkeys.ParseDecoratedJWT(got)); jt != tok {
		t.Fatal("the creds file does not hold the delivered JWT")
	}
	if err := natsauth.CheckCreds(w.path, got); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(report, tok) {
		t.Fatal("the report holds the JWT")
	}
}

func TestTakeCredentialRefusalsReportAndReplaceNothing(t *testing.T) {
	w := newCredWorld(t)
	acctPub := credMust[string](t)(w.acct.PublicKey())
	otherUser := credMust[string](t)(credMust[nkeys.KeyPair](t)(nkeys.CreateUser()).PublicKey())
	otherAcct := credMust[nkeys.KeyPair](t)(nkeys.CreateAccount())
	otherAcctPub := credMust[string](t)(otherAcct.PublicKey())
	seed := credMust[[]byte](t)(credMust[nkeys.KeyPair](t)(nkeys.CreateUser()).Seed())
	cases := map[string]struct {
		body    string
		mention string
	}{
		"another key":     {credIssue(t, w.signer, acctPub, otherUser, w.addr.String(), 2000), "different key"},
		"older":           {w.jwt(t, w.addr.String(), 999), "not issued later"},
		"another account": {credIssue(t, otherAcct, otherAcctPub, w.userPub, w.addr.String(), 2000), "different account"},
		"another name":    {w.jwt(t, "o.dev.zed", 2000), "not named for this endpoint"},
		"not a JWT":       {"hello", "not a user JWT"},
		"a seed":          {string(seed), "seed"},
		"too large":       {strings.Repeat("eyJ", 8<<10), "too large"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			taken, report, err := TakeCredential(w.path, w.addr, credHdr(CredentialVersion), []byte(c.body))
			if taken || err == nil {
				t.Fatalf("taken=%v err=%v", taken, err)
			}
			if !strings.HasPrefix(report, "mash refused a credential delivery: ") || !strings.HasSuffix(report, "; nothing was replaced") || !strings.Contains(report, c.mention) {
				t.Fatalf("report %q", report)
			}
			if strings.Contains(report, c.body) || strings.Contains(report, string(seed)) {
				t.Fatal("the report holds the body")
			}
			w.unchanged(t)
		})
	}
}

func TestTakeCredentialNoHeaderIsNotADelivery(t *testing.T) {
	w := newCredWorld(t)
	tok := w.jwt(t, w.addr.String(), 2000)
	taken, report, err := TakeCredential(w.path, w.addr, credHdr(""), []byte(tok))
	if taken || report != "" || err != nil {
		t.Fatalf("taken=%v report=%q err=%v", taken, report, err)
	}
	w.unchanged(t)
}

func TestTakeCredentialUnknownVersionIsRefused(t *testing.T) {
	w := newCredWorld(t)
	tok := w.jwt(t, w.addr.String(), 2000)
	for _, v := range []string{"2", "", "1 ", "x\x00y"} {
		h := nats.Header{}
		h.Set(CredentialHeader, v)
		taken, report, err := TakeCredential(w.path, w.addr, h, []byte(tok))
		if taken || err == nil || !strings.Contains(report, "a credential delivery of version ") || !strings.Contains(report, "which this mash does not read") || !strings.HasSuffix(report, "nothing was replaced") {
			t.Fatalf("version %q: taken=%v err=%v report=%q", v, taken, err, report)
		}
		if strings.Contains(report, tok) {
			t.Fatal("the report holds the JWT")
		}
		w.unchanged(t)
	}
}

// credEnv is a serving endpoint of the fixture whose credential reports are collected.
type credEnv struct {
	ep      *Endpoint
	ev      *events
	mu      sync.Mutex
	reports []string
}

func (c *credEnv) note(msg string) {
	c.mu.Lock()
	c.reports = append(c.reports, msg)
	c.mu.Unlock()
}

func (c *credEnv) waitReports(t *testing.T, n int) []string {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		c.mu.Lock()
		got := append([]string(nil), c.reports...)
		c.mu.Unlock()
		if len(got) >= n {
			return got
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("wanted %d credential reports", n)
	return nil
}

func (f *fixture) runWithCredReports(t *testing.T, name string) *credEnv {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	ep, err := Open(ctx, f.cfg(name))
	if err != nil {
		t.Fatal(err)
	}
	c := &credEnv{ep: ep, ev: &events{}}
	ep.ReportCredentials(c.note)
	done := make(chan struct{})
	go func() { _ = ep.Run(ctx, c.ev.deliver); close(done) }()
	t.Cleanup(func() { cancel(); <-done; ep.Close() })
	return c
}

// mailCredential publishes a credential delivery to a's inbox as an unsigned message: the receiver must not need the
// sender's trust label.
func (f *fixture) mailCredential(t *testing.T, to, body string) {
	t.Helper()
	m := nats.NewMsg(taddr(to).MailSubject())
	m.Data = []byte(body)
	m.Header.Set(CredentialHeader, CredentialVersion)
	m.Header.Set(KindHeader, "fyi")
	if _, err := f.e.Conn(t, f.e.AdminCreds).RequestMsg(m, 15*time.Second); err != nil {
		t.Fatalf("publish: %v", err)
	}
}

func credIat(t *testing.T, path string) int64 {
	t.Helper()
	tok := credMust[string](t)(nkeys.ParseDecoratedJWT(credMust[[]byte](t)(os.ReadFile(path))))
	return credMust[*jwt.UserClaims](t)(jwt.DecodeUserClaims(tok)).IssuedAt
}

func TestServeTakesACredentialAndReconnectsWithIt(t *testing.T) {
	f := newFixture(t, "a", "b")
	a := f.runWithCredReports(t, "a")
	b := f.runWithCredReports(t, "b")
	oldCreds := credMust[[]byte](t)(os.ReadFile(f.creds["a"]))
	oldIat := credIat(t, f.creds["a"])
	newIat := oldIat + 5
	tok := f.e.Reissue(t, f.creds["a"], tdot("a"), newIat)
	before := a.ep.Conn().Stats().Reconnects

	f.mailCredential(t, "a", tok)

	reports := a.waitReports(t, 1)
	if want := "mash took a new credential for this endpoint (issued " + time.Unix(newIat, 0).UTC().Format(time.RFC3339) + ")"; reports[0] != want {
		t.Fatalf("report %q, want %q", reports[0], want)
	}
	if got := credIat(t, f.creds["a"]); got != newIat {
		t.Fatalf("the creds file has iat %d, want %d", got, newIat)
	}
	if now := credMust[[]byte](t)(os.ReadFile(f.creds["a"])); !bytes.Contains(now, []byte(tok)) || bytes.Equal(now, oldCreds) {
		t.Fatal("the creds file does not hold the delivered JWT")
	}
	deadline := time.Now().Add(30 * time.Second)
	for a.ep.Conn().Stats().Reconnects <= before || !a.ep.Conn().IsConnected() {
		if time.Now().After(deadline) {
			t.Fatal("the connection did not reconnect after the swap")
		}
		time.Sleep(50 * time.Millisecond)
	}
	if line, ok := a.ep.LastCredentialLine(); !ok || line != reports[0] {
		t.Fatalf("last credential line %q %v", line, ok)
	}

	// The old credential is refused from here on (the order of ADR 0218): revoke the key one second before the new
	// credential's iat. The live connection holds the new one, so it stays; a connect with the old one fails.
	f.e.RevokeAt(t, f.users["a"], time.Unix(newIat-1, 0))
	reconnects := a.ep.Conn().Stats().Reconnects
	time.Sleep(2 * time.Second)
	if !a.ep.Conn().IsConnected() || a.ep.Conn().Stats().Reconnects != reconnects {
		t.Fatal("the connection signed in with the new credential was dropped by the revocation")
	}
	oldFile := filepath.Join(t.TempDir(), "old.creds")
	if err := os.WriteFile(oldFile, oldCreds, 0o600); err != nil {
		t.Fatal(err)
	}
	if nc, err := nats.Connect(f.e.URL, natsauth.UserCredentials(oldFile), nats.Timeout(5*time.Second)); err == nil {
		nc.Close()
		t.Fatal("the old credential still signs in after the revocation")
	}

	// Same key: mail signatures still verify at the receiver, and the session was shown no credential mail.
	seq, err := a.ep.Send(context.Background(), tdot("b"), "after the swap", 0)
	if err != nil {
		t.Fatal(err)
	}
	got := b.ev.waitFor(t, 1, 20*time.Second)
	if !strings.Contains(got[0], "from "+tdot("a")+" [verified]") || !strings.Contains(got[0], "after the swap") {
		t.Fatalf("event: %s (seq %d)", got[0], seq)
	}
	for _, e := range a.ev.all() {
		if strings.Contains(e, tok) || strings.Contains(e, "eyJ") {
			t.Fatalf("the session was shown the credential: %s", e)
		}
	}
	a.ep.noneUnacked(t)
}

func TestServeRefusesForgedDeliveriesAndReplacesNothing(t *testing.T) {
	f := newFixture(t, "a")
	a := f.runWithCredReports(t, "a")
	before := credMust[[]byte](t)(os.ReadFile(f.creds["a"]))
	oldIat := credIat(t, f.creds["a"])
	reconnects := a.ep.Conn().Stats().Reconnects

	otherAcct := credMust[nkeys.KeyPair](t)(nkeys.CreateAccount())
	otherAcctPub := credMust[string](t)(otherAcct.PublicKey())
	otherUser := credMust[string](t)(credMust[nkeys.KeyPair](t)(nkeys.CreateUser()).PublicKey())
	forged := []string{
		// another key, signed by the account's signing key
		credIssue(t, f.e.SigningKey(t), f.e.Account, otherUser, tdot("a"), oldIat+5),
		// an older iat
		f.e.Reissue(t, f.creds["a"], tdot("a"), oldIat-1),
		// another account
		credIssue(t, otherAcct, otherAcctPub, f.users["a"], tdot("a"), oldIat+5),
	}
	for _, tok := range forged {
		f.mailCredential(t, "a", tok)
	}
	reports := a.waitReports(t, len(forged))
	for _, r := range reports {
		if !strings.HasPrefix(r, "mash refused a credential delivery: ") || !strings.HasSuffix(r, "; nothing was replaced") {
			t.Fatalf("report %q", r)
		}
	}
	time.Sleep(500 * time.Millisecond)
	if now := credMust[[]byte](t)(os.ReadFile(f.creds["a"])); !bytes.Equal(now, before) {
		t.Fatal("a forged delivery replaced the creds file")
	}
	if got := a.ep.Conn().Stats().Reconnects; got != reconnects {
		t.Fatalf("reconnected after a refused delivery: %d -> %d", reconnects, got)
	}
	if len(a.reports) != len(forged) {
		t.Fatalf("%d reports for %d deliveries: a refused delivery came back", len(a.reports), len(forged))
	}
	a.ep.noneUnacked(t)
}

// noneUnacked checks that the inbox consumer holds nothing pending or unacked: every delivery was acknowledged. The
// stream keeps acked mail for its age, so the inbox listing cannot show this.
func (e *Endpoint) noneUnacked(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		cons, err := e.js.Consumer(context.Background(), e.ident.InboxStream(), store.Consumer)
		if err != nil {
			t.Fatal(err)
		}
		ci, err := cons.Info(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if ci.NumAckPending == 0 && ci.NumPending == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("consumer holds %d unacked and %d pending", ci.NumAckPending, ci.NumPending)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func TestTakeCredentialAlreadyInstalledIsTaken(t *testing.T) {
	w := newCredWorld(t)
	tok := w.jwt(t, w.addr.String(), 2000)
	if taken, _, err := TakeCredential(w.path, w.addr, credHdr(CredentialVersion), []byte(tok)); !taken || err != nil {
		t.Fatalf("first delivery: taken=%v err=%v", taken, err)
	}
	installed := credMust[[]byte](t)(os.ReadFile(w.path))
	// The same JWT again, with trailing whitespace: it is installed, so it is taken, and the file is not touched.
	taken, report, err := TakeCredential(w.path, w.addr, credHdr(CredentialVersion), []byte(tok+"\n"))
	if !taken || err != nil {
		t.Fatalf("taken=%v err=%v report=%q", taken, err, report)
	}
	if !strings.Contains(report, "already in the creds file") || strings.Contains(report, tok) {
		t.Fatalf("report %q", report)
	}
	if now := credMust[[]byte](t)(os.ReadFile(w.path)); !bytes.Equal(now, installed) {
		t.Fatal("the creds file changed")
	}
	// A different JWT of the same iat is still refused as not newer.
	other := w.jwt(t, w.addr.String(), 2000)
	if other != tok {
		if taken, _, err := TakeCredential(w.path, w.addr, credHdr(CredentialVersion), []byte(other)); taken || err == nil {
			t.Fatalf("a different JWT of the same iat: taken=%v err=%v", taken, err)
		}
	}
}

// A credential the creds file holds is taken again after it has expired: it is the installed one, not a refusal. A
// different expired credential is still refused.
func TestTakeCredentialInstalledButExpiredIsTaken(t *testing.T) {
	w := newCredWorld(t)
	acct := credMust[string](t)(w.acct.PublicKey())
	expired := credIssueExp(t, w.signer, acct, w.userPub, w.addr.String(), 2000, 3000) // expired long ago
	kp := credMust[nkeys.KeyPair](t)(nkeys.ParseDecoratedUserNKey(w.before))
	seed := credMust[[]byte](t)(kp.Seed())
	installed := credMust[[]byte](t)(jwt.FormatUserConfig(expired, seed))
	if err := os.WriteFile(w.path, installed, 0o600); err != nil {
		t.Fatal(err)
	}
	taken, report, err := TakeCredential(w.path, w.addr, credHdr(CredentialVersion), []byte(expired))
	if !taken || err != nil || !strings.Contains(report, "already in the creds file") || strings.Contains(report, expired) {
		t.Fatalf("taken=%v err=%v report=%q", taken, err, report)
	}
	if now := credMust[[]byte](t)(os.ReadFile(w.path)); !bytes.Equal(now, installed) {
		t.Fatal("the creds file changed")
	}
	if c := CredentialEntry(w.path, w.addr, credHdr(CredentialVersion), []byte(expired)); !c.Taken || c.Refused != "" {
		t.Fatalf("the view shows %+v, want taken", c)
	}
	// Another expired credential is not the installed one: refused.
	other := credIssueExp(t, w.signer, acct, w.userPub, w.addr.String(), 2500, 3000)
	if taken, _, err := TakeCredential(w.path, w.addr, credHdr(CredentialVersion), []byte(other)); taken || !errors.Is(err, credswap.ErrNotValidNow) {
		t.Fatalf("another expired credential: taken=%v err=%v", taken, err)
	}
	// A wrong version is still refused first.
	if taken, _, err := TakeCredential(w.path, w.addr, credHdr("9"), []byte(expired)); taken || err == nil {
		t.Fatalf("wrong version: taken=%v err=%v", taken, err)
	}
}

// lostMsg is a jetstream.Msg that counts the acknowledgments it gets.
type lostMsg struct {
	jetstream.Msg
	hdr             nats.Header
	data            []byte
	naks, acks, dak int
}

func (m *lostMsg) Headers() nats.Header            { return m.hdr }
func (m *lostMsg) Data() []byte                    { return m.data }
func (m *lostMsg) Nak() error                      { m.naks++; return nil }
func (m *lostMsg) Ack() error                      { m.acks++; return nil }
func (m *lostMsg) DoubleAck(context.Context) error { m.dak++; return nil }

func TestHandleCredentialLeaseLostAfterSwapNaksAndDoesNotReconnect(t *testing.T) {
	w := newCredWorld(t)
	tok := w.jwt(t, w.addr.String(), 2000)
	e := &Endpoint{ident: w.addr, log: log.New(io.Discard, "", 0)} // nc is nil: a reconnect would panic
	e.cfg.Creds = w.path
	notified := 0
	e.ReportCredentials(func(string) { notified++ })
	setVar(t, &afterTakeCredential, func() { e.leaseGone.Store(true) })
	m := &lostMsg{hdr: credHdr(CredentialVersion), data: []byte(tok)}
	e.handleCredential(m)
	if m.naks != 1 || m.acks != 0 || m.dak != 0 {
		t.Fatalf("naks=%d acks=%d double-acks=%d, want one nak and no ack", m.naks, m.acks, m.dak)
	}
	if notified != 0 {
		t.Fatalf("the session was notified %d times by a delivery that is redelivered", notified)
	}
	// The file was swapped before the loss; the redelivery finds it installed.
	taken, _, err := TakeCredential(w.path, w.addr, m.hdr, m.data)
	if !taken || err != nil {
		t.Fatalf("redelivery: taken=%v err=%v", taken, err)
	}
}

func TestPermanentRefusal(t *testing.T) {
	permanent := []error{
		credswap.ErrSeedDelivered, credswap.ErrTooLarge, credswap.ErrNotJWT, credswap.ErrBadSignature,
		credswap.ErrBearerToken, credswap.ErrWrongSigner, credswap.ErrNotValidNow, credswap.ErrIssuedInFuture,
		credswap.ErrWrongAccount, credswap.ErrWrongName, credswap.ErrWrongKey, credswap.ErrNotNewer,
		&unreadVersionError{shown: "9"},
		fmt.Errorf("credswap: %w: wrapped", credswap.ErrWrongName),
	}
	transient := []error{
		credswap.ErrLockTimeout, credswap.ErrChanged, credswap.ErrCurrentCreds,
		fmt.Errorf("credswap: %w", os.ErrPermission), errors.New("write failed"),
		fmt.Errorf("credswap: %w: wrapped", credswap.ErrLockTimeout),
	}
	for _, err := range permanent {
		if !permanentRefusal(err) {
			t.Errorf("%v: classified transient, want permanent", err)
		}
	}
	for _, err := range transient {
		if permanentRefusal(err) {
			t.Errorf("%v: classified permanent, want transient", err)
		}
	}
	// What TakeCredential itself refuses.
	w := newCredWorld(t)
	if _, _, err := TakeCredential(w.path, w.addr, credHdr("99"), nil); !permanentRefusal(err) {
		t.Errorf("unknown version: %v is not permanent", err)
	}
	big := make([]byte, maxCredentialBody+1)
	if _, _, err := TakeCredential(w.path, w.addr, credHdr(CredentialVersion), big); !permanentRefusal(err) {
		t.Errorf("too large: %v is not permanent", err)
	}
}

// delayMsg is a fake message that records NakWithDelay as well.
type delayMsg struct {
	lostMsg
	delayed []time.Duration
}

func (m *delayMsg) NakWithDelay(d time.Duration) error { m.delayed = append(m.delayed, d); return nil }

func TestHandleCredentialTransientFailureNaksWithDelayAndStaysQuiet(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads an unreadable file")
	}
	w := newCredWorld(t)
	tok := w.jwt(t, w.addr.String(), 2000)
	e := &Endpoint{ident: w.addr, log: log.New(io.Discard, "", 0)} // nc is nil: a reconnect would panic
	e.cfg.Creds = w.path
	notified := 0
	e.ReportCredentials(func(string) { notified++ })
	setVar(t, &credentialRetryDelay, 7*time.Millisecond)
	if err := os.Chmod(w.path, 0); err != nil {
		t.Fatal(err)
	}
	m := &delayMsg{lostMsg: lostMsg{hdr: credHdr(CredentialVersion), data: []byte(tok)}}
	e.handleCredential(m)
	if len(m.delayed) != 1 || m.delayed[0] != 7*time.Millisecond || m.naks != 0 || m.acks != 0 || m.dak != 0 {
		t.Fatalf("delayed=%v naks=%d acks=%d double-acks=%d, want one delayed nak and no ack", m.delayed, m.naks, m.acks, m.dak)
	}
	if notified != 0 {
		t.Fatalf("the session was notified %d times of a transient failure", notified)
	}
	if _, ok := e.LastCredentialLine(); ok {
		t.Fatal("a transient failure was recorded as a handled delivery")
	}
	// Once the file is readable again the redelivery installs the credential.
	if err := os.Chmod(w.path, 0o600); err != nil {
		t.Fatal(err)
	}
	if taken, _, err := TakeCredential(w.path, w.addr, m.hdr, m.data); !taken || err != nil {
		t.Fatalf("redelivery: taken=%v err=%v", taken, err)
	}
}

func TestHandleCredentialPermanentRefusalAcksAndNotifiesOnce(t *testing.T) {
	w := newCredWorld(t)
	tok := w.jwt(t, "thebog.other.name", 2000) // named for another endpoint
	e := &Endpoint{ident: w.addr, log: log.New(io.Discard, "", 0)}
	e.cfg.Creds = w.path
	var got []string
	e.ReportCredentials(func(s string) { got = append(got, s) })
	m := &delayMsg{lostMsg: lostMsg{hdr: credHdr(CredentialVersion), data: []byte(tok)}}
	e.handleCredential(m)
	if m.dak != 1 || m.naks != 0 || len(m.delayed) != 0 {
		t.Fatalf("naks=%d delayed=%v double-acks=%d, want one ack", m.naks, m.delayed, m.dak)
	}
	if len(got) != 1 || !strings.Contains(got[0], "refused") {
		t.Fatalf("notices = %q, want one refusal", got)
	}
}

// Every credswap sentinel has a name of its own for the views, and a wrapped one is named as it is; only an error credswap
// does not know is "not readable".
func TestCheckNameNamesEveryCredswapSentinel(t *testing.T) {
	for _, c := range []struct {
		err  error
		want string
	}{
		{credswap.ErrSeedDelivered, "holds a seed"},
		{credswap.ErrTooLarge, "too large"},
		{credswap.ErrNotJWT, "not a JWT"},
		{credswap.ErrBadSignature, "bad signature"},
		{credswap.ErrWrongSigner, "wrong signer"},
		{credswap.ErrNotValidNow, "expired or not yet valid"},
		{credswap.ErrIssuedInFuture, "issued in the future"},
		{credswap.ErrLockTimeout, "creds file locked"},
		{credswap.ErrWrongAccount, "wrong account"},
		{credswap.ErrWrongName, "wrong name"},
		{credswap.ErrWrongKey, "wrong key"},
		{credswap.ErrBearerToken, "bearer token"},
		{credswap.ErrNotNewer, "not newer"},
		{credswap.ErrCurrentCreds, "current creds unreadable"},
		{credswap.ErrChanged, "creds file changed"},
	} {
		if got := checkName(fmt.Errorf("wrapped: %w", c.err)); got != c.want || got == "not readable" {
			t.Errorf("%v: named %q, want %q", c.err, got, c.want)
		}
	}
	if got := checkName(errors.New("other")); got != "not readable" {
		t.Errorf("an unknown error is named %q", got)
	}
}
