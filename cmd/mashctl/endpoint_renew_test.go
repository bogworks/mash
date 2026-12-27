package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/nats-io/jwt/v2"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/nats-io/nkeys"

	"github.com/bogworks/mash/internal/admin"
	"github.com/bogworks/mash/internal/apply"
	"github.com/bogworks/mash/internal/config"
	"github.com/bogworks/mash/internal/ctlkeys"
	"github.com/bogworks/mash/internal/enroll"
	"github.com/bogworks/mash/internal/sap"
	"github.com/bogworks/mash/internal/store"
	"github.com/bogworks/mash/internal/testenv"
)

// renewFake holds what the fakes of renew saw. The seams are the system-account reads (connections, the account's
// revocations) and the revocation write; the signing, the issue record and the mail go through the real server.
type renewFake struct {
	mu      sync.Mutex
	revokes []map[string]time.Time
	reads   int
	conns   func(read int) []apply.ConnzConn
	revoked map[string]time.Time // what keyRevokedAt reports, by key
	lagging map[string]bool      // keys one server's copy does not revoke yet
}

func (f *renewFake) revokeCalls() []map[string]time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]map[string]time.Time(nil), f.revokes...)
}

// fakeRenew replaces the probe, the revocation write and the account's revocation read. conns says what is connected
// on the (one) server at read number n, counted from 1.
func fakeRenew(t *testing.T, conns func(read int) []apply.ConnzConn) *renewFake {
	t.Helper()
	f := &renewFake{conns: conns, revoked: map[string]time.Time{}, lagging: map[string]bool{}}
	prevProbe, prevAt, prevGet, prevPoll := renewOpenProbe, revokeUsersAt, keyRevokedAt, renewPoll
	renewPoll = 5 * time.Millisecond
	renewOpenProbe = func(config.Config, func(string) string) (connProbe, func(), error) {
		return func(context.Context) (connScan, error) {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.reads++
			return connScan{Conns: []apply.ConnzServer{{Name: "s1", Conns: f.conns(f.reads)}}}, nil
		}, func() {}, nil
	}
	revokeUsersAt = func(_ context.Context, _ config.Config, _ func(string) string, _ int, at map[string]time.Time, _ io.Writer, _ func(context.Context) error) (int, error) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.revokes = append(f.revokes, at)
		for k, v := range at {
			if old, ok := f.revoked[k]; !ok || v.After(old) { // as the real one: a time is never lowered
				f.revoked[k] = v
			}
			delete(f.lagging, k)
		}
		return 1, nil
	}
	keyRevokedAt = func(_ context.Context, _ config.Config, _ func(string) string, _ int, pub string, _ revRead) (apply.KeyRevocationTimes, error) {
		f.mu.Lock()
		defer f.mu.Unlock()
		at, ok := f.revoked[pub]
		if !ok {
			return apply.KeyRevocationTimes{}, nil
		}
		if f.lagging[pub] {
			return apply.KeyRevocationTimes{Latest: at, Any: true, Own: true}, nil
		}
		return revokedEverywhereAt(at)
	}
	t.Cleanup(func() {
		renewOpenProbe, revokeUsersAt, keyRevokedAt, renewPoll = prevProbe, prevAt, prevGet, prevPoll
	})
	return f
}

// inboxMessages is every message in the inbox stream of a, as the stream holds it.
func (h *fleetEnv) inboxMessages(a sap.Address) []*jetstream.RawStreamMsg {
	h.t.Helper()
	js, err := jetstream.New(h.e.Conn(h.t, h.e.AdminCreds))
	if err != nil {
		h.t.Fatal(err)
	}
	ctx := context.Background()
	s, err := js.Stream(ctx, a.InboxStream())
	if errors.Is(err, jetstream.ErrStreamNotFound) {
		return nil
	}
	if err != nil {
		h.t.Fatal(err)
	}
	info, err := s.Info(ctx)
	if err != nil {
		h.t.Fatal(err)
	}
	var out []*jetstream.RawStreamMsg
	for seq := info.State.FirstSeq; info.State.Msgs > 0 && seq <= info.State.LastSeq; seq++ {
		if m, err := s.GetMsg(ctx, seq); err == nil {
			out = append(out, m)
		}
	}
	return out
}

func userOf(t *testing.T, h *fleetEnv, a sap.Address) string {
	t.Helper()
	rec, ok := h.record(a)
	if !ok {
		t.Fatalf("no record for %s", a)
	}
	return rec.User
}

// connOf is the connection a server shows for an endpoint using the credential uc.
func connOf(uc *jwt.UserClaims) apply.ConnzConn {
	return apply.ConnzConn{Key: uc.Subject, IssuerKey: uc.Issuer, IssuedAt: uc.IssuedAt}
}

// theMessage decodes the one credential mail in the inbox of a.
func (h *fleetEnv) theMessage(a sap.Address) (*jetstream.RawStreamMsg, *jwt.UserClaims) {
	h.t.Helper()
	msgs := h.inboxMessages(a)
	if len(msgs) != 1 {
		h.t.Fatalf("inbox holds %d messages, want 1", len(msgs))
	}
	uc, err := jwt.DecodeUserClaims(string(msgs[0].Data))
	if err != nil {
		h.t.Fatalf("body is not a user JWT: %v", err)
	}
	return msgs[0], uc
}

func TestEndpointRenewHappyPath(t *testing.T) {
	h := newFleetEnv(t)
	a := ad("bob")
	h.seed(a)
	pub := userOf(t, h, a)
	// the endpoint connects with the new credential as soon as the verb has sent it: it is in the inbox by read 1
	f := fakeRenew(t, func(int) []apply.ConnzConn {
		msgs := h.inboxMessages(a)
		if len(msgs) == 0 {
			return nil
		}
		uc, err := jwt.DecodeUserClaims(string(msgs[len(msgs)-1].Data))
		if err != nil {
			t.Error(err)
			return nil
		}
		return []apply.ConnzConn{connOf(uc)}
	})
	out, errb, code := h.run("endpoint", "renew", a.String(), "--json")
	if code != 0 || errb != "" {
		t.Fatalf("renew: %d %q %q", code, out, errb)
	}
	msg, uc := h.theMessage(a)
	if uc.Subject != pub || uc.Name != a.String() || uc.Issuer != h.accountPub() {
		t.Errorf("claims: subject %s name %s issuer %s", uc.Subject, uc.Name, uc.Issuer)
	}
	if got := msg.Header.Get("Mash-Credential"); got != "1" {
		t.Errorf("Mash-Credential %q", got)
	}
	if got := msg.Header.Get("Mash-Kind"); got != "fyi" {
		t.Errorf("Mash-Kind %q", got)
	}
	if msg.Header.Get("Agent-Sender") != "" {
		t.Errorf("the mail names a sender: %v", msg.Header)
	}
	if strings.ContainsAny(string(msg.Data), " \n\"{") {
		t.Errorf("the body is not the JWT alone: %q", msg.Data)
	}
	// the issue record holds the new credential, marked as a renewal
	rec, found, err := h.adminOf().IssuedByKey(context.Background(), pub)
	if err != nil || !found || rec.IssuedAt != time.Unix(uc.IssuedAt, 0).UTC().Format(time.RFC3339) || len(rec.Tags) != 1 || rec.Tags[0] != renewTag {
		t.Errorf("record %+v %v %v", rec, found, err)
	}
	// the record was written before the mail was sent: both times are the server's
	js, err := jetstream.New(h.e.Conn(t, h.e.AdminCreds))
	if err != nil {
		t.Fatal(err)
	}
	kv, err := testenv.Signed(context.Background(), js, store.IssuedBucket)
	if err != nil {
		t.Fatal(err)
	}
	if e, err := kv.Get(context.Background(), pub); err != nil || e.Created().After(msg.Time) {
		t.Errorf("the record was not written before the mail: %v", err)
	}
	// revoked once, one second before the new iat
	calls := f.revokeCalls()
	if len(calls) != 1 || len(calls[0]) != 1 || !calls[0][pub].Equal(time.Unix(uc.IssuedAt-1, 0)) {
		t.Fatalf("revocations %v, want %s at %d", calls, pub, uc.IssuedAt-1)
	}
	var j map[string]any
	if json.Unmarshal([]byte(out), &j) != nil || !sameKeys(j, []string{"address", "key", "iat", "signed", "delivered", "proved", "revoked_at", "dry_run"}) {
		t.Fatalf("json %q", out)
	}
	if j["address"] != a.String() || j["key"] != pub || j["iat"] != float64(uc.IssuedAt) || j["signed"] != true || j["delivered"] != true || j["proved"] != true || j["revoked_at"] == nil {
		t.Errorf("json %v", j)
	}
	noSecrets(t, out, errb)
	// the text form
	h2out, _, code := h.run("endpoint", "renew", a.String(), "--again")
	if code != 0 || !strings.HasPrefix(h2out, "Renewed "+a.String()) {
		t.Errorf("text: %d %q", code, h2out)
	}
}

// The local lock is held while the credential is signed and sent, not while the verb waits for proof: the endpoint
// takes the same lock to swap its creds file, and a solo developer's endpoint shares the config directory.
func TestEndpointRenewLockNotHeldDuringProofWait(t *testing.T) {
	h := newFleetEnv(t)
	a := ad("bob")
	h.seed(a) // the creds file is in the config dir, as in a solo setup
	lockPath := h.creds(a) + ".lock"
	probed := 0
	fakeRenew(t, func(int) []apply.ConnzConn {
		probed++
		fd, err := syscall.Open(lockPath, syscall.O_RDWR|syscall.O_CREAT, 0o600)
		if err != nil {
			t.Errorf("open lock: %v", err)
			return nil
		}
		defer syscall.Close(fd)
		if err := syscall.Flock(fd, syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
			t.Errorf("the lock %s is held during the proof wait: %v", lockPath, err)
			return nil
		}
		syscall.Flock(fd, syscall.LOCK_UN)
		msgs := h.inboxMessages(a)
		if len(msgs) == 0 {
			return nil
		}
		uc, err := jwt.DecodeUserClaims(string(msgs[len(msgs)-1].Data))
		if err != nil {
			t.Error(err)
			return nil
		}
		return []apply.ConnzConn{connOf(uc)}
	})
	if out, errb, code := h.run("endpoint", "renew", a.String()); code != 0 {
		t.Fatalf("renew: %d %q %q", code, out, errb)
	}
	if probed == 0 {
		t.Fatal("the probe never ran")
	}
}

// renew is a standing operation: a second run after the first one's cancellation signs a fresh credential.
func TestEndpointRenewTwiceInARow(t *testing.T) {
	h := newFleetEnv(t)
	a := ad("bob")
	h.seed(a)
	pub := userOf(t, h, a)
	f := fakeRenew(t, func(int) []apply.ConnzConn {
		msgs := h.inboxMessages(a)
		if len(msgs) == 0 {
			return nil
		}
		uc, err := jwt.DecodeUserClaims(string(msgs[len(msgs)-1].Data))
		if err != nil {
			t.Error(err)
			return nil
		}
		return []apply.ConnzConn{connOf(uc)}
	})
	var iats []int64
	for i := 1; i <= 2; i++ {
		out, errb, code := h.run("endpoint", "renew", a.String(), "--json")
		var j map[string]any
		if code != 0 || json.Unmarshal([]byte(out), &j) != nil || j["signed"] != true || j["proved"] != true {
			t.Fatalf("run %d: %d %q %q", i, code, out, errb)
		}
		msgs := h.inboxMessages(a)
		if len(msgs) != i {
			t.Fatalf("run %d: inbox holds %d messages, want %d", i, len(msgs), i)
		}
		uc, err := jwt.DecodeUserClaims(string(msgs[i-1].Data))
		if err != nil {
			t.Fatal(err)
		}
		iats = append(iats, uc.IssuedAt)
	}
	if iats[1] <= iats[0] {
		t.Errorf("second iat %d is not after the first %d", iats[1], iats[0])
	}
	calls := f.revokeCalls()
	if len(calls) != 2 || !calls[0][pub].Equal(time.Unix(iats[0]-1, 0)) || !calls[1][pub].Equal(time.Unix(iats[1]-1, 0)) {
		t.Errorf("revocations %v, want at %d and %d", calls, iats[0]-1, iats[1]-1)
	}
}

func TestEndpointRenewNotProved(t *testing.T) {
	h := newFleetEnv(t)
	a := ad("bob")
	h.seed(a)
	pub := userOf(t, h, a)
	// connected, with the OLD credential: same key, same issuer, older iat
	old, _ := h.credsClaims(a)
	f := fakeRenew(t, func(int) []apply.ConnzConn { return []apply.ConnzConn{connOf(old)} })
	out, errb, code := h.run("endpoint", "renew", a.String(), "--wait", "1s")
	if code == 0 || out != "" {
		t.Fatalf("renew: %d %q %q", code, out, errb)
	}
	if flat := strings.Join(strings.Fields(errb), " "); !strings.Contains(flat, "nothing was cancelled and the old credential still works") || !strings.Contains(flat, "hint: mashctl endpoint renew "+a.String()) {
		t.Errorf("message %q", errb)
	}
	if len(f.revokeCalls()) != 0 {
		t.Errorf("revoked: %v", f.revokeCalls())
	}
	if f.reads < 2 {
		t.Errorf("read the connections %d times, want a poll", f.reads)
	}
	_, uc := h.theMessage(a)
	if uc.Subject != pub {
		t.Errorf("key changed")
	}
	// --json: the facts, exit 1
	out, _, code = h.run("endpoint", "renew", a.String(), "--wait", "0s", "--again", "--json")
	var j map[string]any
	if code != 1 || json.Unmarshal([]byte(out), &j) != nil || j["delivered"] != true || j["proved"] != false || j["revoked_at"] != nil {
		t.Errorf("json: %d %q", code, out)
	}
	// --again sent a second, newer credential: the facts are that one's
	msgs := h.inboxMessages(a)
	if len(msgs) != 2 {
		t.Fatalf("inbox holds %d messages, want 2", len(msgs))
	}
	sent, err := jwt.DecodeUserClaims(string(msgs[1].Data))
	if err != nil {
		t.Fatal(err)
	}
	if sent.Subject != pub || sent.IssuedAt <= uc.IssuedAt {
		t.Errorf("sent %s %d, want key %s and an iat after %d", sent.Subject, sent.IssuedAt, pub, uc.IssuedAt)
	}
	if j["key"] != pub || j["iat"] != float64(sent.IssuedAt) {
		t.Errorf("key %v iat %v, want the delivered credential's %s %d", j["key"], j["iat"], pub, sent.IssuedAt)
	}
}

func TestEndpointRenewRerunAfterConnect(t *testing.T) {
	h := newFleetEnv(t)
	a := ad("bob")
	h.seed(a)
	pub := userOf(t, h, a)
	var connected struct {
		sync.Mutex
		on bool
	}
	f := fakeRenew(t, func(int) []apply.ConnzConn {
		connected.Lock()
		defer connected.Unlock()
		if !connected.on {
			return nil
		}
		msgs := h.inboxMessages(a)
		uc, _ := jwt.DecodeUserClaims(string(msgs[len(msgs)-1].Data))
		return []apply.ConnzConn{connOf(uc)}
	})
	if _, _, code := h.run("endpoint", "renew", a.String(), "--wait", "0s"); code == 0 {
		t.Fatal("first run proved")
	}
	_, first := h.theMessage(a)
	// a dry run sees the pending credential
	if out, _, code := h.run("endpoint", "renew", a.String(), "--dry-run"); code != 0 || !strings.Contains(out, "Would finish") {
		t.Errorf("dry run: %d %q", code, out)
	}
	connected.Lock()
	connected.on = true
	connected.Unlock()
	out, errb, code := h.run("endpoint", "renew", a.String(), "--json")
	var j map[string]any
	if code != 0 || json.Unmarshal([]byte(out), &j) != nil || j["signed"] != false || j["delivered"] != true || j["proved"] != true || j["iat"] != float64(first.IssuedAt) {
		t.Fatalf("rerun: %d %q %q", code, out, errb)
	}
	if n := len(h.inboxMessages(a)); n != 1 {
		t.Errorf("inbox holds %d messages: a second credential was sent", n)
	}
	calls := f.revokeCalls()
	if len(calls) != 1 || !calls[0][pub].Equal(time.Unix(first.IssuedAt-1, 0)) {
		t.Errorf("revocations %v", calls)
	}
	// finished: the next run signs a fresh credential
	connected.Lock()
	connected.on = false
	connected.Unlock()
	if _, _, code := h.run("endpoint", "renew", a.String(), "--wait", "0s"); code == 0 {
		t.Fatal("run after the finish proved with nothing connected anew")
	}
	if n := len(h.inboxMessages(a)); n != 2 {
		t.Errorf("inbox holds %d messages, want a fresh credential (2)", n)
	}
}

// recordUnsent writes a renewal entry to the issue record of a, as a run does before it sends the mail, and sends
// nothing: the process stopped between the two. The stream does not allow deleting a message, so this stands for a mail
// that is gone from the inbox as well.
func (h *fleetEnv) recordUnsent(a sap.Address, pub string) int64 {
	h.t.Helper()
	at := time.Now().Add(time.Second).Truncate(time.Second)
	rec := store.Issued{PublicKey: pub, Address: a.Flat(), Owner: a.Owner, Kind: store.IssuedEndpoint,
		Tags: []string{renewTag}, Purpose: store.PurposeIssue, IssuedAt: at.UTC().Format(time.RFC3339), Issuer: h.accountPub()}
	if err := h.adminOf().RecordIssuedChecked(context.Background(), rec); err != nil {
		h.t.Fatal(err)
	}
	return at.Unix()
}

// A pending credential whose mail is not in the inbox is signed and sent again: waiting for it would never end.
func TestEndpointRenewRerunMailAbsent(t *testing.T) {
	h := newFleetEnv(t)
	a := ad("bob")
	h.seed(a)
	pub := userOf(t, h, a)
	var connected struct {
		sync.Mutex
		on bool
	}
	f := fakeRenew(t, func(int) []apply.ConnzConn {
		connected.Lock()
		defer connected.Unlock()
		msgs := h.inboxMessages(a)
		if !connected.on || len(msgs) == 0 {
			return nil
		}
		uc, _ := jwt.DecodeUserClaims(string(msgs[len(msgs)-1].Data))
		return []apply.ConnzConn{connOf(uc)}
	})
	firstIat := h.recordUnsent(a, pub)
	// a dry run says it would sign: the credential it waited for was never sent
	if out, _, code := h.run("endpoint", "renew", a.String(), "--dry-run"); code != 0 || strings.Contains(out, "Would finish") {
		t.Errorf("dry run: %d %q", code, out)
	}
	connected.Lock()
	connected.on = true
	connected.Unlock()
	out, errb, code := h.run("endpoint", "renew", a.String(), "--json")
	var j map[string]any
	if code != 0 || json.Unmarshal([]byte(out), &j) != nil || j["signed"] != true || j["delivered"] != true || j["proved"] != true {
		t.Fatalf("rerun: %d %q %q", code, out, errb)
	}
	_, second := h.theMessage(a)
	if second.IssuedAt <= firstIat || j["iat"] != float64(second.IssuedAt) {
		t.Errorf("iat %v, want the new credential's %d, after %d", j["iat"], second.IssuedAt, firstIat)
	}
	calls := f.revokeCalls()
	if len(calls) != 1 || !calls[0][pub].Equal(time.Unix(second.IssuedAt-1, 0)) {
		t.Errorf("revocations %v", calls)
	}
}

// fillHistory adds older entries to the issue record of pub until it holds store.IssuedHistory-2 revisions: one issue
// after it leaves the history one short of the cap. Call it before the run that signs, so the newest revision is that
// run's.
func (h *fleetEnv) fillHistory(a sap.Address, pub string) {
	h.t.Helper()
	base := time.Now().Add(-48 * time.Hour)
	for i := 0; ; i++ {
		times, _, err := h.adminOf().IssuedHistoryByKey(context.Background(), pub)
		if err != nil {
			h.t.Fatal(err)
		}
		if times.Revisions >= times.Limit-2 {
			return
		}
		if i > 2*store.IssuedHistory {
			h.t.Fatalf("history stays at %d revisions", times.Revisions)
		}
		rec := store.Issued{PublicKey: pub, Address: a.Flat(), Owner: a.Owner, Kind: store.IssuedEndpoint, Tags: []string{}, Purpose: store.PurposeIssue,
			IssuedAt: base.Add(time.Duration(i) * time.Second).UTC().Format(time.RFC3339)}
		if err := h.adminOf().RecordIssuedChecked(context.Background(), rec); err != nil {
			h.t.Fatal(err)
		}
	}
}

// A history whose entries carry max_issued_at has no cap for renew: from one short of the cap to past it, a run still
// signs, and every entry written keeps carrying the key's newest issue time.
func TestEndpointRenewCoveredHistoryPastTheCap(t *testing.T) {
	h := newFleetEnv(t)
	a := ad("bob")
	h.seed(a)
	pub := userOf(t, h, a)
	fakeRenew(t, func(int) []apply.ConnzConn { return nil })
	h.fillHistory(a, pub)
	for i := 1; i <= 3; i++ {
		_, errb, _ := h.run("endpoint", "renew", a.String(), "--wait", "0s", "--again")
		if strings.Contains(errb, "is full") {
			t.Fatalf("run %d refused: %q", i, errb)
		}
		if n := len(h.inboxMessages(a)); n != i {
			t.Fatalf("run %d: inbox holds %d messages, want %d", i, n, i)
		}
	}
	if n := h.issuedHistory(pub); n != store.IssuedHistory {
		t.Fatalf("history holds %d, want the cap", n)
	}
	rec := h.issued()[pub]
	if rec.MaxIssuedAt == "" || rec.MaxIssuedAt < rec.IssuedAt {
		t.Errorf("newest entry: issued_at %q max_issued_at %q", rec.IssuedAt, rec.MaxIssuedAt)
	}
}

// A pending rerun signs nothing, so a history at its cap does not stop it.
func TestEndpointRenewPendingRerunAtHistoryCap(t *testing.T) {
	h := newFleetEnv(t)
	a := ad("bob")
	h.seed(a)
	pub := userOf(t, h, a)
	var connected struct {
		sync.Mutex
		on bool
	}
	f := fakeRenew(t, func(int) []apply.ConnzConn {
		connected.Lock()
		defer connected.Unlock()
		if !connected.on {
			return nil
		}
		msgs := h.inboxMessages(a)
		uc, _ := jwt.DecodeUserClaims(string(msgs[len(msgs)-1].Data))
		return []apply.ConnzConn{connOf(uc)}
	})
	h.fillHistory(a, pub)
	// one more entry, so the first run's is the one that fills the history
	rec := store.Issued{PublicKey: pub, Address: a.Flat(), Owner: a.Owner, Kind: store.IssuedEndpoint, Tags: []string{}, Purpose: store.PurposeIssue,
		IssuedAt: time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)}
	if err := h.adminOf().RecordIssuedChecked(context.Background(), rec); err != nil {
		t.Fatal(err)
	}
	if _, _, code := h.run("endpoint", "renew", a.String(), "--wait", "0s"); code == 0 {
		t.Fatal("first run proved")
	}
	_, first := h.theMessage(a)
	if n := h.issuedHistory(pub); n != store.IssuedHistory {
		t.Fatalf("history holds %d, want the cap", n)
	}
	connected.Lock()
	connected.on = true
	connected.Unlock()
	out, errb, code := h.run("endpoint", "renew", a.String(), "--json")
	var j map[string]any
	if code != 0 || json.Unmarshal([]byte(out), &j) != nil || j["signed"] != false || j["proved"] != true || j["iat"] != float64(first.IssuedAt) {
		t.Fatalf("pending rerun at the cap: %d %q %q", code, out, errb)
	}
	calls := f.revokeCalls()
	if len(calls) != 1 || !calls[0][pub].Equal(time.Unix(first.IssuedAt-1, 0)) {
		t.Errorf("revocations %v", calls)
	}
}

// legacyHistory gives pub's issue record n revisions, each with max_issued_at, in a bucket with no history marker that
// keeps limit revisions of a key.
func (h *fleetEnv) legacyHistory(a sap.Address, pub string, limit, n int) {
	h.t.Helper()
	ctx := context.Background()
	base := time.Now().Add(-48 * time.Hour)
	for i := h.issuedHistory0(pub); i < n; i++ {
		rec := store.Issued{PublicKey: pub, Address: a.Flat(), Owner: a.Owner, Kind: store.IssuedEndpoint, Tags: []string{}, Purpose: store.PurposeIssue,
			IssuedAt: base.Add(time.Duration(i) * time.Second).UTC().Format(time.RFC3339)}
		if err := h.adminOf().RecordIssuedChecked(ctx, rec); err != nil {
			h.t.Fatal(err)
		}
	}
	h.unmarkIssuedStream()
	js, err := jetstream.New(h.e.Conn(h.t, h.e.AdminCreds))
	if err != nil {
		h.t.Fatal(err)
	}
	s, err := js.Stream(ctx, store.IssuedStreamName)
	if err != nil {
		h.t.Fatal(err)
	}
	info, err := s.Info(ctx)
	if err != nil {
		h.t.Fatal(err)
	}
	sc := info.Config
	sc.MaxMsgsPerSubject = int64(limit)
	if _, err := js.UpdateStream(ctx, sc); err != nil {
		h.t.Fatal(err)
	}
	times, _, err := h.adminOf().IssuedHistoryByKey(ctx, pub)
	if err != nil || !times.Covered || times.Revisions != n || times.Limit != limit {
		h.t.Fatalf("history %+v %v, want %d covered revisions at limit %d", times, err, n, limit)
	}
}

// In a bucket with no history marker the eighth entry of a key leaves its history not provably complete, so a run that
// would write it is refused and changes nothing; the hinted reissue still works.
func TestEndpointRenewRefusesTheLastProvableHistory(t *testing.T) {
	for _, limit := range []int{store.IssuedMinHistory, store.IssuedHistory} {
		t.Run(strconv.Itoa(limit), func(t *testing.T) {
			h := newFleetEnv(t)
			a := ad("bob")
			h.seed(a)
			pub := userOf(t, h, a)
			f := fakeRenew(t, func(int) []apply.ConnzConn { return nil })
			h.legacyHistory(a, pub, limit, store.IssuedMinHistory-1)
			recs, rec := h.records(), fmt.Sprintf("%+v", h.issued()[pub])
			out, errb, code := h.run("endpoint", "renew", a.String(), "--wait", "0s")
			flat := strings.Join(strings.Fields(errb), " ")
			if code != 1 || out != "" || !strings.Contains(flat, "has no room for a renewal: its bucket has no history marker") ||
				!strings.Contains(flat, "nothing was changed") || !strings.Contains(flat, "mashctl endpoint reissue "+a.String()) {
				t.Fatalf("renew: %d %q %q", code, out, errb)
			}
			if n := h.issuedHistory(pub); n != store.IssuedMinHistory-1 || fmt.Sprintf("%+v", h.issued()[pub]) != rec || !slices.Equal(recs, h.records()) {
				t.Errorf("record changed: %d revisions, %+v", n, h.issued()[pub])
			}
			if n := len(h.inboxMessages(a)); n != 0 {
				t.Errorf("inbox holds %d messages", n)
			}
			if calls := f.revokeCalls(); len(calls) != 0 {
				t.Errorf("revocations %v", calls)
			}
			calls := fakeRevoke(t, nil)
			out, errb, code = h.run("endpoint", "reissue", a.String())
			if code != 0 {
				t.Fatalf("reissue: %d %q %q", code, out, errb)
			}
			if got := userOf(t, h, a); got == pub {
				t.Error("reissue kept the key")
			}
			if len(*calls) != 1 || !slices.Equal((*calls)[0].users, []string{pub}) || h.issued()[pub].RevokedAt == "" {
				t.Errorf("the old key is not cancelled: %+v %+v", *calls, h.issued()[pub])
			}
		})
	}
}

// One revision fewer leaves room: the run signs, and finishes with the old credential cancelled.
func TestEndpointRenewWithRoomInAnUnmarkedBucket(t *testing.T) {
	for _, limit := range []int{store.IssuedMinHistory, store.IssuedHistory} {
		t.Run(strconv.Itoa(limit), func(t *testing.T) {
			h := newFleetEnv(t)
			a := ad("bob")
			h.seed(a)
			pub := userOf(t, h, a)
			f := fakeRenew(t, func(int) []apply.ConnzConn {
				msgs := h.inboxMessages(a)
				if len(msgs) == 0 {
					return nil
				}
				uc, err := jwt.DecodeUserClaims(string(msgs[len(msgs)-1].Data))
				if err != nil {
					t.Error(err)
					return nil
				}
				return []apply.ConnzConn{connOf(uc)}
			})
			h.legacyHistory(a, pub, limit, store.IssuedMinHistory-2)
			out, errb, code := h.run("endpoint", "renew", a.String(), "--json")
			var j map[string]any
			if code != 0 || json.Unmarshal([]byte(out), &j) != nil || j["signed"] != true || j["proved"] != true || j["revoked_at"] == nil {
				t.Fatalf("renew: %d %q %q", code, out, errb)
			}
			_, uc := h.theMessage(a)
			if calls := f.revokeCalls(); len(calls) != 1 || !calls[0][pub].Equal(time.Unix(uc.IssuedAt-1, 0)) {
				t.Errorf("revocations %v", calls)
			}
			if n := h.issuedHistory(pub); n != store.IssuedMinHistory-1 {
				t.Errorf("history holds %d", n)
			}
		})
	}
}

// pendingRenew makes a renewal of a that is sent and not yet used, then turns on a connection the test builds from the
// credential sent (conn).
func pendingRenew(t *testing.T, h *fleetEnv, a sap.Address, conn func(uc *jwt.UserClaims) apply.ConnzConn) (*renewFake, *jwt.UserClaims, func()) {
	t.Helper()
	var mu sync.Mutex
	var first *jwt.UserClaims
	on := false
	f := fakeRenew(t, func(int) []apply.ConnzConn {
		mu.Lock()
		defer mu.Unlock()
		if !on {
			return nil
		}
		return []apply.ConnzConn{conn(first)}
	})
	if _, _, code := h.run("endpoint", "renew", a.String(), "--wait", "0s"); code == 0 {
		t.Fatal("first run proved")
	}
	_, first = h.theMessage(a)
	return f, first, func() { mu.Lock(); on = true; mu.Unlock() }
}

// A connection with the key and the pending iat but signed by another issuer is not proof on a rerun.
func TestEndpointRenewPendingRerunOtherIssuerIsNotProof(t *testing.T) {
	h := newFleetEnv(t)
	a := ad("bob")
	h.seed(a)
	f, _, connect := pendingRenew(t, h, a, func(uc *jwt.UserClaims) apply.ConnzConn {
		return apply.ConnzConn{Key: uc.Subject, IssuerKey: "AANOTHERISSUER", IssuedAt: uc.IssuedAt}
	})
	connect()
	out, errb, code := h.run("endpoint", "renew", a.String(), "--wait", "0s", "--json")
	var j map[string]any
	if code != 1 || json.Unmarshal([]byte(out), &j) != nil || j["signed"] != false || j["proved"] != false || j["revoked_at"] != nil {
		t.Errorf("rerun: %d %q %q", code, out, errb)
	}
	if len(f.revokeCalls()) != 0 {
		t.Errorf("revoked: %v", f.revokeCalls())
	}
}

// useSigningKey configures a new account signing key in the key store of h, moving an earlier one aside.
func useSigningKey(t *testing.T, h *fleetEnv) string {
	t.Helper()
	dir := h.env["MASH_KEYS_DIR"]
	aside := t.TempDir()
	for _, n := range []string{"signing.nk", "signing.pub"} {
		if err := os.Rename(filepath.Join(dir, n), filepath.Join(aside, n)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			t.Fatal(err)
		}
	}
	kp, err := nkeys.CreateAccount()
	if err != nil {
		t.Fatal(err)
	}
	seed, err := kp.Seed()
	if err != nil {
		t.Fatal("no seed")
	}
	path := filepath.Join(aside, "new.seed")
	if err := os.WriteFile(path, seed, 0o600); err != nil {
		t.Fatal(err)
	}
	pub, _, err := h.keys().ImportSigning(path)
	if err != nil {
		t.Fatal(err)
	}
	return pub
}

// The signing key is rotated between the two runs: only the issuer that signed the pending credential proves it.
func TestEndpointRenewPendingRerunAfterSigningKeyRotation(t *testing.T) {
	h := newFleetEnv(t)
	a := ad("bob")
	h.seed(a)
	pub := userOf(t, h, a)
	original := useSigningKey(t, h)
	var issuer atomic.Value
	f, first, connect := pendingRenew(t, h, a, func(uc *jwt.UserClaims) apply.ConnzConn {
		return apply.ConnzConn{Key: uc.Subject, IssuerKey: issuer.Load().(string), IssuedAt: uc.IssuedAt}
	})
	if first.Issuer != original {
		t.Fatalf("signed by %s, want %s", first.Issuer, original)
	}
	rec, _, err := h.adminOf().IssuedByKey(context.Background(), pub)
	if err != nil || rec.Issuer != original {
		t.Fatalf("record issuer %q %v", rec.Issuer, err)
	}
	rotated := useSigningKey(t, h)
	issuer.Store(rotated)
	connect()
	if out, errb, code := h.run("endpoint", "renew", a.String(), "--wait", "0s"); code != 1 {
		t.Fatalf("the current signing key proved the pending credential: %d %q %q", code, out, errb)
	}
	if len(f.revokeCalls()) != 0 {
		t.Fatalf("revoked: %v", f.revokeCalls())
	}
	issuer.Store(original)
	if out, errb, code := h.run("endpoint", "renew", a.String()); code != 0 {
		t.Fatalf("rerun: %d %q %q", code, out, errb)
	}
	calls := f.revokeCalls()
	if len(calls) != 1 || !calls[0][pub].Equal(time.Unix(first.IssuedAt-1, 0)) {
		t.Errorf("revocations %v", calls)
	}
	if n := len(h.inboxMessages(a)); n != 1 {
		t.Errorf("inbox holds %d messages", n)
	}
}

// A renewal entry that names no issuer cannot be proved, so it is not pending: the run signs anew.
func TestEndpointRenewEntryWithoutIssuerSignsAnew(t *testing.T) {
	h := newFleetEnv(t)
	a := ad("bob")
	h.seed(a)
	pub := userOf(t, h, a)
	fakeRenew(t, func(int) []apply.ConnzConn { return nil })
	if _, _, code := h.run("endpoint", "renew", a.String(), "--wait", "0s"); code == 0 {
		t.Fatal("first run proved")
	}
	rec, _, err := h.adminOf().IssuedByKey(context.Background(), pub)
	if err != nil {
		t.Fatal(err)
	}
	rec.Issuer = "" // the mail is still in the inbox
	if err := h.adminOf().RecordIssuedChecked(context.Background(), rec); err != nil {
		t.Fatal(err)
	}
	if out, _, code := h.run("endpoint", "renew", a.String(), "--dry-run"); code != 0 || strings.Contains(out, "Would finish") {
		t.Errorf("dry run: %d %q", code, out)
	}
	out, _, code := h.run("endpoint", "renew", a.String(), "--wait", "0s", "--json")
	var j map[string]any
	if code != 1 || json.Unmarshal([]byte(out), &j) != nil || j["signed"] != true {
		t.Errorf("rerun: %d %q", code, out)
	}
	if n := len(h.inboxMessages(a)); n != 2 {
		t.Errorf("inbox holds %d messages, want 2", n)
	}
}

// After a partial revocation push (one server holds the cancellation, one lags) the pending credential is not covered:
// the rerun waits for it and pushes the revocation again instead of signing anew. When every server holds the
// revocation the credential is covered and the rerun signs anew.
func TestEndpointRenewPartialRevocationKeepsPending(t *testing.T) {
	h := newFleetEnv(t)
	a := ad("bob")
	h.seed(a)
	pub := userOf(t, h, a)
	var connected struct {
		sync.Mutex
		on bool
	}
	f := fakeRenew(t, func(int) []apply.ConnzConn {
		connected.Lock()
		defer connected.Unlock()
		if !connected.on {
			return nil
		}
		_, uc := h.theMessage(a)
		return []apply.ConnzConn{connOf(uc)}
	})
	if _, _, code := h.run("endpoint", "renew", a.String(), "--wait", "0s"); code == 0 {
		t.Fatal("first run proved")
	}
	_, first := h.theMessage(a)
	cutoff := time.Unix(first.IssuedAt-1, 0)
	// one server revokes at the cutoff, the other has not got it
	f.mu.Lock()
	f.revoked[pub] = cutoff
	f.lagging[pub] = true
	f.mu.Unlock()
	connected.Lock()
	connected.on = true
	connected.Unlock()
	out, errb, code := h.run("endpoint", "renew", a.String(), "--json")
	var j map[string]any
	if code != 0 || json.Unmarshal([]byte(out), &j) != nil || j["signed"] != false || j["iat"] != float64(first.IssuedAt) {
		t.Fatalf("rerun after a partial push: %d %q %q", code, out, errb)
	}
	if n := len(h.inboxMessages(a)); n != 1 {
		t.Errorf("inbox holds %d messages, want the one pending credential", n)
	}
	calls := f.revokeCalls()
	if len(calls) != 1 || !calls[0][pub].Equal(cutoff) {
		t.Errorf("revocations %v", calls)
	}
}

func TestEndpointRenewEveryServerRevokedCoversPending(t *testing.T) {
	h := newFleetEnv(t)
	a := ad("bob")
	h.seed(a)
	pub := userOf(t, h, a)
	f := fakeRenew(t, func(int) []apply.ConnzConn { return nil })
	if _, _, code := h.run("endpoint", "renew", a.String(), "--wait", "0s"); code == 0 {
		t.Fatal("first run proved")
	}
	_, first := h.theMessage(a)
	f.mu.Lock()
	f.revoked[pub] = time.Unix(first.IssuedAt-1, 0)
	f.mu.Unlock()
	h.run("endpoint", "renew", a.String(), "--wait", "0s")
	if n := len(h.inboxMessages(a)); n != 2 {
		t.Errorf("inbox holds %d messages, want a new credential beside the covered one", n)
	}
}

// recordAt adds an ordinary issue entry dated at to the record of the key of a.
func (h *fleetEnv) recordAt(a sap.Address, pub string, at time.Time) {
	h.t.Helper()
	rec := store.Issued{PublicKey: pub, Address: a.Flat(), Owner: a.Owner, Kind: store.IssuedEndpoint, Tags: []string{}, Purpose: store.PurposeIssue,
		IssuedAt: at.UTC().Format(time.RFC3339)}
	// unchecked: it also makes the histories that a checked write refuses to make
	if err := h.adminOf().RecordIssued(context.Background(), rec); err != nil {
		h.t.Fatal(err)
	}
}

func TestEndpointRenewIatFloor(t *testing.T) {
	h := newFleetEnv(t)
	a := ad("bob")
	h.seed(a)
	fakeRenew(t, func(int) []apply.ConnzConn { return nil })
	// an issue record entry dated a little ahead: the new iat is strictly later
	at := time.Now().Add(2 * time.Second).Truncate(time.Second)
	h.recordAt(a, userOf(t, h, a), at)
	if _, _, code := h.run("endpoint", "renew", a.String(), "--wait", "0s"); code != 1 {
		t.Fatalf("run: %d", code)
	}
	_, uc := h.theMessage(a)
	if uc.IssuedAt <= at.Unix() {
		t.Errorf("iat %d is not after the newest issue time %d", uc.IssuedAt, at.Unix())
	}
	if time.Now().Unix() < at.Unix()+1 {
		t.Errorf("returned before the clock passed the floor")
	}
}

// A revocation at or after the newest recorded issue time cancelled every credential of the key: nothing is signed.
func TestEndpointRenewRevocationAtOrAfterNewestIssueRefuses(t *testing.T) {
	h := newFleetEnv(t)
	a := ad("bob")
	h.seed(a)
	pub := userOf(t, h, a)
	f := fakeRenew(t, func(int) []apply.ConnzConn { return nil })
	at := time.Now().Truncate(time.Second)
	h.recordAt(a, pub, at)
	for _, rev := range []time.Time{at, at.Add(time.Hour)} {
		f.mu.Lock()
		f.revoked[pub] = rev
		f.lagging[pub] = true // one server only is enough
		f.mu.Unlock()
		for _, extra := range [][]string{nil, {"--again"}, {"--dry-run"}} {
			out, errb, code := h.run(append([]string{"endpoint", "renew", a.String(), "--wait", "0s"}, extra...)...)
			if code != 1 || out != "" || !strings.Contains(errb, "the key was revoked") || !strings.Contains(errb, "nothing was changed") || !strings.Contains(errb, "mashctl endpoint reissue "+a.String()) {
				t.Errorf("%v %v: %d %q %q", rev.Sub(at), extra, code, out, errb)
			}
		}
	}
	if n := len(h.inboxMessages(a)); n != 0 || len(f.revokeCalls()) != 0 {
		t.Errorf("inbox %d, revocations %v", n, f.revokeCalls())
	}
}

// A reissue that stops after it revoked the old key leaves the directory naming that key and the record unmarked: only
// the account says it is revoked, and renew believes it. This runs on a real server with the real revocation write and
// reads; only the connection list is faked.
func TestEndpointRenewRefusesKeyRevokedByAStoppedReissue(t *testing.T) {
	w := newConfWorld(t, true)
	loneServer(t)
	env := func(k string) string { return w.a.env[k] }
	cfg, err := loadCtlConfig(env, config.LookupFromFunc(env), true)
	if err != nil {
		t.Fatal(err)
	}
	keys, acct, err := epAccountOf(cfg, env)
	if err != nil {
		t.Fatal(err)
	}
	var connected atomic.Bool
	var addr sap.Address
	prevProbe := renewOpenProbe
	t.Cleanup(func() { renewOpenProbe = prevProbe })
	renewOpenProbe = func(config.Config, func(string) string) (connProbe, func(), error) {
		return func(context.Context) (connScan, error) {
			if !connected.Load() {
				return connScan{}, nil
			}
			s, err := w.js.Stream(w.ctx, addr.InboxStream())
			if err != nil {
				return connScan{}, err
			}
			info, err := s.Info(w.ctx)
			if err != nil {
				return connScan{}, err
			}
			m, err := s.GetMsg(w.ctx, info.State.LastSeq)
			if err != nil {
				return connScan{}, err
			}
			uc, err := jwt.DecodeUserClaims(string(m.Data))
			if err != nil {
				return connScan{}, err
			}
			return connScan{Conns: []apply.ConnzServer{{Name: "s1", Conns: []apply.ConnzConn{connOf(uc)}}}}, nil
		}, func() {}, nil
	}
	parse := func(s string) sap.Address {
		a, err := sap.ParseAddress(s)
		if err != nil {
			t.Fatal(err)
		}
		return a
	}

	w.do("endpoint", "create", "acme.demo.bob")
	addr = parse("acme.demo.bob")
	if r := w.run("endpoint", "renew", addr.String(), "--wait", "0s"); r.code != 1 { // sent, not yet used
		t.Fatalf("pending: %d %q %q", r.code, r.out, r.errs)
	}
	old, _, err := w.adm.UserOf(w.ctx, addr)
	if err != nil {
		t.Fatal(err)
	}
	stopped := errors.New("stopped after the revocation")
	_, err = enroll.Reissue(w.ctx, enroll.Deps{Keys: keys, Admin: w.adm, Account: acct, Revoke: func(ctx context.Context, _ admin.NameLock, u string) error {
		if _, err := revokeUserKeys(ctx, cfg, env, serverCount(cfg), []string{u}, io.Discard, nil, nil); err != nil {
			return err
		}
		return stopped
	}}, addr, "")
	if !errors.Is(err, stopped) {
		t.Fatalf("reissue: %v", err)
	}
	cur, _, err := w.adm.UserOf(w.ctx, addr)
	if err != nil || cur != old {
		t.Fatalf("the directory moved: %v", err)
	}
	rec, found, err := w.adm.IssuedByKey(w.ctx, old)
	if err != nil || !found || rec.RevokedAt != "" {
		t.Fatalf("record: %v %v revoked_at %q", found, err, rec.RevokedAt)
	}
	if rev, err := keyRevokedAt(w.ctx, cfg, env, serverCount(cfg), old, revReadFull); err != nil || !rev.Own {
		t.Fatalf("the account does not revoke the key: %v", err)
	}
	before, _, err := w.adm.IssuedHistoryByKey(w.ctx, old)
	if err != nil {
		t.Fatal(err)
	}
	mail := func() uint64 {
		s, err := w.js.Stream(w.ctx, addr.InboxStream())
		if err != nil {
			t.Fatal(err)
		}
		info, err := s.Info(w.ctx)
		if err != nil {
			t.Fatal(err)
		}
		return info.State.LastSeq
	}
	sent := mail()
	revocations := 0
	prevRevoke := revokeUsersAt
	t.Cleanup(func() { revokeUsersAt = prevRevoke })
	revokeUsersAt = func(context.Context, config.Config, func(string) string, int, map[string]time.Time, io.Writer, func(context.Context) error) (int, error) {
		revocations++
		return 1, nil
	}
	connected.Store(true)
	for _, extra := range [][]string{nil, {"--again"}, {"--dry-run"}} {
		r := w.run(append([]string{"endpoint", "renew", addr.String()}, extra...)...)
		flat := strings.Join(strings.Fields(r.errs), " ")
		if r.code != 1 || r.out != "" || !strings.Contains(flat, "the key was revoked") || !strings.Contains(flat, "mashctl endpoint reissue "+addr.String()) {
			t.Errorf("%v: %d %q %q", extra, r.code, r.out, r.errs)
		}
	}
	after, _, err := w.adm.IssuedHistoryByKey(w.ctx, old)
	if err != nil || after.Revisions != before.Revisions {
		t.Errorf("signed: %d entries, had %d, %v", after.Revisions, before.Revisions, err)
	}
	if got := mail(); got != sent {
		t.Errorf("mailed: last sequence %d, was %d", got, sent)
	}
	if revocations != 0 {
		t.Errorf("revoked %d times", revocations)
	}
}

// ADR 0058: the wait for the clock runs on the name lock's context, and a lock lost during it stops the run before the
// issue record is written.
func TestEndpointRenewLostLockWritesNoRecord(t *testing.T) {
	h := newFleetEnv(t)
	a := ad("bob")
	h.seed(a)
	pub := userOf(t, h, a)
	f := fakeRenew(t, func(int) []apply.ConnzConn { return nil })
	h.recordAt(a, pub, time.Now().Add(2*time.Second))
	before, _, err := h.adminOf().IssuedHistoryByKey(context.Background(), pub)
	if err != nil {
		t.Fatal(err)
	}
	js, err := jetstream.New(h.e.Conn(t, h.e.AdminCreds))
	if err != nil {
		t.Fatal(err)
	}
	kv, err := js.KeyValue(context.Background(), store.LeaseBucket)
	if err != nil {
		t.Fatal(err)
	}
	prev := renewSleep
	t.Cleanup(func() { renewSleep = prev })
	slept := false
	renewSleep = func(ctx context.Context, d time.Duration) error {
		slept = true
		if dl, ok := ctx.Deadline(); !ok || time.Until(dl) > 30*time.Second || time.Until(dl) < d {
			t.Errorf("the wait is not on the lock's context: deadline %v %v for a wait of %v", time.Until(dl), ok, d)
		}
		// another admin takes the name
		if _, err := kv.Put(context.Background(), "limits-lock."+a.Flat(), []byte(`{"owner":"other","until":"2000-01-01T00:00:00Z"}`)); err != nil {
			t.Error(err)
		}
		return prev(ctx, d)
	}
	out, errb, code := h.run("endpoint", "renew", a.String())
	if code != 1 || out != "" || !strings.Contains(errb, "lock") || !slept {
		t.Errorf("%d %q %q slept %v", code, out, errb, slept)
	}
	after, _, err := h.adminOf().IssuedHistoryByKey(context.Background(), pub)
	if err != nil || after.Revisions != before.Revisions {
		t.Errorf("the record was written: %d entries, had %d, %v", after.Revisions, before.Revisions, err)
	}
	if n := len(h.inboxMessages(a)); n != 0 || len(f.revokeCalls()) != 0 {
		t.Errorf("inbox %d, revocations %v", n, f.revokeCalls())
	}
}

// A publish that fails keeps the record entry, does not claim the mail was not sent, and a rerun signs anew.
func TestEndpointRenewPublishFailureKeepsTheEntry(t *testing.T) {
	h := newFleetEnv(t)
	a := ad("bob")
	h.seed(a)
	pub := userOf(t, h, a)
	f := renewConnectedFake(t, h, a)
	ctx := context.Background()
	js, err := jetstream.New(h.e.Conn(t, h.e.AdminCreds))
	if err != nil {
		t.Fatal(err)
	}
	s, err := js.Stream(ctx, a.InboxStream())
	if err != nil {
		t.Fatal(err)
	}
	sc := s.CachedInfo().Config
	size := sc.MaxMsgSize
	sc.MaxMsgSize = 16
	if _, err := js.UpdateStream(ctx, sc); err != nil {
		t.Fatal(err)
	}
	out, errb, code := h.run("endpoint", "renew", a.String())
	flat := strings.Join(strings.Fields(errb), " ")
	if code != 1 || out != "" || !strings.Contains(flat, "may not have been sent") || !strings.Contains(flat, "hint: mashctl endpoint renew "+a.String()) || strings.Contains(flat, "was not sent") {
		t.Errorf("%d %q %q", code, out, errb)
	}
	rec, _, err := h.adminOf().IssuedByKey(ctx, pub)
	if err != nil || len(rec.Tags) != 1 || rec.Tags[0] != renewTag || rec.Issuer == "" {
		t.Errorf("the entry was rewritten: %+v %v", rec, err)
	}
	if len(f.revokeCalls()) != 0 {
		t.Errorf("revoked: %v", f.revokeCalls())
	}
	sc.MaxMsgSize = size
	if _, err := js.UpdateStream(ctx, sc); err != nil {
		t.Fatal(err)
	}
	out, errb, code = h.run("endpoint", "renew", a.String(), "--json")
	var j map[string]any
	if code != 0 || json.Unmarshal([]byte(out), &j) != nil || j["signed"] != true || j["proved"] != true {
		t.Errorf("rerun: %d %q %q", code, out, errb)
	}
}

// A key that changes between the read before the name lock and the read under it refuses the run.
func TestEndpointRenewKeyChangedBeforeTheLock(t *testing.T) {
	h := newFleetEnv(t)
	a := ad("bob")
	h.seed(a)
	f := fakeRenew(t, func(int) []apply.ConnzConn { return nil })
	open := renewOpenProbe
	renewOpenProbe = func(cfg config.Config, env func(string) string) (connProbe, func(), error) {
		_, err := enroll.Reissue(context.Background(), enroll.Deps{Keys: h.keys(), Admin: h.adminOf(), Account: h.accountPub(),
			Revoke: func(context.Context, admin.NameLock, string) error { return nil }}, a, "")
		if err != nil {
			t.Error(err)
		}
		return open(cfg, env)
	}
	out, errb, code := h.run("endpoint", "renew", a.String())
	if code != 1 || out != "" || !strings.Contains(errb, "changed while this command ran") || !strings.Contains(errb, "nothing was changed") {
		t.Errorf("%d %q %q", code, out, errb)
	}
	if n := len(h.inboxMessages(a)); n != 0 || len(f.revokeCalls()) != 0 {
		t.Errorf("inbox %d, revocations %v", n, f.revokeCalls())
	}
	rec, _, err := h.adminOf().IssuedByKey(context.Background(), userOf(t, h, a))
	if err != nil || slicesHas(rec.Tags, renewTag) {
		t.Errorf("signed for the new key: %+v %v", rec, err)
	}
}

// No read runs past --wait, proof seen after it does not count, and --wait 0 is one read bounded by applyDeadline.
func TestEndpointRenewWaitBounds(t *testing.T) {
	seen := connScan{Conns: []apply.ConnzServer{{Conns: []apply.ConnzConn{{Key: "UKEY", IssuerKey: "AISSUER", IssuedAt: 100}}}}}
	r := &renewRun{}
	prev := renewPoll
	t.Cleanup(func() { renewPoll = prev })
	renewPoll = 5 * time.Millisecond

	// the wait polls until a read shows the connection: the long wait is ended by the read count, not the clock
	reads := 0
	proved, err := r.waitProof(func(context.Context) (connScan, error) {
		if reads++; reads < 3 {
			return connScan{}, nil
		}
		return seen, nil
	}, "UKEY", "AISSUER", 100, time.Minute)
	if !proved || err != nil || reads != 3 {
		t.Errorf("poll: proved %v (%v) after %d reads", proved, err, reads)
	}

	// no read's deadline runs past the wait, which began before the first read did, and no poll moves it later
	const short = 50 * time.Millisecond
	reads = 0
	var first time.Time
	_, _ = r.waitProof(func(ctx context.Context) (connScan, error) {
		reads++
		now := time.Now()
		dl, ok := ctx.Deadline()
		if reads == 1 {
			first = dl
			if !ok || dl.After(now.Add(short)) {
				t.Errorf("a read may run past the wait: %v %v", dl.Sub(now), ok)
			}
		} else if !ok || dl.After(first) {
			t.Errorf("read %d's deadline is %v after the first's: %v", reads, dl.Sub(first), ok)
		}
		return connScan{}, nil
	}, "UKEY", "AISSUER", 100, short)
	if reads < 1 {
		t.Error("no read within the wait")
	}

	// a read that returns the connection after the deadline
	if ok, _ := r.waitProof(func(context.Context) (connScan, error) {
		time.Sleep(60 * time.Millisecond)
		return seen, nil
	}, "UKEY", "AISSUER", 100, 20*time.Millisecond); ok {
		t.Error("proof seen after the deadline was accepted")
	}

	reads = 0
	start := time.Now()
	ok, _ := r.waitProof(func(ctx context.Context) (connScan, error) {
		reads++
		if dl, ok := ctx.Deadline(); !ok || dl.Before(start.Add(applyDeadline)) || dl.After(start.Add(applyDeadline+time.Second)) {
			t.Errorf("--wait 0 is not bounded by applyDeadline: %v %v", dl.Sub(start), ok)
		}
		time.Sleep(10 * time.Millisecond)
		return seen, nil
	}, "UKEY", "AISSUER", 100, 0)
	if !ok || reads != 1 {
		t.Errorf("--wait 0: proved %v after %d reads", ok, reads)
	}
}

func TestEndpointRenewFloorInTheFuture(t *testing.T) {
	h := newFleetEnv(t)
	a := ad("bob")
	h.seed(a)
	fakeRenew(t, func(int) []apply.ConnzConn { return nil })
	rec := store.Issued{PublicKey: userOf(t, h, a), Address: a.Flat(), Owner: a.Owner, Kind: store.IssuedEndpoint, Tags: []string{}, Purpose: store.PurposeIssue,
		IssuedAt: time.Now().Add(time.Hour).UTC().Format(time.RFC3339)}
	if err := h.adminOf().RecordIssuedChecked(context.Background(), rec); err != nil {
		t.Fatal(err)
	}
	_, errb, code := h.run("endpoint", "renew", a.String())
	if code == 0 || !strings.Contains(errb, "in the future") || !strings.Contains(errb, "nothing was changed") {
		t.Errorf("%d %q", code, errb)
	}
	if n := len(h.inboxMessages(a)); n != 0 {
		t.Errorf("mail sent")
	}
}

func TestEndpointRenewOldCredentialIsNotProof(t *testing.T) {
	// the same key and issuer with an iat one second early, and the same iat under another issuer: neither is proof
	uc := &jwt.UserClaims{}
	uc.Subject, uc.Issuer, uc.IssuedAt = "UKEY", "AISSUER", 100
	sc := connScan{Conns: []apply.ConnzServer{{Conns: []apply.ConnzConn{
		{Key: "UKEY", IssuerKey: "AISSUER", IssuedAt: 99},
		{Key: "UKEY", IssuerKey: "ASIGNING", IssuedAt: 100},
		{Key: "UOTHER", IssuerKey: "AISSUER", IssuedAt: 100},
	}}}}
	if connectedWith(sc, "UKEY", "AISSUER", 100) {
		t.Error("an old or foreign credential counted as proof")
	}
	sc.Conns[0].Conns = append(sc.Conns[0].Conns, connOf(uc))
	if !connectedWith(sc, "UKEY", "AISSUER", 100) {
		t.Error("the new credential was not proof")
	}
	// no issuer proves nothing
	if connectedWith(sc, "UKEY", "", 100) {
		t.Error("an empty issuer counted as proof")
	}
}

func TestEndpointRenewRefusals(t *testing.T) {
	h := newFleetEnv(t)
	f := fakeRenew(t, func(int) []apply.ConnzConn { return nil })
	refused := func(name string, a sap.Address, want string) {
		t.Helper()
		out, errb, code := h.run("endpoint", "renew", a.String(), "--wait", "0s")
		if code == 0 || out != "" || !strings.Contains(errb, want) {
			t.Errorf("%s: %d %q %q, want %q", name, code, out, errb, want)
		}
		if len(f.revokeCalls()) != 0 {
			t.Errorf("%s: revoked", name)
		}
		if msgs := len(h.inboxMessages(a)); msgs != 0 {
			t.Errorf("%s: mail sent", name)
		}
	}
	// no such endpoint
	refused("missing", ad("nobody"), "no endpoint")

	// suspended
	s := ad("sleepy")
	h.seed(s)
	if _, _, code := h.run("endpoint", "suspend", s.String()); code != 0 {
		t.Fatal("suspend")
	}
	refused("suspended", s, "suspended")

	// revoked key
	r := ad("revoked")
	h.seed(r)
	pub := userOf(t, h, r)
	if err := h.adminOf().MarkRevoked(context.Background(), pub, time.Now()); err != nil {
		t.Fatal(err)
	}
	refused("revoked", r, "was revoked")

	// issue record at its cap
	c := ad("capped")
	h.seed(c)
	cpub := userOf(t, h, c)
	base := time.Now().Add(-2 * time.Hour)
	for i := 0; i < store.IssuedHistory; i++ { // written as an older mashctl did: no max_issued_at
		h.putOldIssued(store.Issued{PublicKey: cpub, Address: c.Flat(), Owner: c.Owner, Kind: store.IssuedEndpoint, Tags: []string{}, Purpose: store.PurposeIssue,
			IssuedAt: base.Add(time.Duration(i) * time.Second).UTC().Format(time.RFC3339)})
	}
	refused("capped", c, "is full")
	// at the cap reissue and delete refuse the key too, so no command is hinted
	_, errb, _ := h.run("endpoint", "renew", c.String(), "--wait", "0s")
	flat := strings.Join(strings.Fields(errb), " ")
	if !strings.Contains(flat, "may have been dropped") || !strings.Contains(flat, "renew, reissue and delete all refuse this key") ||
		!strings.Contains(flat, "docs/mashctl.md") || strings.Contains(flat, "hint:") {
		t.Errorf("capped: %q", errb)
	}

	// full of entries the administrator did not sign, and the signed one has no max_issued_at: an older one may be gone
	u := ad("unsigned")
	h.seed(u)
	upub := userOf(t, h, u)
	for range store.IssuedHistory { // the entry seed wrote carries max_issued_at: drop it
		h.putUnsignedIssued(upub)
	}
	h.putOldIssued(store.Issued{PublicKey: upub, Address: u.Flat(), Owner: u.Owner, Kind: store.IssuedEndpoint, Tags: []string{}, Purpose: store.PurposeIssue,
		IssuedAt: base.UTC().Format(time.RFC3339)})
	refused("unsigned", u, "did not sign")

	// one short of the cap with no entry covered: renew leaves the last one free, and reissue is hinted
	n := ad("nearcap")
	h.seed(n)
	npub := userOf(t, h, n)
	for i := 0; i < store.IssuedHistory-1; i++ {
		h.putOldIssued(store.Issued{PublicKey: npub, Address: n.Flat(), Owner: n.Owner, Kind: store.IssuedEndpoint, Tags: []string{}, Purpose: store.PurposeIssue,
			IssuedAt: base.Add(time.Duration(i) * time.Second).UTC().Format(time.RFC3339)})
	}
	// The entry seed wrote carries max_issued_at, which an older mashctl did not write. The stream refuses a purge, so
	// drop it by keeping one revision fewer for a moment.
	js, err := jetstream.New(h.e.Conn(t, h.e.AdminCreds))
	if err != nil {
		t.Fatal(err)
	}
	stream, err := js.Stream(context.Background(), store.IssuedStreamName)
	if err != nil {
		t.Fatal(err)
	}
	sc := stream.CachedInfo().Config
	for _, keep := range []int64{store.IssuedHistory - 1, store.IssuedHistory} {
		sc.MaxMsgsPerSubject = keep
		if _, err := js.UpdateStream(context.Background(), sc); err != nil {
			t.Fatal(err)
		}
	}
	times, _, err := h.adminOf().IssuedHistoryByKey(context.Background(), npub)
	if err != nil || times.Revisions != store.IssuedHistory-1 || times.Covered || times.Truncated {
		t.Fatalf("history %+v %v, want %d uncovered revisions", times, err, store.IssuedHistory-1)
	}
	refused("near cap", n, "is full for renew")
	_, errb, _ = h.run("endpoint", "renew", n.String(), "--wait", "0s")
	flat = strings.Join(strings.Fields(errb), " ")
	if !strings.Contains(flat, "nothing was changed") || !strings.Contains(flat, "hint: mashctl endpoint reissue "+n.String()) {
		t.Errorf("near cap: %q", errb)
	}
	if rec := h.issued()[npub]; rec.RevokedAt != "" || h.issuedHistory(npub) != store.IssuedHistory-1 {
		t.Errorf("near cap: record changed: %+v", rec)
	}
}

func TestEndpointRenewArgs(t *testing.T) {
	h := newFleetEnv(t)
	for _, args := range [][]string{{"endpoint", "renew"}, {"endpoint", "renew", "x"}, {"endpoint", "renew", ad("a").String(), "--wait", "soon"},
		{"endpoint", "renew", ad("a").String(), "--wait", "2h"},
		{"endpoint", "renew", ad("a").String(), "--wait", "3601"}, {"endpoint", "renew", ad("a").String(), "--wait", "18446744074"}, {"endpoint", "renew", ad("a").String(), "--out", "f"}} {
		if so, se, code := h.run(args...); code != 2 || so != "" || !strings.HasPrefix(se, "error: ") {
			t.Errorf("%v: %d %q %q", args, code, so, se)
		}
	}
	const help = "mashctl endpoint renew --help"
	a := ad("a").String()
	wantUsageError(t, []string{"endpoint", "renew"}, "missing the endpoint address (owner.group.name)", help)
	wantUsageError(t, []string{"endpoint", "renew", a, a}, "too many arguments", help)
	wantUsageError(t, []string{"endpoint", "renew", a, "--wait", "soon"}, "--wait needs a time such as 30s or 2m, at most 1h", help)
	// --json is written before --wait here: written after it, it would be read as the value
	for _, c := range []struct {
		args      []string
		out, errs string
	}{
		{[]string{"endpoint", "renew", a, "--wait"}, "", "error: --wait needs a value\nhint: " + help + "\n"},
		{[]string{"endpoint", "renew", a, "--json", "--wait"}, `{"error":"--wait needs a value","hint":"` + help + `"}` + "\n", ""},
	} {
		if so, se, code := h.run(c.args...); code != 2 || so != c.out || se != c.errs {
			t.Errorf("%v: %d %q %q", c.args, code, so, se)
		}
	}
	wantUsageError(t, []string{"endpoint", "renew", a, "--out", "f"}, "unknown flag --out", help)
	in, err := parseEpInput(endpointRenewSpec, []string{ad("a").String(), "--wait", "90"})
	if err != nil || in.wait != 90*time.Second {
		t.Errorf("bare number: %+v %v", in, err)
	}
	if in, err = parseEpInput(endpointRenewSpec, []string{ad("a").String()}); err != nil || in.wait != defaultRenewWait {
		t.Errorf("default: %+v %v", in, err)
	}
}

// confFakeRenew fakes the system-account reads of renew in a conformance world. With connected, the endpoint is seen
// using the newest credential in its inbox; without, nothing is connected.
func confFakeRenew(t *testing.T, w *confWorld, addr string, connected bool) {
	t.Helper()
	a, err := sap.ParseAddress(addr)
	if err != nil {
		t.Fatal(err)
	}
	fakeRenew(t, func(int) []apply.ConnzConn {
		if !connected {
			return nil
		}
		s, err := w.js.Stream(w.ctx, a.InboxStream())
		if err != nil {
			return nil
		}
		info, err := s.Info(w.ctx)
		if err != nil || info.State.Msgs == 0 {
			return nil
		}
		m, err := s.GetMsg(w.ctx, info.State.LastSeq)
		if err != nil {
			return nil
		}
		uc, err := jwt.DecodeUserClaims(string(m.Data))
		if err != nil {
			return nil
		}
		return []apply.ConnzConn{connOf(uc)}
	})
}

// renewConnectedFake is fakeRenew for an endpoint that connects with the new credential as soon as it is in the
// inbox.
func renewConnectedFake(t *testing.T, h *fleetEnv, a sap.Address) *renewFake {
	t.Helper()
	return fakeRenew(t, func(int) []apply.ConnzConn {
		msgs := h.inboxMessages(a)
		if len(msgs) == 0 {
			return nil
		}
		uc, err := jwt.DecodeUserClaims(string(msgs[len(msgs)-1].Data))
		if err != nil {
			t.Error(err)
			return nil
		}
		return []apply.ConnzConn{connOf(uc)}
	})
}

func TestEndpointRenewRevocationAtOrAfterNewCredentialFails(t *testing.T) {
	h := newFleetEnv(t)
	a := ad("bob")
	h.seed(a)
	pub := userOf(t, h, a)
	f := renewConnectedFake(t, h, a)
	prev := keyRevokedAt
	// before the run's own revocation nothing is revoked; after it, one server still holds a revocation at the new
	// credential's iat, which the revocation write did not lower
	keyRevokedAt = func(ctx context.Context, cfg config.Config, env func(string) string, n int, k string, read revRead) (apply.KeyRevocationTimes, error) {
		calls := f.revokeCalls()
		if len(calls) == 0 {
			return prev(ctx, cfg, env, n, k, read)
		}
		at := calls[0][pub].Add(time.Second)
		return apply.KeyRevocationTimes{Latest: at, Earliest: calls[0][pub], Any: true}, nil
	}
	out, errb, code := h.run("endpoint", "renew", a.String())
	_, uc := h.theMessage(a)
	want := time.Unix(uc.IssuedAt, 0).UTC().Format(time.RFC3339)
	flat := strings.Join(strings.Fields(errb), " ")
	if code != 1 || out != "" || !strings.Contains(flat, "dated "+want) || !strings.Contains(flat, "the new one is refused there") ||
		!strings.Contains(errb, "mashctl endpoint reissue "+a.String()) {
		t.Errorf("%d %q %q", code, out, errb)
	}
	if strings.Contains(out+errb, "Renewed") {
		t.Errorf("success reported: %q %q", out, errb)
	}
}

// A server that does not answer the read-back after the push never reads as success.
func TestEndpointRenewRevocationReadBackFailureFails(t *testing.T) {
	const silent = "refusing: server s2 did not answer the account record request"
	for _, jsonOut := range []bool{false, true} {
		t.Run(fmt.Sprintf("json=%v", jsonOut), func(t *testing.T) {
			h := newFleetEnv(t)
			a := ad("bob")
			h.seed(a)
			f := renewConnectedFake(t, h, a)
			prev := keyRevokedAt
			keyRevokedAt = func(ctx context.Context, cfg config.Config, env func(string) string, n int, k string, read revRead) (apply.KeyRevocationTimes, error) {
				if len(f.revokeCalls()) == 0 {
					return prev(ctx, cfg, env, n, k, read)
				}
				return apply.KeyRevocationTimes{}, errors.New(silent)
			}
			args := []string{"endpoint", "renew", a.String()}
			if jsonOut {
				args = append(args, "--json")
			}
			out, errb, code := h.run(args...)
			if code != 1 || len(f.revokeCalls()) != 1 || strings.HasPrefix(out, "Renewed") {
				t.Fatalf("%d %q %q, %d pushes", code, out, errb, len(f.revokeCalls()))
			}
			if jsonOut {
				j := renewFailedJSON(t, out)
				if j["revoked_at"] != nil || j["proved"] != true || !strings.Contains(j["error"].(string), silent) || j["hint"] != "mashctl endpoint renew "+a.String() {
					t.Errorf("%q", out)
				}
				return
			}
			flat := strings.Join(strings.Fields(errb), " ")
			for _, want := range []string{"pushed", "not proven", silent, "run the same command again", "hint: mashctl endpoint renew " + a.String()} {
				if !strings.Contains(flat, want) {
					t.Errorf("no %q in %q", want, errb)
				}
			}
			if out != "" {
				t.Errorf("stdout %q", out)
			}
		})
	}
}

func TestEndpointRenewRevocationJustBeforeNewCredentialSucceeds(t *testing.T) {
	h := newFleetEnv(t)
	a := ad("bob")
	h.seed(a)
	renewConnectedFake(t, h, a)
	out, errb, code := h.run("endpoint", "renew", a.String())
	if code != 0 || !strings.Contains(out, "Renewed") || errb != "" {
		t.Errorf("%d %q %q", code, out, errb)
	}
}

// The push can use up the name lock's time. The read-back runs after the lock is released, on a context of its own.
func TestEndpointRenewReadBackHasItsOwnTime(t *testing.T) {
	h := newFleetEnv(t)
	a := ad("bob")
	h.seed(a)
	renewConnectedFake(t, h, a)
	js, err := jetstream.New(h.e.Conn(t, h.e.AdminCreds))
	if err != nil {
		t.Fatal(err)
	}
	kv, err := js.KeyValue(context.Background(), store.LeaseBucket)
	if err != nil {
		t.Fatal(err)
	}
	var pushCtx context.Context
	push := revokeUsersAt
	revokeUsersAt = func(ctx context.Context, cfg config.Config, env func(string) string, n int, at map[string]time.Time, out io.Writer, check func(context.Context) error) (int, error) {
		pushCtx = ctx
		return push(ctx, cfg, env, n, at, out, check)
	}
	readBacks := 0
	prevRead := keyRevokedAt
	keyRevokedAt = func(ctx context.Context, cfg config.Config, env func(string) string, n int, k string, read revRead) (apply.KeyRevocationTimes, error) {
		if pushCtx == nil {
			return prevRead(ctx, cfg, env, n, k, read)
		}
		readBacks++
		// The push has used up its context: a read on it, or on one that ends no later, gets no time.
		lockEnd, _ := pushCtx.Deadline()
		if end, ok := ctx.Deadline(); !ok || !end.After(lockEnd) {
			return apply.KeyRevocationTimes{}, context.DeadlineExceeded
		}
		if ctx.Err() != nil || pushCtx.Err() == nil {
			t.Errorf("read-back context %v, push context %v", ctx.Err(), pushCtx.Err())
		}
		if _, err := kv.Get(context.Background(), "limits-lock."+a.Flat()); !errors.Is(err, jetstream.ErrKeyNotFound) {
			t.Errorf("the name lock is held during the read-back: %v", err)
		}
		return prevRead(ctx, cfg, env, n, k, read)
	}
	out, errb, code := h.run("endpoint", "renew", a.String())
	if code != 0 || !strings.HasPrefix(out, "Renewed") || errb != "" || readBacks != 1 {
		t.Errorf("%d %q %q, %d read-backs", code, out, errb, readBacks)
	}
}

// renewTwoMachines is a real server with a real key store and two mashctl installations: the world's, and b with its
// own copy of the key store and its own config directory. Only the connection list is faked: the endpoint is seen using
// the newest credential in its inbox, after onProof has run once.
type renewTwoMachines struct {
	t       *testing.T
	w       *confWorld
	b       *initer
	addr    sap.Address
	seed    []byte // the endpoint's seed, which no renewal changes
	old     string // the endpoint's JWT before the renewal
	onProof func()
	pushes  int // revocations pushed by renew
}

func newRenewTwoMachines(t *testing.T) *renewTwoMachines {
	t.Helper()
	m := &renewTwoMachines{t: t, w: newConfWorld(t, true)}
	// The package stubs revokeUsers for every test: both machines here revoke on the server.
	prevRevoke := revokeUsers
	revokeUsers = revokeUserKeys
	t.Cleanup(func() { revokeUsers = prevRevoke })
	const name = "acme.demo.alice"
	m.w.do("endpoint", "create", name)
	var err error
	if m.addr, err = sap.ParseAddress(name); err != nil {
		t.Fatal(err)
	}
	m.old, m.seed = m.credsOf(m.w.a)

	b := *m.w.a
	b.env = map[string]string{}
	for k, v := range m.w.a.env {
		b.env[k] = v
	}
	for _, k := range []string{"MASH_CONFIG_DIR", "MASH_KEYS_DIR"} {
		to := filepath.Join(t.TempDir(), "copy")
		if err := os.CopyFS(to, os.DirFS(b.env[k])); err != nil {
			t.Fatal(err)
		}
		if err := filepath.WalkDir(to, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				return os.Chmod(p, 0o700)
			}
			return os.Chmod(p, 0o600)
		}); err != nil {
			t.Fatal(err)
		}
		b.env[k] = to
	}
	m.b = &b

	prevProbe, prevAt := renewOpenProbe, revokeUsersAt
	t.Cleanup(func() { renewOpenProbe, revokeUsersAt = prevProbe, prevAt })
	var once sync.Once
	renewOpenProbe = func(config.Config, func(string) string) (connProbe, func(), error) {
		return func(context.Context) (connScan, error) {
			uc, err := jwt.DecodeUserClaims(m.mailed())
			if err != nil {
				return connScan{}, err
			}
			once.Do(func() {
				if m.onProof != nil {
					m.onProof()
				}
			})
			return connScan{Conns: []apply.ConnzServer{{Name: "s1", Conns: []apply.ConnzConn{connOf(uc)}}}}, nil
		}, func() {}, nil
	}
	revokeUsersAt = func(ctx context.Context, cfg config.Config, env func(string) string, n int, at map[string]time.Time, out io.Writer, check func(context.Context) error) (int, error) {
		m.pushes++
		return prevAt(ctx, cfg, env, n, at, out, check)
	}
	return m
}

// keys opens the key store of the first machine.
func (m *renewTwoMachines) keys() *ctlkeys.Authority {
	m.t.Helper()
	env := func(k string) string { return m.w.a.env[k] }
	cfg, err := loadCtlConfig(env, config.LookupFromFunc(env), true)
	if err != nil {
		m.t.Fatal(err)
	}
	keys, _, err := epAccountOf(cfg, env)
	if err != nil {
		m.t.Fatal(err)
	}
	return keys
}

// credsOf reads the JWT and the seed of the endpoint's creds file on a machine.
func (m *renewTwoMachines) credsOf(a *initer) (string, []byte) {
	m.t.Helper()
	raw, err := os.ReadFile(filepath.Join(a.env["MASH_CONFIG_DIR"], m.addr.String()+".creds"))
	if err != nil {
		m.t.Fatal(err)
	}
	tok, err := jwt.ParseDecoratedJWT(raw)
	if err != nil {
		m.t.Fatal("no JWT in the creds file")
	}
	kp, err := jwt.ParseDecoratedUserNKey(raw)
	if err != nil {
		m.t.Fatal("no seed in the creds file")
	}
	seed, err := kp.Seed()
	if err != nil {
		m.t.Fatal("no seed in the creds file")
	}
	return tok, seed
}

// mailed is the body of the newest message in the endpoint's inbox.
func (m *renewTwoMachines) mailed() string {
	s, err := m.w.js.Stream(m.w.ctx, m.addr.InboxStream())
	if err != nil {
		m.t.Error(err)
		return ""
	}
	info, err := s.Info(m.w.ctx)
	if err != nil {
		m.t.Error(err)
		return ""
	}
	msg, err := s.GetMsg(m.w.ctx, info.State.LastSeq)
	if err != nil {
		m.t.Error(err)
		return ""
	}
	return string(msg.Data)
}

// accepted reports whether the server takes a connection with the credential.
func (m *renewTwoMachines) accepted(tok string, seed []byte) bool {
	nc, err := nats.Connect(m.w.url, nats.UserJWTAndSeed(tok, string(seed)), nats.NoReconnect(), nats.Timeout(10*time.Second))
	if err != nil {
		return false
	}
	nc.Close()
	return true
}

// reissued checks the end state after b's reissue: the old key's credentials are refused and b's new one is taken.
func (m *renewTwoMachines) reissued() {
	m.t.Helper()
	if m.accepted(m.old, m.seed) {
		m.t.Error("the old credential of the replaced key still connects")
	}
	if m.accepted(m.mailed(), m.seed) {
		m.t.Error("the renewed credential of the replaced key still connects")
	}
	tok, seed := m.credsOf(m.b)
	if !m.accepted(tok, seed) {
		m.t.Error("the reissued credential is refused")
	}
}

// A full reissue on another machine between the proof and renew taking the name lock: renew reads the key and the
// record again and pushes nothing. The lock itself is covered by TestEndpointRenewReissueElsewhereDuringTheRevoke.
func TestEndpointRenewReissueElsewhereBeforeTheRevoke(t *testing.T) {
	m := newRenewTwoMachines(t)
	loneServer(t)
	if !m.accepted(m.old, m.seed) {
		t.Fatal("the old credential does not connect before the test")
	}
	m.onProof = func() {
		if out, errb, code := m.b.run("endpoint", "reissue", m.addr.String()); code != 0 {
			t.Errorf("reissue: %d %q %q", code, out, errb)
		}
	}
	r := m.w.run("endpoint", "renew", m.addr.String())
	flat := strings.Join(strings.Fields(r.errs), " ")
	if r.code != 1 || r.out != "" || !strings.Contains(flat, "changed while this command ran") || strings.Contains(flat, "hint:") {
		t.Errorf("renew: %d %q %q", r.code, r.out, r.errs)
	}
	if m.pushes != 0 {
		t.Errorf("renew pushed %d revocations", m.pushes)
	}
	m.reissued()
}

// A reissue on another machine that starts while renew holds the name lock waits for it, or refuses.
func TestEndpointRenewReissueElsewhereDuringTheRevoke(t *testing.T) {
	m := newRenewTwoMachines(t)
	loneServer(t)
	// b's deadline covers its wait for the lock and its own revocation after it: with the default 30s, a lock taken late
	// in that wait leaves too little for the revocation, and b fails for time instead of waiting or refusing.
	m.b.env["MASH_ADMIN_TIMEOUT"] = "90s"
	done := make(chan confRan, 1)
	// The reissue runs its revoke hook under the name lock, after its first write there (the issue record of the new
	// key). Reaching the hook while renew holds the lock is the failure.
	reached := make(chan struct{}, 1)
	prevHook := epBeforeRevokeCheck
	t.Cleanup(func() { epBeforeRevokeCheck = prevHook })
	epBeforeRevokeCheck = func() {
		select {
		case reached <- struct{}{}:
		default:
		}
	}
	// entered reports whether the reissue has reached its hook, leaving the mark in place.
	entered := func() bool {
		select {
		case <-reached:
			reached <- struct{}{}
			return true
		default:
			return false
		}
	}
	early := false
	push := revokeUsersAt
	revokeUsersAt = func(ctx context.Context, cfg config.Config, env func(string) string, n int, at map[string]time.Time, out io.Writer, check func(context.Context) error) (int, error) {
		go func() {
			o, e, c := m.b.run("endpoint", "reissue", m.addr.String())
			done <- confRan{o, e, c}
		}()
		// give the reissue a head start on the push
		select {
		case <-reached:
			reached <- struct{}{}
		case <-time.After(3 * time.Second):
		}
		acked, err := push(ctx, cfg, env, n, at, out, check)
		early = entered() // renew holds the lock until this returns
		return acked, err
	}
	a := m.w.run("endpoint", "renew", m.addr.String())
	if m.pushes != 1 {
		t.Fatalf("renew: %d %q %q, %d pushes", a.code, a.out, a.errs, m.pushes)
	}
	b := <-done
	if early {
		t.Error("the other machine's reissue got the name lock while renew held it")
	}
	if a.code != 0 {
		t.Errorf("renew: %d %q %q", a.code, a.out, a.errs)
	}
	if b.code != 0 {
		if !strings.Contains(b.errs, "lock") && !strings.Contains(b.errs, "another admin") {
			t.Fatalf("reissue: %d %q %q", b.code, b.out, b.errs)
		}
		if o, e, c := m.b.run("endpoint", "reissue", m.addr.String()); c != 0 {
			t.Fatalf("reissue again: %d %q %q", c, o, e)
		}
	}
	if len(reached) == 0 {
		t.Error("the reissue never ran its revoke hook, so the check above proves nothing")
	}
	m.reissued()
}

// renewAtProof is an endpoint that runs during once the first time its connections are read, and then, with proved, is
// seen using the newest credential in its inbox. during runs inside the fake probe, which holds the fake's lock.
func renewAtProof(t *testing.T, h *fleetEnv, a sap.Address, proved bool, during func(f *renewFake, uc *jwt.UserClaims)) *renewFake {
	t.Helper()
	var f *renewFake
	var once sync.Once
	f = fakeRenew(t, func(int) []apply.ConnzConn {
		msgs := h.inboxMessages(a)
		uc, err := jwt.DecodeUserClaims(string(msgs[len(msgs)-1].Data))
		if err != nil {
			t.Error(err)
			return nil
		}
		once.Do(func() { during(f, uc) })
		if !proved {
			return nil
		}
		return []apply.ConnzConn{connOf(uc)}
	})
	return f
}

// holdNameLock puts another admin's lock on the name of a.
func (h *fleetEnv) holdNameLock(a sap.Address) {
	js, err := jetstream.New(h.e.Conn(h.t, h.e.AdminCreds))
	if err != nil {
		h.t.Fatal(err)
	}
	kv, err := js.KeyValue(context.Background(), store.LeaseBucket)
	if err != nil {
		h.t.Fatal(err)
	}
	v := `{"owner":"other","until":"` + time.Now().Add(time.Minute).UTC().Format(time.RFC3339) + `"}`
	if _, err := kv.Put(context.Background(), "limits-lock."+a.Flat(), []byte(v)); err != nil {
		h.t.Error(err)
	}
}

// What is read under the name lock before the push stops it.
func TestEndpointRenewReadsAgainBeforeThePush(t *testing.T) {
	for _, c := range []struct {
		name    string
		during  func(h *fleetEnv, a sap.Address, f *renewFake, uc *jwt.UserClaims)
		want    string
		reissue bool
	}{
		{"record revoked", func(h *fleetEnv, _ sap.Address, _ *renewFake, uc *jwt.UserClaims) {
			if err := h.adminOf().MarkRevoked(context.Background(), uc.Subject, time.Now()); err != nil {
				h.t.Error(err)
			}
		}, "the issue record says the key", true},
		{"server revokes at the new credential", func(_ *fleetEnv, _ sap.Address, f *renewFake, uc *jwt.UserClaims) {
			f.revoked[uc.Subject], f.lagging[uc.Subject] = time.Unix(uc.IssuedAt, 0), true
		}, "a server holds a revocation", true},
		{"newer credential", func(h *fleetEnv, a sap.Address, _ *renewFake, uc *jwt.UserClaims) {
			h.recordAt(a, uc.Subject, time.Unix(uc.IssuedAt+5, 0))
		}, "another run signed a newer credential", false},
		{"lock held", func(h *fleetEnv, a sap.Address, _ *renewFake, _ *jwt.UserClaims) { h.holdNameLock(a) },
			"another command holds the lock of", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newFleetEnv(t)
			a := ad("bob")
			h.seed(a)
			f := renewAtProof(t, h, a, true, func(f *renewFake, uc *jwt.UserClaims) { c.during(h, a, f, uc) })
			out, errb, code := h.run("endpoint", "renew", a.String())
			flat := strings.Join(strings.Fields(errb), " ")
			if code != 1 || out != "" || !strings.Contains(flat, c.want) {
				t.Errorf("%d %q %q", code, out, errb)
			}
			if got := strings.Contains(flat, "hint: mashctl endpoint reissue "+a.String()); got != c.reissue {
				t.Errorf("reissue hint %v: %q", got, errb)
			}
			if !c.reissue && !strings.Contains(flat, "hint: mashctl endpoint renew "+a.String()) {
				t.Errorf("no hint to run again: %q", errb)
			}
			if len(f.revokeCalls()) != 0 {
				t.Errorf("revoked: %v", f.revokeCalls())
			}
		})
	}
}

// Success needs every server's copy to cancel the old credential.
func TestEndpointRenewRevocationMissingOnAServerFails(t *testing.T) {
	for name, after := range map[string]func(at time.Time) apply.KeyRevocationTimes{
		"no revocation at all": func(time.Time) apply.KeyRevocationTimes { return apply.KeyRevocationTimes{} },
		"not every server": func(at time.Time) apply.KeyRevocationTimes {
			return apply.KeyRevocationTimes{Latest: at, Any: true}
		},
		"an earlier time on one": func(at time.Time) apply.KeyRevocationTimes {
			return apply.KeyRevocationTimes{Latest: at, Earliest: at.Add(-time.Hour), Any: true, All: true}
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := newFleetEnv(t)
			a := ad("bob")
			h.seed(a)
			pub := userOf(t, h, a)
			f := renewConnectedFake(t, h, a)
			prev := keyRevokedAt
			keyRevokedAt = func(ctx context.Context, cfg config.Config, env func(string) string, n int, k string, read revRead) (apply.KeyRevocationTimes, error) {
				calls := f.revokeCalls()
				if len(calls) == 0 {
					return prev(ctx, cfg, env, n, k, read)
				}
				return after(calls[0][pub]), nil
			}
			out, errb, code := h.run("endpoint", "renew", a.String())
			flat := strings.Join(strings.Fields(errb), " ")
			if code != 1 || out != "" || !strings.Contains(flat, "uses the new credential, but the old one may still work on a server") ||
				!strings.Contains(flat, "hint: mashctl endpoint renew "+a.String()) {
				t.Errorf("%d %q %q", code, out, errb)
			}
		})
	}
}

// Someone who stores a message under the id first gets the credential dropped as a duplicate: nothing is revoked, and
// --again, which signs for a later second and so another id, gets through.
func TestEndpointRenewDuplicateMailID(t *testing.T) {
	h := newFleetEnv(t)
	a := ad("bob")
	h.seed(a)
	pub := userOf(t, h, a)
	f := renewConnectedFake(t, h, a)
	js, err := jetstream.New(h.e.Conn(t, h.e.AdminCreds))
	if err != nil {
		t.Fatal(err)
	}
	// an issue time a little ahead fixes the iat of the next credential: one second after it
	at := time.Now().Add(2 * time.Second).Truncate(time.Second)
	h.recordAt(a, pub, at)
	prev := renewSleep
	t.Cleanup(func() { renewSleep = prev })
	var once sync.Once
	renewSleep = func(ctx context.Context, d time.Duration) error {
		once.Do(func() {
			m := nats.NewMsg(a.MailSubject())
			m.Data = []byte("junk")
			m.Header.Set("Mash-Credential", "1")
			m.Header.Set(jetstream.MsgIDHeader, "credential-"+pub+"-"+strconv.FormatInt(at.Unix()+1, 10))
			if _, err := js.PublishMsg(context.Background(), m); err != nil {
				t.Error(err)
			}
		})
		return prev(ctx, d)
	}
	out, errb, code := h.run("endpoint", "renew", a.String())
	flat := strings.Join(strings.Fields(errb), " ")
	if code != 1 || out != "" || !strings.Contains(flat, "already used the id") || !strings.Contains(flat, "was not sent") ||
		!strings.Contains(flat, "hint: mashctl endpoint renew "+a.String()+" --again") {
		t.Fatalf("%d %q %q", code, out, errb)
	}
	if n := len(h.inboxMessages(a)); n != 1 || len(f.revokeCalls()) != 0 {
		t.Fatalf("inbox %d, revocations %v", n, f.revokeCalls())
	}
	// the junk is not taken for a credential that waits
	if out, _, code := h.run("endpoint", "renew", a.String(), "--dry-run"); code != 0 || strings.Contains(out, "Would finish") {
		t.Errorf("dry run: %d %q", code, out)
	}
	out, errb, code = h.run("endpoint", "renew", a.String(), "--again")
	if code != 0 || !strings.HasPrefix(out, "Renewed") {
		t.Fatalf("--again: %d %q %q", code, out, errb)
	}
	if n := len(h.inboxMessages(a)); n != 2 || len(f.revokeCalls()) != 1 {
		t.Errorf("inbox %d, revocations %v", n, f.revokeCalls())
	}
}

// The message of a wait without proof follows what the directory and the servers say afterwards.
func TestEndpointRenewNotProvedSaysWhatIsRead(t *testing.T) {
	const still = "nothing was cancelled and the old credential still works"
	for _, c := range []struct {
		name       string
		during     func(h *fleetEnv, a sap.Address, f *renewFake, uc *jwt.UserClaims)
		want, deny []string
		hint       string // the command the hint names; empty: no hint
	}{
		{"nothing revoked", func(*fleetEnv, sap.Address, *renewFake, *jwt.UserClaims) {},
			[]string{"has not been seen using the new credential", still}, nil, "renew"},
		{"one server cancelled already", func(_ *fleetEnv, _ sap.Address, f *renewFake, uc *jwt.UserClaims) {
			f.revoked[uc.Subject], f.lagging[uc.Subject] = time.Unix(uc.IssuedAt-1, 0), true
		}, []string{"has not been seen using the new credential", "at least one server has already cancelled the old credential", "run the same command again"},
			[]string{"nothing was cancelled"}, "renew"},
		{"key changed", func(h *fleetEnv, a sap.Address, _ *renewFake, _ *jwt.UserClaims) {
			if _, err := enroll.Reissue(context.Background(), enroll.Deps{Keys: h.keys(), Admin: h.adminOf(), Account: h.accountPub(),
				Revoke: func(context.Context, admin.NameLock, string) error { return nil }}, a, ""); err != nil {
				h.t.Error(err)
			}
		}, []string{"its key changed"}, []string{"still works", "nothing was cancelled"}, ""},
		{"key revoked", func(_ *fleetEnv, _ sap.Address, f *renewFake, uc *jwt.UserClaims) {
			f.revoked[uc.Subject] = time.Unix(uc.IssuedAt+1, 0)
		}, []string{"its key was revoked", "hint: mashctl endpoint reissue"}, []string{"still works", "nothing was cancelled"}, "reissue"},
		{"deleted meanwhile", func(h *fleetEnv, a sap.Address, f *renewFake, uc *jwt.UserClaims) { // the delete stopped, the record is there
			h.markRetired(a, store.RetiredPending)
			f.revoked[uc.Subject] = time.Unix(uc.IssuedAt+1, 0)
		}, []string{"its key was revoked", "the address was deleted and cannot be used again"}, []string{"reissue", "still works", "nothing was cancelled"}, ""},
		{"read failed", func(*fleetEnv, sap.Address, *renewFake, *jwt.UserClaims) {
			keyRevokedAt = func(context.Context, config.Config, func(string) string, int, string, revRead) (apply.KeyRevocationTimes, error) {
				return apply.KeyRevocationTimes{}, errors.New("a server did not answer")
			}
		}, []string{"not known whether the old credential still works everywhere", "a server did not answer"}, []string{"nothing was cancelled"}, "renew"},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newFleetEnv(t)
			a := ad("bob")
			h.seed(a)
			f := renewAtProof(t, h, a, false, func(f *renewFake, uc *jwt.UserClaims) { c.during(h, a, f, uc) })
			out, errb, code := h.run("endpoint", "renew", a.String(), "--wait", "0s")
			flat := strings.Join(strings.Fields(errb), " ")
			if code != 1 || out != "" {
				t.Errorf("%d %q %q", code, out, errb)
			}
			for _, w := range c.want {
				if !strings.Contains(flat, w) {
					t.Errorf("no %q in %q", w, errb)
				}
			}
			for _, w := range c.deny {
				if strings.Contains(flat, w) {
					t.Errorf("%q in %q", w, errb)
				}
			}
			if len(f.revokeCalls()) != 0 {
				t.Errorf("revoked: %v", f.revokeCalls())
			}
		})
		t.Run(c.name+", --json", func(t *testing.T) {
			h := newFleetEnv(t)
			a := ad("bob")
			h.seed(a)
			renewAtProof(t, h, a, false, func(f *renewFake, uc *jwt.UserClaims) { c.during(h, a, f, uc) })
			out, errb, code := h.run("endpoint", "renew", a.String(), "--wait", "0s", "--json")
			j := renewFailedJSON(t, out)
			if code != 1 || errb != "" || j["delivered"] != true || j["proved"] != false || j["revoked_at"] != nil {
				t.Errorf("%d %q %q", code, out, errb)
			}
			// what the text says after "error: " and "hint: "
			said := j["error"].(string)
			if hint, ok := j["hint"]; ok {
				said += " hint: " + hint.(string)
			}
			for _, w := range c.want {
				if !strings.Contains(said, w) {
					t.Errorf("no %q in %q", w, out)
				}
			}
			for _, w := range c.deny {
				if strings.Contains(said, w) {
					t.Errorf("%q in %q", w, out)
				}
			}
			var hint any
			if c.hint != "" {
				hint = "mashctl endpoint " + c.hint + " " + a.String()
			}
			if j["hint"] != hint {
				t.Errorf("hint %v, want %v", j["hint"], hint)
			}
		})
	}
}

// renewFailedJSON reads the --json answer of a run that did not finish: the facts, the reason, and the hint if any.
func renewFailedJSON(t *testing.T, out string) map[string]any {
	t.Helper()
	var j map[string]any
	if err := json.Unmarshal([]byte(out), &j); err != nil {
		t.Fatalf("%v: %q", err, out)
	}
	want := []string{"address", "key", "iat", "signed", "delivered", "proved", "revoked_at", "dry_run", "error"}
	if _, ok := j["hint"]; ok {
		want = append(want, "hint")
	}
	if s, _ := j["error"].(string); s == "" || !sameKeys(j, want) {
		t.Fatalf("not the facts with a reason: %q", out)
	}
	return j
}

// When no read of the connections succeeds, the message says why.
func TestEndpointRenewNotProvedNamesTheReadError(t *testing.T) {
	h := newFleetEnv(t)
	a := ad("bob")
	h.seed(a)
	fakeRenew(t, func(int) []apply.ConnzConn { return nil })
	renewOpenProbe = func(config.Config, func(string) string) (connProbe, func(), error) {
		return func(context.Context) (connScan, error) { return connScan{}, errors.New("no reply from the server") }, func() {}, nil
	}
	_, errb, code := h.run("endpoint", "renew", a.String(), "--wait", "0s")
	if flat := strings.Join(strings.Fields(errb), " "); code != 1 || !strings.Contains(flat, "the connections could not be read: no reply from the server") {
		t.Errorf("%d %q", code, errb)
	}
	out, _, _ := h.run("endpoint", "renew", a.String(), "--wait", "0s", "--json")
	if s := renewFailedJSON(t, out)["error"].(string); !strings.Contains(s, "the connections could not be read: no reply from the server") {
		t.Errorf("--json: %q", out)
	}
}

// accountWide is the real resolver, with an account-wide revocation added to every record it reads. The server never
// sees it, so the administrator's credential keeps working.
type accountWide struct {
	apply.Resolver
	t    *testing.T
	keys *ctlkeys.Authority
	at   time.Time
}

func (a accountWide) add(tok string) string {
	c, err := jwt.DecodeAccountClaims(tok)
	if err != nil {
		a.t.Error(err)
		return tok
	}
	if c.Revocations == nil {
		c.Revocations = jwt.RevocationList{}
	}
	c.Revocations.Revoke(jwt.All, a.at)
	op, _, err := a.keys.Operator()
	if err != nil {
		a.t.Error(err)
		return tok
	}
	out, err := c.Encode(op)
	if err != nil {
		a.t.Error(err)
		return tok
	}
	return out
}

func (a accountWide) LookupAll(ctx context.Context, account string, expect int) ([]string, error) {
	toks, err := a.Resolver.LookupAll(ctx, account, expect)
	for i := range toks {
		toks[i] = a.add(toks[i])
	}
	return toks, err
}

func (a accountWide) AppliedAll(ctx context.Context, account string) (map[string]apply.Applied, error) {
	m, err := a.Resolver.AppliedAll(ctx, account)
	for id, v := range m {
		if v.Loaded() {
			v.JWT = a.add(v.JWT)
			m[id] = v
		}
	}
	return m, err
}

// laterAccountWide runs renew on a real server, for an endpoint whose account reads show an account-wide revocation
// dated at the new credential's issue time, from the moment shows says.
func laterAccountWide(t *testing.T, shows func(m *renewTwoMachines, proved bool) bool) (confRan, *renewTwoMachines) {
	t.Helper()
	m := newRenewTwoMachines(t)
	loneServer(t)
	keys := m.keys()
	proved := false
	m.onProof = func() { proved = true }
	prev := keyRevokedAt
	t.Cleanup(func() { keyRevokedAt = prev })
	keyRevokedAt = func(ctx context.Context, cfg config.Config, env func(string) string, servers int, pub string, read revRead) (apply.KeyRevocationTimes, error) {
		if !shows(m, proved) {
			return prev(ctx, cfg, env, servers, pub, read)
		}
		uc, err := jwt.DecodeUserClaims(m.mailed())
		if err != nil {
			return apply.KeyRevocationTimes{}, err
		}
		nc, err := connectSys(cfg, "", env)
		if err != nil {
			return apply.KeyRevocationTimes{}, err
		}
		defer nc.Close()
		r := accountWide{Resolver: accountResolver(nc, servers), t: t, keys: keys, at: time.Unix(uc.IssuedAt, 0)}
		return apply.KeyRevocation(ctx, apply.RevokeParams{Keys: keys, Resolver: r, Servers: servers}, pub)
	}
	return m.w.run("endpoint", "renew", m.addr.String()), m
}

// An account-wide revocation that gets in after the credential is signed never reads as success: seen under the lock it
// stops the push, and one that shows only after the push is found by the read-back.
func TestEndpointRenewAccountWideRevocationAfterSigning(t *testing.T) {
	for _, c := range []struct {
		name   string
		shows  func(m *renewTwoMachines, proved bool) bool
		want   string
		pushes int
	}{
		{"before the push", func(_ *renewTwoMachines, proved bool) bool { return proved }, "so this run cancelled nothing", 0},
		{"after the push", func(m *renewTwoMachines, _ bool) bool { return m.pushes > 0 }, "so the new one is refused there", 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			r, m := laterAccountWide(t, c.shows)
			flat := strings.Join(strings.Fields(r.errs), " ")
			if r.code != 1 || r.out != "" || !strings.Contains(flat, c.want) || m.pushes != c.pushes ||
				!strings.Contains(flat, "hint: mashctl endpoint reissue "+m.addr.String()) {
				t.Errorf("%d %q %q, %d pushes", r.code, r.out, r.errs, m.pushes)
			}
		})
	}
}

// slowCopy is the real resolver plus, while on says so, one more stored copy that only a lookup over the full window
// collects: a slow server's, which the quick lookup has enough replies without.
type slowCopy struct {
	apply.Resolver
	copy   string
	on     func() bool
	pushes *int
}

func (s slowCopy) LookupAll(ctx context.Context, account string, expect int) ([]string, error) {
	toks, err := s.Resolver.LookupAll(ctx, account, expect)
	if expect == apply.LookupFullWindow && s.on() {
		toks = append(toks, s.copy)
	}
	return toks, err
}

func (s slowCopy) Push(ctx context.Context, tok string, names []string) ([]apply.ServerAck, error) {
	*s.pushes++ // a push overwrites the slow server's copy
	return s.Resolver.Push(ctx, tok, names)
}

// The read under the lock is quick and can miss the one copy that revokes the key later than the new credential. The
// revocation write reads every copy, so it pushes nothing and the run fails: without that the push would overwrite the
// revocation and the run would report success.
func TestEndpointRenewLockedReadMissesASlowCopy(t *testing.T) {
	realWindows(t)
	m := newRenewTwoMachines(t)
	loneServer(t)
	keys := m.keys()
	env := func(k string) string { return m.w.a.env[k] }
	cfg, err := loadCtlConfig(env, config.LookupFromFunc(env), true)
	if err != nil {
		t.Fatal(err)
	}
	old, err := jwt.DecodeUserClaims(m.old)
	if err != nil {
		t.Fatal(err)
	}
	nc, err := connectSys(cfg, "", env)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(nc.Close)
	real := accountResolver(nc, serverCount(cfg))
	// The slow server's copy is the record of now with a revocation of the key; the servers then get a newer record.
	_, acct, err := keys.Account()
	if err != nil {
		t.Fatal(err)
	}
	toks, err := real.LookupAll(context.Background(), acct, apply.LookupFullWindow)
	if err != nil || len(toks) == 0 {
		t.Fatal(toks, err)
	}
	claims, err := jwt.DecodeAccountClaims(toks[0])
	if err != nil {
		t.Fatal(err)
	}
	if claims.Revocations == nil {
		claims.Revocations = jwt.RevocationList{}
	}
	held := time.Now().Add(time.Hour).Truncate(time.Second)
	claims.Revocations.Revoke(old.Subject, held)
	op, _, err := keys.Operator()
	if err != nil {
		t.Fatal(err)
	}
	slow, err := claims.Encode(op)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(1100 * time.Millisecond) // an issue time is in whole seconds
	other, err := nkeys.CreateUser()
	if err != nil {
		t.Fatal(err)
	}
	otherPub, err := other.PublicKey()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := apply.RevokeUsers(context.Background(), apply.RevokeParams{Keys: keys, Resolver: real, Servers: serverCount(cfg)}, []string{otherPub}); err != nil {
		t.Fatal(err)
	}

	proved, pushes := false, 0
	m.onProof = func() { proved = true }
	r := slowCopy{Resolver: real, copy: slow, on: func() bool { return proved && pushes == 0 }, pushes: &pushes}
	prevAt, prevPush := keyRevokedAt, revokeUsersAt
	t.Cleanup(func() { keyRevokedAt, revokeUsersAt = prevAt, prevPush })
	keyRevokedAt = func(ctx context.Context, _ config.Config, _ func(string) string, servers int, pub string, read revRead) (apply.KeyRevocationTimes, error) {
		p := apply.RevokeParams{Keys: keys, Resolver: r, Servers: servers}
		if read == revReadQuick {
			return apply.KeyRevocationQuick(ctx, p, pub)
		}
		return apply.KeyRevocation(ctx, p, pub)
	}
	revokeUsersAt = func(ctx context.Context, _ config.Config, _ func(string) string, servers int, at map[string]time.Time, _ io.Writer, _ func(context.Context) error) (int, error) {
		res, err := apply.RevokeUsers(ctx, apply.RevokeParams{Keys: keys, Resolver: r, Servers: servers, At: at}, []string{old.Subject})
		return res.Acked, err
	}
	got := m.w.run("endpoint", "renew", m.addr.String())
	flat := strings.Join(strings.Fields(got.errs), " ")
	if got.code != 1 || got.out != "" || pushes != 0 || strings.Contains(got.errs, "Renewed") ||
		!strings.Contains(flat, "a server holds a later revocation of its key, dated "+held.UTC().Format(time.RFC3339)) ||
		!strings.Contains(flat, "nothing was pushed") || !strings.Contains(flat, "hint: mashctl endpoint reissue "+m.addr.String()) {
		t.Errorf("%d %q %q, %d pushes", got.code, got.out, got.errs, pushes)
	}
}

// Only the read under the endpoint's name lock before the push is quick.
func TestEndpointRenewOnlyTheLockedReadIsQuick(t *testing.T) {
	for _, c := range []struct {
		name   string
		proved bool
		want   []revRead
	}{
		// before the lock, under it before signing, under it before the push, the read-back
		{"renewed", true, []revRead{revReadFull, revReadFull, revReadQuick, revReadFull}},
		// before the lock, under it before signing, after the wait ended
		{"not proved", false, []revRead{revReadFull, revReadFull, revReadFull}},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newFleetEnv(t)
			a := ad("bob")
			h.seed(a)
			renewAtProof(t, h, a, c.proved, func(*renewFake, *jwt.UserClaims) {})
			var reads []revRead
			prev := keyRevokedAt
			keyRevokedAt = func(ctx context.Context, cfg config.Config, env func(string) string, n int, k string, read revRead) (apply.KeyRevocationTimes, error) {
				reads = append(reads, read)
				return prev(ctx, cfg, env, n, k, read)
			}
			h.run("endpoint", "renew", a.String(), "--wait", "0s")
			if !slices.Equal(reads, c.want) {
				t.Errorf("reads %v, want %v", reads, c.want)
			}
		})
	}
}

// The real read behind keyRevokedAt takes the full window only when asked to.
func TestKeyRevokedAtReadWindow(t *testing.T) {
	realWindows(t)
	m := newRenewTwoMachines(t)
	env := func(k string) string { return m.w.a.env[k] }
	cfg, err := loadCtlConfig(env, config.LookupFromFunc(env), true)
	if err != nil {
		t.Fatal(err)
	}
	old, err := jwt.DecodeUserClaims(m.old)
	if err != nil {
		t.Fatal(err)
	}
	took := func(read revRead) time.Duration {
		start := time.Now()
		if _, err := keyRevokedAt(context.Background(), cfg, env, serverCount(cfg), old.Subject, read); err != nil {
			t.Fatal(err)
		}
		return time.Since(start)
	}
	// Both reads ping the servers first; only the full one then waits its 5 s window.
	quick, full := took(revReadQuick), took(revReadFull)
	if full-quick < 3*time.Second {
		t.Errorf("quick read %v, full read %v", quick, full)
	}
}

// renewUnderAccountWide runs renew on a real server, for an endpoint whose account reads show an account-wide
// revocation at the time at gives for the endpoint's newest issue time.
func renewUnderAccountWide(t *testing.T, at func(issued time.Time) time.Time) (confRan, int) {
	t.Helper()
	m := newRenewTwoMachines(t)
	loneServer(t)
	env := func(k string) string { return m.w.a.env[k] }
	cfg, err := loadCtlConfig(env, config.LookupFromFunc(env), true)
	if err != nil {
		t.Fatal(err)
	}
	keys, _, err := epAccountOf(cfg, env)
	if err != nil {
		t.Fatal(err)
	}
	uc, err := jwt.DecodeUserClaims(m.old)
	if err != nil {
		t.Fatal(err)
	}
	all := at(time.Unix(uc.IssuedAt, 0))
	prev := keyRevokedAt
	t.Cleanup(func() { keyRevokedAt = prev })
	keyRevokedAt = func(ctx context.Context, cfg config.Config, env func(string) string, servers int, pub string, _ revRead) (apply.KeyRevocationTimes, error) {
		nc, err := connectSys(cfg, "", env)
		if err != nil {
			return apply.KeyRevocationTimes{}, err
		}
		defer nc.Close()
		r := accountWide{Resolver: accountResolver(nc, servers), t: t, keys: keys, at: all}
		return apply.KeyRevocation(ctx, apply.RevokeParams{Keys: keys, Resolver: r, Servers: servers}, pub)
	}
	ran := m.w.run("endpoint", "renew", m.addr.String())
	return ran, m.pushes
}

func TestEndpointRenewRefusesAccountWideRevocation(t *testing.T) {
	for name, after := range map[string]time.Duration{"at the issue time": 0, "after it": time.Hour} {
		t.Run(name, func(t *testing.T) {
			r, pushes := renewUnderAccountWide(t, func(issued time.Time) time.Time { return issued.Add(after) })
			flat := strings.Join(strings.Fields(r.errs), " ")
			if r.code != 1 || r.out != "" || !strings.Contains(flat, "the key was revoked") || !strings.Contains(flat, "nothing was changed") || pushes != 0 {
				t.Errorf("%d %q %q, %d pushes", r.code, r.out, r.errs, pushes)
			}
		})
	}
}

func TestEndpointRenewAfterAnOlderAccountWideRevocation(t *testing.T) {
	r, pushes := renewUnderAccountWide(t, func(issued time.Time) time.Time { return issued.Add(-time.Hour) })
	if r.code != 0 || pushes != 1 {
		t.Fatalf("%d %q %q, %d pushes", r.code, r.out, r.errs, pushes)
	}
}

func TestEndpointRenewNoInbox(t *testing.T) {
	h := newFleetEnv(t)
	a := ad("bob")
	h.seed(a)
	f := fakeRenew(t, func(int) []apply.ConnzConn { return nil })
	pub := userOf(t, h, a)
	js, err := jetstream.New(h.e.Conn(t, h.e.AdminCreds))
	if err != nil {
		t.Fatal(err)
	}
	if err := js.DeleteStream(context.Background(), a.InboxStream()); err != nil {
		t.Fatal(err)
	}
	revisions := func() int {
		times, _, err := h.adminOf().IssuedHistoryByKey(context.Background(), pub)
		if err != nil {
			t.Fatal(err)
		}
		return times.Revisions
	}
	before := revisions()
	want := "error: " + a.String() + " has no inbox\nhint: mashctl doctor\n"
	for _, extra := range [][]string{{"--dry-run"}, nil} {
		out, errb, code := h.run(append([]string{"endpoint", "renew", a.String(), "--wait", "0s"}, extra...)...)
		if code != 1 || out != "" || !strings.HasSuffix(errb, want) {
			t.Errorf("%v: %d %q %q", extra, code, out, errb)
		}
		if n := revisions(); n != before {
			t.Errorf("%v: %d issue revisions, was %d", extra, n, before)
		}
	}
	if len(f.revokeCalls()) != 0 {
		t.Errorf("revoked %v", f.revokeCalls())
	}
}
