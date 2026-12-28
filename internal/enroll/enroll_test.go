package enroll_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nats-io/jwt/v2"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/nats-io/nkeys"

	"github.com/bogworks/mash/internal/admin"
	"github.com/bogworks/mash/internal/ctlkeys"
	"github.com/bogworks/mash/internal/enroll"
	"github.com/bogworks/mash/internal/natsauth"
	"github.com/bogworks/mash/internal/sap"
	"github.com/bogworks/mash/internal/store"
	"github.com/bogworks/mash/internal/testenv"
)

type env struct {
	t       *testing.T
	e       *testenv.Env
	adm     *admin.Admin
	d       enroll.Deps
	revoked []string
}

func newEnv(t *testing.T) *env {
	t.Helper()
	e := testenv.Start(t)
	ka, err := ctlkeys.Open(filepath.Join(t.TempDir(), "keys"), "")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := ka.ImportAccount(e.AccountSeed); err != nil {
		t.Fatal(err)
	}
	adm, err := admin.New(e.Conn(t, e.AdminCreds), e.Owner, e.AccountKey())
	if err != nil {
		t.Fatal(err)
	}
	if err := adm.Init(context.Background()); err != nil {
		t.Fatal(err)
	}
	h := &env{t: t, e: e, adm: adm}
	h.d = enroll.Deps{Keys: ka, Admin: adm, Account: e.Account, Revoke: func(_ context.Context, _ admin.NameLock, u string) error {
		h.revoked = append(h.revoked, u)
		return nil
	}}
	return h
}

func addr(instance string) sap.Address {
	return sap.Address{Owner: testenv.Owner, Group: "g", Instance: instance}
}

func newKey(t *testing.T) (nkeys.KeyPair, string) {
	t.Helper()
	kp, err := nkeys.CreateUser()
	if err != nil {
		t.Fatal(err)
	}
	pub, _ := kp.PublicKey()
	return kp, pub
}

// connect assembles creds from the token and the key pair and connects with them.
func (h *env) connect(token string, kp nkeys.KeyPair) (*nats.Conn, error) {
	seed, _ := kp.Seed()
	creds, err := jwt.FormatUserConfig(token, seed)
	if err != nil {
		h.t.Fatal(err)
	}
	p := filepath.Join(h.t.TempDir(), "x.creds")
	if err := os.WriteFile(p, creds, 0o600); err != nil {
		h.t.Fatal(err)
	}
	nc, err := nats.Connect(h.e.URL, append(natsauth.TLSOptions(h.e.CAFile, h.e.ClientCert, h.e.ClientKey), nats.Timeout(15*time.Second), natsauth.UserCredentials(p), nats.MaxReconnects(0))...)
	if err == nil {
		h.t.Cleanup(nc.Close)
	}
	return nc, err
}

func wantCode(t *testing.T, err error, code string) {
	t.Helper()
	var r *enroll.Refusal
	if !errors.As(err, &r) || r.Code != code {
		t.Fatalf("want refusal %s, got %v", code, err)
	}
}

func TestCreateFromPublicKey(t *testing.T) {
	h := newEnv(t)
	ctx := context.Background()
	a := addr("one")
	kp, pub := newKey(t)
	res, err := enroll.Create(ctx, h.d, enroll.Request{Addr: a, PublicKey: pub, Note: "n"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Seed != nil || res.PublicKey != pub || res.Reissued || res.Addr != a {
		t.Fatalf("result %+v", res)
	}
	uc, err := jwt.DecodeUserClaims(res.JWT)
	if err != nil {
		t.Fatal(err)
	}
	if uc.Name != a.String() || uc.Subject != pub || uc.Issuer != h.e.Account {
		t.Fatalf("claims name=%q sub=%q iss=%q", uc.Name, uc.Subject, uc.Issuer)
	}
	if !reflect.DeepEqual(uc.Permissions, *admin.Permissions(a)) || len(uc.Tags) != 0 {
		t.Fatal("permissions or tags differ")
	}
	if u, acct, err := h.adm.UserOf(ctx, a); err != nil || u != pub || acct != h.e.Account {
		t.Fatalf("directory: %q %q %v", u, acct, err)
	}
	if ok, err := h.adm.Exists(ctx, a); err != nil || !ok {
		t.Fatalf("exists %v %v", ok, err)
	}
	js, err := jetstream.New(h.adm.Conn())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := js.Stream(ctx, "inbox-"+a.Flat()); err != nil {
		t.Fatalf("inbox stream: %v", err)
	}
	rec, found, err := h.adm.IssuedByKey(ctx, pub)
	if err != nil || !found || rec.Address != a.Flat() || rec.Kind != store.IssuedEndpoint {
		t.Fatalf("issue record %+v %v %v", rec, found, err)
	}
	nc, err := h.connect(res.JWT, kp)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	nc.Close()
}

func TestCreateRefusals(t *testing.T) {
	h := newEnv(t)
	ctx := context.Background()
	kp, _ := newKey(t)
	seed, _ := kp.Seed()
	acct, _ := nkeys.CreateAccount()
	acctPub, _ := acct.PublicKey()
	for name, k := range map[string]string{"malformed": "UABC", "seed": string(seed), "account": acctPub} {
		_, err := enroll.Create(ctx, h.d, enroll.Request{Addr: addr("bad"), PublicKey: k})
		wantCode(t, err, "public_key_invalid")
		if strings.Contains(err.Error(), string(seed)) {
			t.Fatalf("%s: refusal repeats the seed", name)
		}
	}
	if ok, _ := h.adm.Exists(ctx, addr("bad")); ok {
		t.Fatal("refused create left a record")
	}
	_, err := h.d.SignUser(addr("bad"), acctPub)
	wantCode(t, err, "public_key_invalid")
}

func TestKeyIssuedToAnotherAddress(t *testing.T) {
	h := newEnv(t)
	ctx := context.Background()
	_, pub := newKey(t)
	if _, err := enroll.Create(ctx, h.d, enroll.Request{Addr: addr("a"), PublicKey: pub}); err != nil {
		t.Fatal(err)
	}
	_, err := enroll.Create(ctx, h.d, enroll.Request{Addr: addr("b"), PublicKey: pub})
	wantCode(t, err, "public_key_issued")
	if ok, _ := h.adm.Exists(ctx, addr("b")); ok {
		t.Fatal("refused create left a record")
	}
}

func TestKeyRetired(t *testing.T) {
	h := newEnv(t)
	ctx := context.Background()
	a := addr("gone")
	_, pub := newKey(t)
	if _, err := enroll.Create(ctx, h.d, enroll.Request{Addr: a, PublicKey: pub}); err != nil {
		t.Fatal(err)
	}
	if err := h.adm.Deprovision(ctx, a); err != nil {
		t.Fatal(err)
	}
	_, pub2 := newKey(t)
	_, err := enroll.Create(ctx, h.d, enroll.Request{Addr: a, PublicKey: pub2})
	wantCode(t, err, "key_retired")
	if _, found, _ := h.adm.IssuedByKey(ctx, pub2); found {
		t.Fatal("a burned address left an issue record")
	}
}

func TestRerunAfterKillCompletes(t *testing.T) {
	h := newEnv(t)
	ctx := context.Background()
	a := addr("killed")
	kp, pub := newKey(t)
	// the run died after the issue record, before the directory record
	if err := h.adm.RecordIssuedChecked(ctx, store.Issued{PublicKey: pub, Address: a.Flat(), Owner: a.Owner, Kind: store.IssuedEndpoint, Tags: []string{}, Purpose: store.PurposeIssue}); err != nil {
		t.Fatal(err)
	}
	res, err := enroll.Create(ctx, h.d, enroll.Request{Addr: a, PublicKey: pub})
	if err != nil {
		t.Fatal(err)
	}
	if u, _, err := h.adm.UserOf(ctx, a); err != nil || u != pub {
		t.Fatalf("directory %q %v", u, err)
	}
	// and a run that had finished is finished again, with the same shape
	again, err := enroll.Create(ctx, h.d, enroll.Request{Addr: a, PublicKey: pub})
	if err != nil || again.PublicKey != res.PublicKey {
		t.Fatalf("second run: %+v %v", again, err)
	}
	recs, _, err := h.adm.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, r := range recs {
		if r.Instance == "killed" {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("%d identities", n)
	}
	nc, err := h.connect(again.JWT, kp)
	if err != nil {
		t.Fatal(err)
	}
	nc.Close()
}

func TestSameHost(t *testing.T) {
	h := newEnv(t)
	ctx := context.Background()
	a := addr("local")
	res, err := enroll.Create(ctx, h.d, enroll.Request{Addr: a})
	if err != nil {
		t.Fatal(err)
	}
	kp, err := nkeys.FromSeed(res.Seed)
	if err != nil {
		t.Fatal(err)
	}
	if pub, _ := kp.PublicKey(); pub != res.PublicKey {
		t.Fatal("seed does not match the public key")
	}
	nc, err := h.connect(res.JWT, kp)
	if err != nil {
		t.Fatal(err)
	}
	nc.Close()
}

func TestReissue(t *testing.T) {
	h := newEnv(t)
	ctx := context.Background()
	a := addr("rot")
	_, old := newKey(t)
	if _, err := enroll.Create(ctx, h.d, enroll.Request{Addr: a, PublicKey: old}); err != nil {
		t.Fatal(err)
	}
	// reissue of an endpoint that does not exist
	if _, err := enroll.Reissue(ctx, h.d, addr("nope"), ""); err == nil {
		t.Fatal("reissue of a missing endpoint succeeded")
	}
	kp, nw := newKey(t)
	res, err := enroll.Reissue(ctx, h.d, a, nw)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Reissued || res.PublicKey != nw || res.Seed != nil {
		t.Fatalf("result %+v", res)
	}
	if u, _, _ := h.adm.UserOf(ctx, a); u != nw {
		t.Fatalf("directory names %q", u)
	}
	if len(h.revoked) != 1 || h.revoked[0] != old {
		t.Fatalf("revoked %v", h.revoked)
	}
	if rec, found, _ := h.adm.IssuedByKey(ctx, old); !found || rec.RevokedAt == "" {
		t.Fatalf("old key not marked revoked: %+v", rec)
	}
	if rec, found, _ := h.adm.IssuedByKey(ctx, nw); !found || rec.RevokedAt != "" || rec.Address != a.Flat() {
		t.Fatalf("new key record %+v", rec)
	}
	nc, err := h.connect(res.JWT, kp)
	if err != nil {
		t.Fatal(err)
	}
	nc.Close()
	// the old key can never come back
	_, err = enroll.Reissue(ctx, h.d, a, old)
	if err == nil {
		t.Fatal("a revoked key was accepted")
	}
	// the new key is bound to its address
	_, err = enroll.Reissue(ctx, h.d, addr("rot"), "")
	if err != nil {
		t.Fatal(err)
	}
	_, other := newKey(t)
	if _, err := enroll.Create(ctx, h.d, enroll.Request{Addr: addr("o2"), PublicKey: other}); err != nil {
		t.Fatal(err)
	}
	_, err = enroll.Reissue(ctx, h.d, a, other)
	wantCode(t, err, "public_key_issued")
}

func TestReissueSameHostReturnsSeed(t *testing.T) {
	h := newEnv(t)
	ctx := context.Background()
	a := addr("sh")
	if _, err := enroll.Create(ctx, h.d, enroll.Request{Addr: a}); err != nil {
		t.Fatal(err)
	}
	res, err := enroll.Reissue(ctx, h.d, a, "")
	if err != nil {
		t.Fatal(err)
	}
	kp, err := nkeys.FromSeed(res.Seed)
	if err != nil {
		t.Fatal(err)
	}
	if pub, _ := kp.PublicKey(); pub != res.PublicKey {
		t.Fatal("seed does not match")
	}
}

func TestCreateAddressTakenWritesNothing(t *testing.T) {
	h := newEnv(t)
	ctx := context.Background()
	a := addr("taken")
	_, first := newKey(t)
	if _, err := enroll.Create(ctx, h.d, enroll.Request{Addr: a, PublicKey: first}); err != nil {
		t.Fatal(err)
	}
	_, other := newKey(t)
	_, err := enroll.Create(ctx, h.d, enroll.Request{Addr: a, PublicKey: other})
	wantCode(t, err, enroll.CodeAddressTaken)
	if _, found, _ := h.adm.IssuedByKey(ctx, other); found {
		t.Fatal("a refused create bound the key to the address")
	}
	// a rerun with the same key still completes
	if _, err := enroll.Create(ctx, h.d, enroll.Request{Addr: a, PublicKey: first}); err != nil {
		t.Fatal(err)
	}
}

func TestCreateRefusalOrder(t *testing.T) {
	h := newEnv(t)
	ctx := context.Background()
	// retired beats taken
	gone := addr("gone2")
	_, k1 := newKey(t)
	if _, err := enroll.Create(ctx, h.d, enroll.Request{Addr: gone, PublicKey: k1}); err != nil {
		t.Fatal(err)
	}
	if err := h.adm.Deprovision(ctx, gone); err != nil {
		t.Fatal(err)
	}
	_, k2 := newKey(t)
	_, err := enroll.Create(ctx, h.d, enroll.Request{Addr: gone, PublicKey: k2})
	wantCode(t, err, enroll.CodeKeyRetired)
	// taken beats issued: k3 is issued to a, and b is taken by k4
	a, b := addr("oa"), addr("ob")
	_, k3 := newKey(t)
	_, k4 := newKey(t)
	if _, err := enroll.Create(ctx, h.d, enroll.Request{Addr: a, PublicKey: k3}); err != nil {
		t.Fatal(err)
	}
	if _, err := enroll.Create(ctx, h.d, enroll.Request{Addr: b, PublicKey: k4}); err != nil {
		t.Fatal(err)
	}
	_, err = enroll.Create(ctx, h.d, enroll.Request{Addr: b, PublicKey: k3})
	wantCode(t, err, enroll.CodeAddressTaken)
	// issued
	_, err = enroll.Create(ctx, h.d, enroll.Request{Addr: addr("oc"), PublicKey: k3})
	wantCode(t, err, enroll.CodePublicKeyIssued)
	// invalid beats retired
	_, err = enroll.Create(ctx, h.d, enroll.Request{Addr: gone, PublicKey: "UABC"})
	wantCode(t, err, enroll.CodePublicKeyInvalid)
}

func TestCreateKeyRevokedTyped(t *testing.T) {
	h := newEnv(t)
	ctx := context.Background()
	_, old := newKey(t)
	a := addr("rv")
	if _, err := enroll.Create(ctx, h.d, enroll.Request{Addr: a, PublicKey: old}); err != nil {
		t.Fatal(err)
	}
	_, nw := newKey(t)
	if _, err := enroll.Reissue(ctx, h.d, a, nw); err != nil {
		t.Fatal(err)
	}
	_, err := enroll.Create(ctx, h.d, enroll.Request{Addr: addr("rv2"), PublicKey: old})
	wantCode(t, err, enroll.CodeKeyRevoked)
}

// Unsigned entries can push out the record that says a key was revoked. A supplied key is then refused, in create and
// reissue; the endpoint's own key is not, nor a key with fewer of them.
func TestKeyWithAFullUnsignedHistory(t *testing.T) {
	h := newEnv(t)
	ctx := context.Background()
	js, err := jetstream.New(h.adm.Conn())
	if err != nil {
		t.Fatal(err)
	}
	plant := func(key string, n int) {
		t.Helper()
		for range n {
			if _, err := js.Publish(ctx, "$KV."+store.IssuedBucket+"."+key, []byte("{}")); err != nil {
				t.Fatal(err)
			}
		}
	}
	a := addr("full")
	_, old := newKey(t)
	_, cur := newKey(t)
	if _, err := enroll.Create(ctx, h.d, enroll.Request{Addr: a, PublicKey: old}); err != nil {
		t.Fatal(err)
	}
	if _, err := enroll.Reissue(ctx, h.d, a, cur); err != nil {
		t.Fatal(err)
	}
	plant(old, store.IssuedHistory)
	_, err = enroll.Create(ctx, h.d, enroll.Request{Addr: addr("full2"), PublicKey: old})
	wantCode(t, err, enroll.CodeKeyUnknown)
	if _, _, err := h.adm.UserOf(ctx, addr("full2")); !errors.Is(err, admin.ErrNoRecord) {
		t.Errorf("a refused create left a record: %v", err)
	}
	_, err = enroll.Reissue(ctx, h.d, a, old)
	wantCode(t, err, enroll.CodeKeyUnknown)
	if u, _, err := h.adm.UserOf(ctx, a); err != nil || u != cur {
		t.Errorf("after the refusal the directory names %q %v", u, err)
	}

	plant(cur, store.IssuedHistory)
	if _, err := enroll.Create(ctx, h.d, enroll.Request{Addr: a, PublicKey: cur}); err != nil {
		t.Errorf("create again with its own key: %v", err)
	}
	plant(cur, store.IssuedHistory)
	if _, err := enroll.Reissue(ctx, h.d, a, cur); err != nil {
		t.Errorf("reissue with its own key: %v", err)
	}
	_, few := newKey(t)
	plant(few, store.IssuedHistory-1)
	if _, err := enroll.Create(ctx, h.d, enroll.Request{Addr: addr("few"), PublicKey: few}); err != nil {
		t.Errorf("a key with fewer entries: %v", err)
	}
}

func TestReissueRequiresRevoke(t *testing.T) {
	h := newEnv(t)
	ctx := context.Background()
	a := addr("nr")
	_, old := newKey(t)
	if _, err := enroll.Create(ctx, h.d, enroll.Request{Addr: a, PublicKey: old}); err != nil {
		t.Fatal(err)
	}
	d := h.d
	d.Revoke = nil
	_, nw := newKey(t)
	if _, err := enroll.Reissue(ctx, d, a, nw); err == nil {
		t.Fatal("reissue without Revoke succeeded")
	}
	if _, found, _ := h.adm.IssuedByKey(ctx, nw); found {
		t.Fatal("a refused reissue wrote an issue record")
	}
	if rec, _, _ := h.adm.IssuedByKey(ctx, old); rec.RevokedAt != "" {
		t.Fatal("old key marked revoked")
	}
}

func TestReissueBurnedRefused(t *testing.T) {
	h := newEnv(t)
	ctx := context.Background()
	a := addr("bu")
	_, old := newKey(t)
	if _, err := enroll.Create(ctx, h.d, enroll.Request{Addr: a, PublicKey: old}); err != nil {
		t.Fatal(err)
	}
	if err := h.adm.Deprovision(ctx, a); err != nil {
		t.Fatal(err)
	}
	_, nw := newKey(t)
	_, err := enroll.Reissue(ctx, h.d, a, nw)
	wantCode(t, err, enroll.CodeKeyRetired)
	if _, found, _ := h.adm.IssuedByKey(ctx, nw); found {
		t.Fatal("a burned address left an issue record")
	}
}

func TestWrongDepsAccount(t *testing.T) {
	h := newEnv(t)
	ctx := context.Background()
	other, _ := nkeys.CreateAccount()
	otherPub, _ := other.PublicKey()
	d := h.d
	d.Account = otherPub
	_, pub := newKey(t)
	_, err := enroll.Create(ctx, d, enroll.Request{Addr: addr("wa"), PublicKey: pub})
	if err == nil || !strings.Contains(err.Error(), "Deps.Account") {
		t.Fatalf("create: %v", err)
	}
	if _, found, _ := h.adm.IssuedByKey(ctx, pub); found {
		t.Fatal("wrong account left an issue record")
	}
	if _, err := enroll.Create(ctx, h.d, enroll.Request{Addr: addr("wb"), PublicKey: pub}); err != nil {
		t.Fatal(err)
	}
	_, nw := newKey(t)
	_, err = enroll.Reissue(ctx, d, addr("wb"), nw)
	if err == nil || !strings.Contains(err.Error(), "Deps.Account") {
		t.Fatalf("reissue: %v", err)
	}
	if _, found, _ := h.adm.IssuedByKey(ctx, nw); found {
		t.Fatal("wrong account left an issue record")
	}
}

// secondDeps is another admin on the same server with its own clock (offset from the real one) and its own Deps.
func (h *env) secondDeps(skew time.Duration) enroll.Deps {
	h.t.Helper()
	adm, err := admin.New(h.e.Conn(h.t, h.e.AdminCreds), h.e.Owner, h.e.AccountKey())
	if err != nil {
		h.t.Fatal(err)
	}
	adm.UseClock(func() time.Time { return time.Now().Add(skew) })
	h.smallInboxes(adm)
	d := h.d
	d.Admin = adm
	return d
}

// smallInboxes gives adm the smallest inbox cap allowed, so many inboxes fit the test server's disk quota.
func (h *env) smallInboxes(adm *admin.Admin) {
	h.t.Helper()
	l := store.DefaultLimits()
	l.InboxMaxBytes = 2 * store.MaxMsgSize
	if err := adm.SetLimits(l); err != nil {
		h.t.Fatal(err)
	}
}

// directoryKeys is how many records the directory holds.
func (h *env) directoryKeys() int {
	h.t.Helper()
	js, err := jetstream.New(h.adm.Conn())
	if err != nil {
		h.t.Fatal(err)
	}
	kv, err := js.KeyValue(context.Background(), store.DirectoryBucket)
	if err != nil {
		h.t.Fatal(err)
	}
	keys, err := kv.Keys(context.Background())
	if err != nil && !errors.Is(err, jetstream.ErrNoKeysFound) {
		h.t.Fatal(err)
	}
	return len(keys)
}

// REQ-003 / AT-004: two machines creating one address at once, whatever their clocks say: exactly one succeeds, the
// other is refused address_taken, and the directory names the winner's key only (the loser's key is not bound).
func TestConcurrentCreateOfOneAddressNeverBothSucceed(t *testing.T) {
	const rounds = 20
	for _, skew := range []time.Duration{0, 5 * time.Second, 25 * time.Second, -25 * time.Second, 45 * time.Second, -45 * time.Second} {
		t.Run(skew.String(), func(t *testing.T) {
			h := newEnv(t)
			h.smallInboxes(h.adm)
			deps := [2]enroll.Deps{h.d, h.secondDeps(skew)}
			ctx := context.Background()
			for r := 0; r < rounds; r++ {
				a := addr(fmt.Sprintf("race%d", r))
				_, k1 := newKey(t)
				_, k2 := newKey(t)
				keys := [2]string{k1, k2}
				var errs [2]error
				start := make(chan struct{})
				var wg sync.WaitGroup
				for i := range 2 {
					wg.Add(1)
					go func() {
						defer wg.Done()
						<-start
						_, errs[i] = enroll.Create(ctx, deps[i], enroll.Request{Addr: a, PublicKey: keys[i]})
					}()
				}
				close(start)
				wg.Wait()
				win := -1
				for i, err := range errs {
					if err == nil {
						if win >= 0 {
							t.Fatalf("round %d: both Creates succeeded", r)
						}
						win = i
					}
				}
				if win < 0 {
					t.Fatalf("round %d: neither succeeded: %v / %v", r, errs[0], errs[1])
				}
				// Whatever the skew (past lockTTL one admin sees the other's lock as expired and takes it over), the loser is
				// refused address_taken: Create retries once when its name lock is lost.
				var ref *enroll.Refusal
				if loser := errs[1-win]; !errors.As(loser, &ref) || ref.Code != enroll.CodeAddressTaken {
					t.Fatalf("round %d: loser got %v, want address_taken", r, loser)
				}
				user, _, err := h.adm.UserOf(ctx, a)
				if err != nil || user != keys[win] {
					t.Fatalf("round %d: directory user %q (err %v), want the winner's key", r, user, err)
				}
				if n := h.directoryKeys(); n != r+1 {
					t.Fatalf("round %d: %d directory records, want %d", r, n, r+1)
				}
			}
		})
	}
}

// Two machines running the very same Create (same address, same public key) at the same moment both succeed and agree:
// one identity, one directory record naming that key. It is idempotent, not a refusal.
func TestConcurrentCreateWithTheSameKeyIsIdempotent(t *testing.T) {
	const rounds = 10
	h := newEnv(t)
	h.smallInboxes(h.adm)
	deps := [2]enroll.Deps{h.d, h.secondDeps(0)}
	ctx := context.Background()
	for r := 0; r < rounds; r++ {
		a := addr(fmt.Sprintf("same%d", r))
		_, k := newKey(t)
		var res [2]enroll.Result
		var errs [2]error
		start := make(chan struct{})
		var wg sync.WaitGroup
		for i := range 2 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				res[i], errs[i] = enroll.Create(ctx, deps[i], enroll.Request{Addr: a, PublicKey: k})
			}()
		}
		close(start)
		wg.Wait()
		for i, err := range errs {
			if err != nil {
				t.Fatalf("round %d: Create %d: %v", r, i, err)
			}
			if res[i].PublicKey != k || res[i].Addr != a {
				t.Fatalf("round %d: Create %d returned %q at %v, want %q at %v", r, i, res[i].PublicKey, res[i].Addr, k, a)
			}
		}
		user, _, err := h.adm.UserOf(ctx, a)
		if err != nil || user != k {
			t.Fatalf("round %d: directory user %q (err %v), want %q", r, user, err, k)
		}
		if n := h.directoryKeys(); n != r+1 {
			t.Fatalf("round %d: %d directory records, want %d", r, n, r+1)
		}
	}
}

// A Create stopped between the issue record and the directory record (AfterIssueHook panics, as a kill would) leaves a
// recorded key and no endpoint; running Create again with the same key completes with one identity.
func TestCreateKilledAfterTheIssueRecordCompletesOnRerun(t *testing.T) {
	h := newEnv(t)
	ctx := context.Background()
	a := addr("killed")
	_, k := newKey(t)
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("the hook did not stop the run")
			}
		}()
		enroll.AfterIssueHook = func() { panic("killed here") }
		defer func() { enroll.AfterIssueHook = nil }()
		_, _ = enroll.Create(ctx, h.d, enroll.Request{Addr: a, PublicKey: k})
	}()
	if _, found, err := h.adm.IssuedByKey(ctx, k); err != nil || !found {
		t.Fatalf("the issue record is missing after the kill: found %v, err %v", found, err)
	}
	if user, _, err := h.adm.UserOf(ctx, a); err == nil {
		t.Fatalf("a directory record exists after the kill: user %q", user)
	}
	res, err := enroll.Create(ctx, h.d, enroll.Request{Addr: a, PublicKey: k})
	if err != nil || res.PublicKey != k {
		t.Fatalf("rerun: %+v %v", res, err)
	}
	if user, _, err := h.adm.UserOf(ctx, a); err != nil || user != k {
		t.Fatalf("directory user %q (err %v), want %q", user, err, k)
	}
	recs, _, err := h.adm.List(ctx)
	if err != nil || len(recs) != 1 {
		t.Fatalf("%d directory records (err %v), want 1", len(recs), err)
	}
}

// Precheck refuses exactly what Create refuses, with the same code and text, writes nothing, and lets a rerun of the
// same address and key through.
func TestPrecheckMatchesCreateRefusals(t *testing.T) {
	h := newEnv(t)
	ctx := context.Background()
	gone := addr("pgone")
	_, k1 := newKey(t)
	if _, err := enroll.Create(ctx, h.d, enroll.Request{Addr: gone, PublicKey: k1}); err != nil {
		t.Fatal(err)
	}
	if err := h.adm.Deprovision(ctx, gone); err != nil {
		t.Fatal(err)
	}
	a, b := addr("pa"), addr("pb")
	_, k2 := newKey(t)
	_, k3 := newKey(t)
	for ad, k := range map[sap.Address]string{a: k2, b: k3} {
		if _, err := enroll.Create(ctx, h.d, enroll.Request{Addr: ad, PublicKey: k}); err != nil {
			t.Fatal(err)
		}
	}
	_, old := newKey(t)
	rv := addr("prv")
	if _, err := enroll.Create(ctx, h.d, enroll.Request{Addr: rv, PublicKey: old}); err != nil {
		t.Fatal(err)
	}
	_, nw := newKey(t)
	if _, err := enroll.Reissue(ctx, h.d, rv, nw); err != nil {
		t.Fatal(err)
	}
	_, fresh := newKey(t)
	cases := []struct {
		name string
		a    sap.Address
		key  string
		code string
	}{
		{"retired", gone, fresh, enroll.CodeKeyRetired},
		{"taken", a, k3, enroll.CodeAddressTaken},
		{"issued elsewhere", addr("pc"), k2, enroll.CodePublicKeyIssued},
		{"revoked", addr("pd"), old, enroll.CodeKeyRevoked},
		{"invalid", addr("pe"), "UABC", enroll.CodePublicKeyInvalid},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			pre := enroll.Precheck(ctx, h.d, c.a, c.key)
			wantCode(t, pre, c.code)
			_, cre := enroll.Create(ctx, h.d, enroll.Request{Addr: c.a, PublicKey: c.key})
			if cre == nil || pre.Error() != cre.Error() {
				t.Errorf("precheck %q, create %v", pre, cre)
			}
		})
	}
	// nothing written; a rerun of the same address and key, and a new address and key, pass
	if ok, _ := h.adm.Exists(ctx, addr("pc")); ok {
		t.Error("a record was written")
	}
	if err := enroll.Precheck(ctx, h.d, a, k2); err != nil {
		t.Errorf("rerun: %v", err)
	}
	if err := enroll.Precheck(ctx, h.d, addr("pnew"), fresh); err != nil {
		t.Errorf("new: %v", err)
	}
	if _, found, _ := h.adm.IssuedByKey(ctx, fresh); found {
		t.Error("precheck recorded the key")
	}
}

// The recorded issue time is the JWT's iat, not the time of the write: a revocation dated at the iat cancels the JWT,
// so a later recorded time would pass the key off as live. Generation runs between signing and recording.
func TestRecordedIssueTimeIsTheIat(t *testing.T) {
	h := newEnv(t)
	ctx := context.Background()
	var recording int64 // the second in which the record was about to be written
	h.d.Generation = func(context.Context) (int, error) {
		for start := time.Now().Unix(); time.Now().Unix() <= start; {
			time.Sleep(10 * time.Millisecond)
		}
		recording = time.Now().Unix()
		return 0, nil
	}
	check := func(name string, res enroll.Result, err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		uc, err := jwt.DecodeUserClaims(res.JWT)
		if err != nil {
			t.Fatal(err)
		}
		if recording <= uc.IssuedAt {
			t.Fatalf("%s: recorded in second %d, not after the iat %d", name, recording, uc.IssuedAt)
		}
		want := time.Unix(uc.IssuedAt, 0).UTC().Format(time.RFC3339)
		rec, found, err := h.adm.IssuedByKey(ctx, res.PublicKey)
		if err != nil || !found || rec.IssuedAt != want {
			t.Errorf("%s: issued_at %q, want %q (%v %v)", name, rec.IssuedAt, want, found, err)
		}
	}
	a := addr("iat")
	_, first := newKey(t)
	res, err := enroll.Create(ctx, h.d, enroll.Request{Addr: a, PublicKey: first})
	check("create", res, err)
	_, second := newKey(t)
	res, err = enroll.Reissue(ctx, h.d, a, second)
	check("reissue with a public key", res, err)
	res, err = enroll.Reissue(ctx, h.d, a, "")
	check("reissue with a key made here", res, err)

	h.d.Scoped = scopedKey(t)
	kp, _ := h.d.Scoped(ctx)
	spub, _ := kp.PublicKey()
	_, third := newKey(t)
	res, err = enroll.Create(ctx, h.d, enroll.Request{Addr: addr("iatscoped"), PublicKey: third})
	check("create under a policy", res, err)
	if uc, err := jwt.DecodeUserClaims(res.JWT); err != nil || uc.Issuer != spub {
		t.Errorf("create under a policy: not signed with the scoped key %s (%v)", spub, err)
	}
}

// With RevokeRecording the issue record is the revocation's last step: a refusal leaves none (#2877), and a record
// that cannot be written revokes nothing.
func TestReissueRecordsAsTheLastStepBeforeTheChange(t *testing.T) {
	h := newEnv(t)
	ctx := context.Background()
	a := addr("late")
	_, old := newKey(t)
	if _, err := enroll.Create(ctx, h.d, enroll.Request{Addr: a, PublicKey: old}); err != nil {
		t.Fatal(err)
	}
	_, other := newKey(t)
	if _, err := enroll.Create(ctx, h.d, enroll.Request{Addr: addr("else"), PublicKey: other}); err != nil {
		t.Fatal(err)
	}
	_, nw := newKey(t)
	changed := false
	d := h.d
	d.RevokeRecording = func(ctx context.Context, _ admin.NameLock, _ string, record func(context.Context) error) error {
		if err := record(ctx); err != nil {
			return err
		}
		// A write tried again asks again: the key is recorded once a run, so a dead context changes nothing.
		dead, cancel := context.WithCancel(ctx)
		cancel()
		if err := record(dead); err != nil {
			return err
		}
		changed = true
		return nil
	}
	notRecorded := func(when string) {
		t.Helper()
		if _, found, err := h.adm.IssuedByKey(ctx, nw); err != nil || found {
			t.Fatalf("%s: found=%v err=%v, want no issue record", when, found, err)
		}
		if u, _, _ := h.adm.UserOf(ctx, a); changed || u != old {
			t.Fatalf("%s: changed=%v, the directory names %s", when, changed, u)
		}
	}

	refusing := d
	refusing.RevokeRecording = func(context.Context, admin.NameLock, string, func(context.Context) error) error {
		return errors.New("refused")
	}
	if _, err := enroll.Reissue(ctx, refusing, a, nw); err == nil {
		t.Fatal("a refused revocation succeeded")
	}
	notRecorded("refused")

	var ref *enroll.Refusal
	if _, err := enroll.Reissue(ctx, d, a, other); !errors.As(err, &ref) || ref.Code != enroll.CodePublicKeyIssued || changed {
		t.Fatalf("another address's key: %v, changed=%v", err, changed)
	}

	js, err := jetstream.New(h.e.Conn(t, h.e.AdminCreds))
	if err != nil {
		t.Fatal(err)
	}
	stream, err := js.Stream(ctx, "KV_"+store.IssuedBucket)
	if err != nil {
		t.Fatal(err)
	}
	info := stream.CachedInfo()
	full, was := info.Config, info.Config
	full.MaxMsgs = int64(info.State.Msgs)
	if _, err := js.UpdateStream(ctx, full); err != nil {
		t.Fatal(err)
	}
	if _, err := enroll.Reissue(ctx, d, a, nw); err == nil {
		t.Fatal("a reissue with a full issue bucket succeeded")
	}
	notRecorded("full bucket")
	if _, err := js.UpdateStream(ctx, was); err != nil {
		t.Fatal(err)
	}

	if _, err := enroll.Reissue(ctx, d, a, nw); err != nil {
		t.Fatal(err)
	}
	if _, found, err := h.adm.IssuedByKey(ctx, nw); err != nil || !found || !changed {
		t.Fatalf("after the reissue: found=%v changed=%v err=%v", found, changed, err)
	}
}

// A revocation that is stopped because another administrator took the lock may have reached servers, and the directory may
// name another key by now: the error says neither. The lock is extended, and so found lost, after 10 seconds.
func TestReissueLosesTheLockDuringTheRevocation(t *testing.T) {
	h := newEnv(t)
	ctx := context.Background()
	a := addr("lostlock")
	_, old := newKey(t)
	if _, err := enroll.Create(ctx, h.d, enroll.Request{Addr: a, PublicKey: old}); err != nil {
		t.Fatal(err)
	}
	_, nw := newKey(t)
	d := h.d
	d.Revoke = func(ctx context.Context, _ admin.NameLock, _ string) error {
		js, err := jetstream.New(h.adm.Conn())
		if err != nil {
			return err
		}
		kv, err := js.KeyValue(ctx, store.LeaseBucket)
		if err != nil {
			return err
		}
		v := `{"owner":"other","until":"` + time.Now().Add(time.Minute).UTC().Format(time.RFC3339) + `"}`
		if _, err := kv.Put(ctx, "limits-lock."+a.Flat(), []byte(v)); err != nil {
			return err
		}
		<-ctx.Done()
		return errors.New("stopped")
	}
	_, err := enroll.Reissue(ctx, d, a, nw)
	want := "enroll: this run could not confirm that the old key " + old[:8] + "... is cancelled: stopped"
	if !errors.Is(err, admin.ErrLockLost) || !strings.HasSuffix(err.Error(), want) {
		t.Errorf("err %v, want it to end with %q", err, want)
	}
}

// A revocation that pushed and then could not read back is not worded as one that did not happen.
func TestReissueRevocationUnconfirmed(t *testing.T) {
	h := newEnv(t)
	ctx := context.Background()
	a := addr("unconfirmed")
	_, old := newKey(t)
	if _, err := enroll.Create(ctx, h.d, enroll.Request{Addr: a, PublicKey: old}); err != nil {
		t.Fatal(err)
	}
	_, nw := newKey(t)
	pushed, readBack := false, errors.New("read back failed")
	d := h.d
	d.Revoke = func(context.Context, admin.NameLock, string) error {
		pushed = true
		return readBack
	}
	_, err := enroll.Reissue(ctx, d, a, nw)
	want := "enroll: this run could not confirm that the old key " + old[:8] + "... is cancelled; the directory still names it: read back failed"
	if !pushed || !errors.Is(err, readBack) || err.Error() != want {
		t.Errorf("pushed %v, err %v", pushed, err)
	}
	if u, _, uerr := h.adm.UserOf(ctx, a); uerr != nil || u != old {
		t.Errorf("the directory names %s, %v", u, uerr)
	}
}

// mash issues to no such key, as in 0.6.6.
func TestEnrollsNoKeyMashCannotHaveMade(t *testing.T) {
	h := newEnv(t)
	ctx := context.Background()
	kp, err := nkeys.CreatePairWithAlg(nkeys.PrefixByteUser, nkeys.AlgMLDSA44)
	if err != nil {
		t.Fatal(err)
	}
	pub, _ := kp.PublicKey()
	a := addr("wide")
	_, err = enroll.Create(ctx, h.d, enroll.Request{Addr: a, PublicKey: pub})
	wantCode(t, err, "public_key_invalid")
	wantCode(t, enroll.Precheck(ctx, h.d, a, pub), "public_key_invalid")
	_, err = h.d.SignUser(a, pub)
	wantCode(t, err, "public_key_invalid")
	if _, err := h.adm.Provision(ctx, a, pub, h.e.Account, "", admin.Meta{}); err == nil {
		t.Error("Provision recorded it")
	}
	if err := h.adm.RecordIssued(ctx, store.Issued{PublicKey: pub, Address: a.Flat(), Kind: store.IssuedEndpoint}); err == nil {
		t.Error("RecordIssued recorded it")
	}
	if ok, _ := h.adm.Exists(ctx, a); ok {
		t.Error("a refused call left a record")
	}
	if _, found, err := h.adm.IssuedByKey(ctx, pub); found {
		t.Errorf("a refused call left an issue record (%v)", err)
	}
}
