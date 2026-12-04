package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/nats-io/jwt/v2"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/bogworks/mash/internal/apply"
	"github.com/bogworks/mash/internal/config"
	"github.com/bogworks/mash/internal/sap"
	"github.com/bogworks/mash/internal/store"
)

// resignFake holds what the fakes of resign saw. The seams are the system-account reads (connections, the account's
// revocations) and the revocation write; the signing, the issue record and the mail go through the real server.
type resignFake struct {
	mu      sync.Mutex
	revokes []map[string]time.Time
	reads   int
	conns   func(read int) []apply.ConnzConn
	revoked map[string]time.Time // what keyRevokedAt reports, by key
	lagging map[string]bool      // keys one server's copy does not revoke yet
}

func (f *resignFake) revokeCalls() []map[string]time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]map[string]time.Time(nil), f.revokes...)
}

// fakeResign replaces the probe, the revocation write and the account's revocation read. conns says what is connected
// on the (one) server at read number n, counted from 1.
func fakeResign(t *testing.T, conns func(read int) []apply.ConnzConn) *resignFake {
	t.Helper()
	f := &resignFake{conns: conns, revoked: map[string]time.Time{}, lagging: map[string]bool{}}
	prevProbe, prevAt, prevGet, prevPoll := resignOpenProbe, revokeUsersAt, keyRevokedAt, resignPoll
	resignPoll = 5 * time.Millisecond
	resignOpenProbe = func(config.Config, func(string) string) (connProbe, func(), error) {
		return func(context.Context) (connScan, error) {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.reads++
			return connScan{Conns: []apply.ConnzServer{{Name: "s1", Conns: f.conns(f.reads)}}}, nil
		}, func() {}, nil
	}
	revokeUsersAt = func(_ context.Context, _ config.Config, _ func(string) string, _ int, at map[string]time.Time, _ io.Writer) (int, error) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.revokes = append(f.revokes, at)
		for k, v := range at {
			f.revoked[k] = v
			delete(f.lagging, k)
		}
		return 1, nil
	}
	keyRevokedAt = func(_ context.Context, _ config.Config, _ func(string) string, _ int, pub string) (apply.KeyRevocationTimes, error) {
		f.mu.Lock()
		defer f.mu.Unlock()
		at, ok := f.revoked[pub]
		if !ok {
			return apply.KeyRevocationTimes{}, nil
		}
		if f.lagging[pub] {
			return apply.KeyRevocationTimes{Latest: at, Any: true}, nil
		}
		return apply.KeyRevocationTimes{Latest: at, Earliest: at, Any: true, All: true}, nil
	}
	t.Cleanup(func() {
		resignOpenProbe, revokeUsersAt, keyRevokedAt, resignPoll = prevProbe, prevAt, prevGet, prevPoll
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

func TestEndpointResignHappyPath(t *testing.T) {
	h := newFleetEnv(t)
	a := ad("bob")
	h.seed(a)
	pub := userOf(t, h, a)
	// the endpoint connects with the new credential as soon as the verb has sent it: it is in the inbox by read 1
	f := fakeResign(t, func(int) []apply.ConnzConn {
		msgs := h.inboxMessages(a)
		if len(msgs) == 0 {
			return nil
		}
		uc, err := jwt.DecodeUserClaims(string(msgs[len(msgs)-1].Data))
		if err != nil {
			t.Error(err)
			return nil
		}
		// the record was written before the mail was sent
		return []apply.ConnzConn{connOf(uc)}
	})
	out, errb, code := h.run("endpoint", "resign", a.String(), "--json")
	if code != 0 || errb != "" {
		t.Fatalf("resign: %d %q %q", code, out, errb)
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
	// the issue record holds the new credential, marked as a re-sign
	rec, found, err := h.adminOf().IssuedByKey(context.Background(), pub)
	if err != nil || !found || rec.IssuedAt != time.Unix(uc.IssuedAt, 0).UTC().Format(time.RFC3339) || len(rec.Tags) != 1 || rec.Tags[0] != resignTag {
		t.Errorf("record %+v %v %v", rec, found, err)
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
	h2out, _, code := h.run("endpoint", "resign", a.String(), "--again")
	if code != 0 || !strings.HasPrefix(h2out, "Re-signed "+a.String()) {
		t.Errorf("text: %d %q", code, h2out)
	}
}

// The local lock is held while the credential is signed and sent, not while the verb waits for proof: the endpoint
// takes the same lock to swap its creds file, and a solo developer's endpoint shares the config directory.
func TestEndpointResignLockNotHeldDuringProofWait(t *testing.T) {
	h := newFleetEnv(t)
	a := ad("bob")
	h.seed(a) // the creds file is in the config dir, as in a solo setup
	lockPath := h.creds(a) + ".lock"
	probed := 0
	fakeResign(t, func(int) []apply.ConnzConn {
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
	if out, errb, code := h.run("endpoint", "resign", a.String()); code != 0 {
		t.Fatalf("resign: %d %q %q", code, out, errb)
	}
	if probed == 0 {
		t.Fatal("the probe never ran")
	}
}

// resign is a standing operation: a second run after the first one's cancellation signs a fresh credential.
func TestEndpointResignTwiceInARow(t *testing.T) {
	h := newFleetEnv(t)
	a := ad("bob")
	h.seed(a)
	pub := userOf(t, h, a)
	f := fakeResign(t, func(int) []apply.ConnzConn {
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
		out, errb, code := h.run("endpoint", "resign", a.String(), "--json")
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

func TestEndpointResignNotProved(t *testing.T) {
	h := newFleetEnv(t)
	a := ad("bob")
	h.seed(a)
	pub := userOf(t, h, a)
	// connected, with the OLD credential: same key, same issuer, older iat
	old, _ := h.credsClaims(a)
	f := fakeResign(t, func(int) []apply.ConnzConn { return []apply.ConnzConn{connOf(old)} })
	out, errb, code := h.run("endpoint", "resign", a.String(), "--wait", "1s")
	if code == 0 || out != "" {
		t.Fatalf("resign: %d %q %q", code, out, errb)
	}
	if flat := strings.Join(strings.Fields(errb), " "); !strings.Contains(flat, "nothing was cancelled and the old credential still works") || !strings.Contains(flat, "hint: mashctl endpoint resign "+a.String()) {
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
	out, _, code = h.run("endpoint", "resign", a.String(), "--wait", "0s", "--again", "--json")
	var j map[string]any
	if code != 1 || json.Unmarshal([]byte(out), &j) != nil || j["delivered"] != true || j["proved"] != false || j["revoked_at"] != nil {
		t.Errorf("json: %d %q", code, out)
	}
}

func TestEndpointResignRerunAfterConnect(t *testing.T) {
	h := newFleetEnv(t)
	a := ad("bob")
	h.seed(a)
	pub := userOf(t, h, a)
	var connected struct {
		sync.Mutex
		on bool
	}
	f := fakeResign(t, func(int) []apply.ConnzConn {
		connected.Lock()
		defer connected.Unlock()
		if !connected.on {
			return nil
		}
		msgs := h.inboxMessages(a)
		uc, _ := jwt.DecodeUserClaims(string(msgs[len(msgs)-1].Data))
		return []apply.ConnzConn{connOf(uc)}
	})
	if _, _, code := h.run("endpoint", "resign", a.String(), "--wait", "0s"); code == 0 {
		t.Fatal("first run proved")
	}
	_, first := h.theMessage(a)
	// a dry run sees the pending credential
	if out, _, code := h.run("endpoint", "resign", a.String(), "--dry-run"); code != 0 || !strings.Contains(out, "Would finish") {
		t.Errorf("dry run: %d %q", code, out)
	}
	connected.Lock()
	connected.on = true
	connected.Unlock()
	out, errb, code := h.run("endpoint", "resign", a.String(), "--json")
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
	if _, _, code := h.run("endpoint", "resign", a.String(), "--wait", "0s"); code == 0 {
		t.Fatal("run after the finish proved with nothing connected anew")
	}
	if n := len(h.inboxMessages(a)); n != 2 {
		t.Errorf("inbox holds %d messages, want a fresh credential (2)", n)
	}
}

// recordUnsent writes a re-sign entry to the issue record of a, as a run does before it sends the mail, and sends
// nothing: the process stopped between the two. The stream does not allow deleting a message, so this stands for a mail
// that is gone from the inbox as well.
func (h *fleetEnv) recordUnsent(a sap.Address, pub string) int64 {
	h.t.Helper()
	at := time.Now().Add(time.Second).Truncate(time.Second)
	rec := store.Issued{PublicKey: pub, Address: a.Flat(), Owner: a.Owner, Kind: store.IssuedEndpoint,
		Tags: []string{resignTag}, Purpose: store.PurposeIssue, IssuedAt: at.UTC().Format(time.RFC3339)}
	if err := h.adminOf().RecordIssuedChecked(context.Background(), rec); err != nil {
		h.t.Fatal(err)
	}
	return at.Unix()
}

// A pending credential whose mail is not in the inbox is signed and sent again: waiting for it would never end.
func TestEndpointResignRerunMailAbsent(t *testing.T) {
	h := newFleetEnv(t)
	a := ad("bob")
	h.seed(a)
	pub := userOf(t, h, a)
	var connected struct {
		sync.Mutex
		on bool
	}
	f := fakeResign(t, func(int) []apply.ConnzConn {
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
	if out, _, code := h.run("endpoint", "resign", a.String(), "--dry-run"); code != 0 || strings.Contains(out, "Would finish") {
		t.Errorf("dry run: %d %q", code, out)
	}
	connected.Lock()
	connected.on = true
	connected.Unlock()
	out, errb, code := h.run("endpoint", "resign", a.String(), "--json")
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

// A history whose entries carry max_issued_at has no cap for resign: from one short of the cap to past it, a run still
// signs, and every entry written keeps carrying the key's newest issue time.
func TestEndpointResignCoveredHistoryPastTheCap(t *testing.T) {
	h := newFleetEnv(t)
	a := ad("bob")
	h.seed(a)
	pub := userOf(t, h, a)
	fakeResign(t, func(int) []apply.ConnzConn { return nil })
	h.fillHistory(a, pub)
	for i := 1; i <= 3; i++ {
		_, errb, _ := h.run("endpoint", "resign", a.String(), "--wait", "0s", "--again")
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
func TestEndpointResignPendingRerunAtHistoryCap(t *testing.T) {
	h := newFleetEnv(t)
	a := ad("bob")
	h.seed(a)
	pub := userOf(t, h, a)
	var connected struct {
		sync.Mutex
		on bool
	}
	f := fakeResign(t, func(int) []apply.ConnzConn {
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
	if _, _, code := h.run("endpoint", "resign", a.String(), "--wait", "0s"); code == 0 {
		t.Fatal("first run proved")
	}
	_, first := h.theMessage(a)
	connected.Lock()
	connected.on = true
	connected.Unlock()
	out, errb, code := h.run("endpoint", "resign", a.String(), "--json")
	var j map[string]any
	if code != 0 || json.Unmarshal([]byte(out), &j) != nil || j["signed"] != false || j["proved"] != true || j["iat"] != float64(first.IssuedAt) {
		t.Fatalf("pending rerun at the cap: %d %q %q", code, out, errb)
	}
	calls := f.revokeCalls()
	if len(calls) != 1 || !calls[0][pub].Equal(time.Unix(first.IssuedAt-1, 0)) {
		t.Errorf("revocations %v", calls)
	}
}

// A pending rerun names the issuer of the mail the inbox holds: a connection with the key and the pending iat under
// another issuer is not proof, and nothing is cancelled.
func TestEndpointResignPendingRerunForeignIssuerIsNotProof(t *testing.T) {
	h := newFleetEnv(t)
	a := ad("bob")
	h.seed(a)
	var connected struct {
		sync.Mutex
		on bool
	}
	f := fakeResign(t, func(int) []apply.ConnzConn {
		connected.Lock()
		defer connected.Unlock()
		if !connected.on {
			return nil
		}
		_, uc := h.theMessage(a)
		return []apply.ConnzConn{{Key: uc.Subject, IssuerKey: "AOTHERSIGNINGKEY", IssuedAt: uc.IssuedAt}}
	})
	if _, _, code := h.run("endpoint", "resign", a.String(), "--wait", "0s"); code == 0 {
		t.Fatal("first run proved")
	}
	connected.Lock()
	connected.on = true
	connected.Unlock()
	out, errb, code := h.run("endpoint", "resign", a.String(), "--wait", "0s")
	if code == 0 || !strings.Contains(out+errb, "has not been seen using the new credential") {
		t.Fatalf("rerun: %d %q %q", code, out, errb)
	}
	if calls := f.revokeCalls(); len(calls) != 0 {
		t.Errorf("revocations %v, want none", calls)
	}
	if n := len(h.inboxMessages(a)); n != 1 {
		t.Errorf("inbox holds %d messages: a second credential was sent", n)
	}
}

// A pending rerun whose connection carries the issuer of the mailed credential is proved, and the old one is cancelled.
func TestEndpointResignPendingRerunRightIssuerIsProof(t *testing.T) {
	h := newFleetEnv(t)
	a := ad("bob")
	h.seed(a)
	pub := userOf(t, h, a)
	var connected struct {
		sync.Mutex
		on bool
	}
	f := fakeResign(t, func(int) []apply.ConnzConn {
		connected.Lock()
		defer connected.Unlock()
		if !connected.on {
			return nil
		}
		_, uc := h.theMessage(a)
		return []apply.ConnzConn{connOf(uc)}
	})
	if _, _, code := h.run("endpoint", "resign", a.String(), "--wait", "0s"); code == 0 {
		t.Fatal("first run proved")
	}
	_, first := h.theMessage(a)
	connected.Lock()
	connected.on = true
	connected.Unlock()
	if out, errb, code := h.run("endpoint", "resign", a.String()); code != 0 {
		t.Fatalf("rerun: %d %q %q", code, out, errb)
	}
	calls := f.revokeCalls()
	if len(calls) != 1 || !calls[0][pub].Equal(time.Unix(first.IssuedAt-1, 0)) {
		t.Errorf("revocations %v", calls)
	}
}

// A pending delivery that is not the credential of this key at the recorded time (a message with the same id and header
// and another body) is not waited for: the run signs anew.
func TestEndpointResignPendingDeliveryNotTheCredentialSignsAnew(t *testing.T) {
	for name, body := range map[string]string{"not a JWT": "not a credential", "empty": ""} {
		t.Run(name, func(t *testing.T) {
			h := newFleetEnv(t)
			a := ad("bob")
			h.seed(a)
			pub := userOf(t, h, a)
			iat := h.recordUnsent(a, pub)
			hdr := nats.Header{}
			hdr.Set(resignCredentialHeader, resignCredentialVersion)
			hdr.Set(resignKindHeader, resignKindFYI)
			hdr.Set(jetstream.MsgIDHeader, "credential-"+pub+"-"+strconv.FormatInt(iat, 10))
			if _, err := h.adminOf().PublishMail(context.Background(), a, hdr, []byte(body)); err != nil {
				t.Fatal(err)
			}
			f := fakeResign(t, func(int) []apply.ConnzConn {
				msgs := h.inboxMessages(a)
				if len(msgs) < 2 {
					return nil
				}
				uc, _ := jwt.DecodeUserClaims(string(msgs[len(msgs)-1].Data))
				return []apply.ConnzConn{connOf(uc)}
			})
			if out, _, code := h.run("endpoint", "resign", a.String(), "--dry-run"); code != 0 || strings.Contains(out, "Would finish") {
				t.Errorf("dry run: %d %q", code, out)
			}
			out, errb, code := h.run("endpoint", "resign", a.String(), "--json")
			var j map[string]any
			if code != 0 || json.Unmarshal([]byte(out), &j) != nil || j["signed"] != true || j["proved"] != true {
				t.Fatalf("run: %d %q %q", code, out, errb)
			}
			if n := len(h.inboxMessages(a)); n != 2 {
				t.Errorf("inbox holds %d messages, want the forged one and a new credential", n)
			}
			if calls := f.revokeCalls(); len(calls) != 1 || calls[0][pub].Unix() <= iat-1 {
				t.Errorf("revocations %v, want one after the new credential", calls)
			}
		})
	}
}

// After a partial revocation push (one server holds the cancellation, one lags) the pending credential is not covered:
// the rerun waits for it and pushes the revocation again instead of signing anew. When every server holds the
// revocation the credential is covered and the rerun signs anew.
func TestEndpointResignPartialRevocationKeepsPending(t *testing.T) {
	h := newFleetEnv(t)
	a := ad("bob")
	h.seed(a)
	pub := userOf(t, h, a)
	var connected struct {
		sync.Mutex
		on bool
	}
	f := fakeResign(t, func(int) []apply.ConnzConn {
		connected.Lock()
		defer connected.Unlock()
		if !connected.on {
			return nil
		}
		_, uc := h.theMessage(a)
		return []apply.ConnzConn{connOf(uc)}
	})
	if _, _, code := h.run("endpoint", "resign", a.String(), "--wait", "0s"); code == 0 {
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
	out, errb, code := h.run("endpoint", "resign", a.String(), "--json")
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

func TestEndpointResignEveryServerRevokedCoversPending(t *testing.T) {
	h := newFleetEnv(t)
	a := ad("bob")
	h.seed(a)
	pub := userOf(t, h, a)
	f := fakeResign(t, func(int) []apply.ConnzConn { return nil })
	if _, _, code := h.run("endpoint", "resign", a.String(), "--wait", "0s"); code == 0 {
		t.Fatal("first run proved")
	}
	_, first := h.theMessage(a)
	f.mu.Lock()
	f.revoked[pub] = time.Unix(first.IssuedAt-1, 0)
	f.mu.Unlock()
	h.run("endpoint", "resign", a.String(), "--wait", "0s")
	if n := len(h.inboxMessages(a)); n != 2 {
		t.Errorf("inbox holds %d messages, want a new credential beside the covered one", n)
	}
}

func TestEndpointResignIatFloor(t *testing.T) {
	h := newFleetEnv(t)
	a := ad("bob")
	h.seed(a)
	pub := userOf(t, h, a)
	fakeResign(t, func(int) []apply.ConnzConn { return nil })
	// an issue record entry dated now, and an account revocation dated one second on: the new iat is strictly later
	// than both
	now := time.Now().Truncate(time.Second)
	rec := store.Issued{PublicKey: pub, Address: a.Flat(), Owner: a.Owner, Kind: store.IssuedEndpoint, Tags: []string{}, Purpose: store.PurposeIssue,
		IssuedAt: now.UTC().Format(time.RFC3339)}
	if err := h.adminOf().RecordIssuedChecked(context.Background(), rec); err != nil {
		t.Fatal(err)
	}
	revAt := now.Add(time.Second)
	keyRevokedAt = func(context.Context, config.Config, func(string) string, int, string) (apply.KeyRevocationTimes, error) {
		return apply.KeyRevocationTimes{Latest: revAt, Earliest: revAt, Any: true, All: true}, nil
	}
	if _, _, code := h.run("endpoint", "resign", a.String(), "--wait", "0s"); code != 1 {
		t.Fatalf("run: %d", code)
	}
	_, uc := h.theMessage(a)
	if uc.IssuedAt <= revAt.Unix() {
		t.Errorf("iat %d is not after the revocation %d", uc.IssuedAt, revAt.Unix())
	}
	if time.Now().Unix() < revAt.Unix()+1 {
		t.Errorf("returned before the clock passed the floor")
	}
}

func TestEndpointResignFloorInTheFuture(t *testing.T) {
	h := newFleetEnv(t)
	a := ad("bob")
	h.seed(a)
	fakeResign(t, func(int) []apply.ConnzConn { return nil })
	rec := store.Issued{PublicKey: userOf(t, h, a), Address: a.Flat(), Owner: a.Owner, Kind: store.IssuedEndpoint, Tags: []string{}, Purpose: store.PurposeIssue,
		IssuedAt: time.Now().Add(time.Hour).UTC().Format(time.RFC3339)}
	if err := h.adminOf().RecordIssuedChecked(context.Background(), rec); err != nil {
		t.Fatal(err)
	}
	_, errb, code := h.run("endpoint", "resign", a.String())
	if code == 0 || !strings.Contains(errb, "in the future") || !strings.Contains(errb, "nothing was changed") {
		t.Errorf("%d %q", code, errb)
	}
	if n := len(h.inboxMessages(a)); n != 0 {
		t.Errorf("mail sent")
	}
}

func TestEndpointResignOldCredentialIsNotProof(t *testing.T) {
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
	// an empty issuer (resign always names one) matches any: key and iat decide
	if !connectedWith(sc, "UKEY", "", 100) || connectedWith(sc, "UKEY", "", 98) || connectedWith(sc, "UNONE", "", 100) {
		t.Error("an empty issuer must match any issuer by key and iat")
	}
}

func TestEndpointResignRefusals(t *testing.T) {
	h := newFleetEnv(t)
	f := fakeResign(t, func(int) []apply.ConnzConn { return nil })
	refused := func(name string, a sap.Address, want string) {
		t.Helper()
		out, errb, code := h.run("endpoint", "resign", a.String(), "--wait", "0s")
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
}

func TestEndpointResignArgs(t *testing.T) {
	h := newFleetEnv(t)
	for _, args := range [][]string{{"endpoint", "resign"}, {"endpoint", "resign", "x"}, {"endpoint", "resign", ad("a").String(), "--wait", "soon"},
		{"endpoint", "resign", ad("a").String(), "--wait", "2h"}, {"endpoint", "resign", ad("a").String(), "--out", "f"}} {
		if so, se, code := h.run(args...); code != 2 || so != "" || !strings.HasPrefix(se, "error: ") {
			t.Errorf("%v: %d %q %q", args, code, so, se)
		}
	}
	in, err := parseEpInput(endpointResignSpec, []string{ad("a").String(), "--wait", "90"})
	if err != nil || in.wait != 90*time.Second {
		t.Errorf("bare number: %+v %v", in, err)
	}
	if in, err = parseEpInput(endpointResignSpec, []string{ad("a").String()}); err != nil || in.wait != defaultResignWait {
		t.Errorf("default: %+v %v", in, err)
	}
}

// confFakeResign fakes the system-account reads of resign in a conformance world. With connected, the endpoint is seen
// using the newest credential in its inbox; without, nothing is connected.
func confFakeResign(t *testing.T, w *confWorld, addr string, connected bool) {
	t.Helper()
	a, err := sap.ParseAddress(addr)
	if err != nil {
		t.Fatal(err)
	}
	fakeResign(t, func(int) []apply.ConnzConn {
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

// resignConnectedFake is fakeResign for an endpoint that connects with the new credential as soon as it is in the
// inbox.
func resignConnectedFake(t *testing.T, h *fleetEnv, a sap.Address) *resignFake {
	t.Helper()
	return fakeResign(t, func(int) []apply.ConnzConn {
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

func TestEndpointResignRevocationAtOrAfterNewCredentialFails(t *testing.T) {
	h := newFleetEnv(t)
	a := ad("bob")
	h.seed(a)
	pub := userOf(t, h, a)
	f := resignConnectedFake(t, h, a)
	prev := keyRevokedAt
	// before the run's own revocation nothing is revoked; after it, one server still holds a revocation at the new
	// credential's iat, which the revocation write did not lower
	keyRevokedAt = func(ctx context.Context, cfg config.Config, env func(string) string, n int, k string) (apply.KeyRevocationTimes, error) {
		calls := f.revokeCalls()
		if len(calls) == 0 {
			return prev(ctx, cfg, env, n, k)
		}
		at := calls[0][pub].Add(time.Second)
		return apply.KeyRevocationTimes{Latest: at, Earliest: calls[0][pub], Any: true}, nil
	}
	out, errb, code := h.run("endpoint", "resign", a.String())
	_, uc := h.theMessage(a)
	want := time.Unix(uc.IssuedAt, 0).UTC().Format(time.RFC3339)
	flat := strings.Join(strings.Fields(errb), " ")
	if code != 1 || out != "" || !strings.Contains(flat, "dated "+want) || !strings.Contains(flat, "the new one is refused there") ||
		!strings.Contains(errb, "mashctl endpoint resign "+a.String()+" --again") {
		t.Errorf("%d %q %q", code, out, errb)
	}
	if strings.Contains(out+errb, "Re-signed") {
		t.Errorf("success reported: %q %q", out, errb)
	}
}

func TestEndpointResignRevocationReadBackFailureFails(t *testing.T) {
	h := newFleetEnv(t)
	a := ad("bob")
	h.seed(a)
	f := resignConnectedFake(t, h, a)
	prev := keyRevokedAt
	keyRevokedAt = func(ctx context.Context, cfg config.Config, env func(string) string, n int, k string) (apply.KeyRevocationTimes, error) {
		if len(f.revokeCalls()) == 0 {
			return prev(ctx, cfg, env, n, k)
		}
		return apply.KeyRevocationTimes{}, errors.New("a server did not answer")
	}
	out, errb, code := h.run("endpoint", "resign", a.String())
	if code != 1 || out != "" || !strings.Contains(strings.Join(strings.Fields(errb), " "), "cannot be confirmed") || !strings.Contains(errb, "a server did not answer") {
		t.Errorf("%d %q %q", code, out, errb)
	}
}

func TestEndpointResignRevocationJustBeforeNewCredentialSucceeds(t *testing.T) {
	h := newFleetEnv(t)
	a := ad("bob")
	h.seed(a)
	resignConnectedFake(t, h, a)
	out, errb, code := h.run("endpoint", "resign", a.String())
	if code != 0 || !strings.Contains(out, "Re-signed") || errb != "" {
		t.Errorf("%d %q %q", code, out, errb)
	}
}
