package engine

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/jwt/v2"
	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/nats-io/nkeys"

	"github.com/bogworks/mash/internal/admin"
	"github.com/bogworks/mash/internal/apply"
	"github.com/bogworks/mash/internal/config"
	"github.com/bogworks/mash/internal/ctl"
	"github.com/bogworks/mash/internal/ctlkeys"
	"github.com/bogworks/mash/internal/enroll"
	"github.com/bogworks/mash/internal/listset"
	"github.com/bogworks/mash/internal/natsauth"
	"github.com/bogworks/mash/internal/natsfixture"
	"github.com/bogworks/mash/internal/policyapply"
	"github.com/bogworks/mash/internal/sap"
	"github.com/bogworks/mash/internal/store"
)

// liveWorld is a local operator-mode server with two endpoints that have inboxes and scoped keys, an empty policy
// bucket, and an open Session: everything a first apply needs.
type liveWorld struct {
	s   *Session
	ls  listset.ListSet
	rcv []byte
	// keys is a second handle on the key store, as another mashctl command has.
	keys *ctlkeys.Authority
	sys  *nats.Conn
}

func newLiveWorld(t *testing.T) *liveWorld {
	t.Helper()
	ctx := context.Background()
	root := t.TempDir()
	keyDir := filepath.Join(root, "keys")
	ks, err := ctlkeys.Open(keyDir, "")
	must(t, err)
	pl, err := natsfixture.Build(natsfixture.Params{Dir: filepath.Join(root, "server"), Owner: "acme", Port: 4222, JetStreamDisk: 256 << 20}, ks)
	must(t, err)
	must(t, pl.Write())
	opts, err := server.ProcessConfigFile(pl.ConfPath())
	must(t, err)
	opts.Port, opts.NoLog, opts.NoSigs = -1, true, true
	opts.TLS, opts.TLSConfig, opts.TLSCert, opts.TLSKey, opts.TLSCaCert = false, nil, "", "", ""
	srv, err := server.NewServer(opts)
	must(t, err)
	go srv.Start()
	if !srv.ReadyForConnections(10 * time.Second) {
		t.Fatal("server did not start")
	}
	t.Cleanup(func() { srv.Shutdown(); srv.WaitForShutdown() })
	sysCreds := filepath.Join(pl.Dir, natsfixture.SysCreds)
	cfg := config.Config{URL: srv.ClientURL(), Owner: "acme", AdminCreds: pl.Creds, SysCreds: sysCreds, SkipEncryption: true}
	t.Setenv("MASH_KEYS_DIR", keyDir)
	t.Setenv("MASH_DANGEROUSLY_SKIP_NATS_ENCRYPTION", "1")
	t.Setenv(PolicyBucketPatternEnv, "lk_{owner}_policy")

	connect := func(creds string) *nats.Conn {
		raw, err := config.ReadCredsFile(creds)
		must(t, err)
		nc, err := nats.Connect(srv.ClientURL(), natsauth.UserCredentialBytes(raw), nats.Timeout(15*time.Second))
		must(t, err)
		t.Cleanup(nc.Close)
		return nc
	}
	anc := connect(pl.Creds)
	adm, err := admin.New(anc, "acme", admin.AccountKey{Public: pl.Account, Open: func() (nkeys.KeyPair, error) {
		kp, _, err := ks.Account()
		return kp, err
	}})
	must(t, err)
	must(t, adm.Init(ctx))
	raw, err := config.ReadCredsFile(pl.Creds)
	must(t, err)
	must(t, ctl.RecordAdminCreds(ctx, adm, "acme", raw))
	js, err := jetstream.New(anc)
	must(t, err)
	bucket, err := policyapply.PolicyBucket("lk_{owner}_policy", "acme")
	must(t, err)
	_, err = js.CreateKeyValue(ctx, jetstream.KeyValueConfig{Bucket: bucket, History: 8})
	must(t, err)

	addrs := []string{"acme.dev.a", "acme.ops.b"}
	for _, a := range addrs {
		ad, err := sap.ParseAddress(a)
		must(t, err)
		_, err = enroll.Create(ctx, enroll.Deps{Keys: ks, Admin: adm, Account: pl.Account}, enroll.Request{Addr: ad, Meta: admin.Meta{Labels: map[string]string{}}})
		must(t, err)
		kp, err := ks.EndpointKey(a, true)
		must(t, err)
		kp.Wipe()
	}
	gf := listset.GroupFile{Schema: listset.GroupsSchema, Owner: "acme",
		Rules: []listset.FileRule{{Verbs: []listset.Verb{listset.Mail}, From: "dev", To: "ops"}}, Exceptions: []listset.FileException{}}
	rcv, err := json.Marshal(gf)
	must(t, err)
	ls, err := listset.Lower(gf, addrs)
	must(t, err)

	s, err := Connect(ctx, cfg)
	must(t, err)
	t.Cleanup(s.Close)
	// One local server answers at once, so a full read need not wait out its window on every write.
	res := s.iss.Resolver.(apply.NATS)
	res.ReadWait = 300 * time.Millisecond
	s.iss.Resolver = res
	other, err := ctlkeys.Open(keyDir, "")
	must(t, err)
	// As the migration does, before the first apply: each scoped key is in the account, with a wider template than the
	// policy's, so that the first apply narrows every one and the servers close the connections open before it.
	c, err := listset.Compile(ls)
	must(t, err)
	s.iss.Ctx = ctx
	for _, ep := range c.Endpoints {
		ep.Permissions.Pub.Allow = append(slices.Clone(ep.Permissions.Pub.Allow), "old.reach")
		_, err := policyapply.WriteEndpoint(ctx, policyapply.WriteEndpointInput{Cluster: s.cl, Issuer: s.iss, Endpoint: ep,
			Owner: "acme", Account: pl.Account, Trust: s.trust, Servers: 1})
		must(t, err)
	}
	return &liveWorld{s: s, ls: ls, rcv: rcv, keys: other, sys: connect(sysCreds)}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// accountToken is the signed account record the server holds.
func (w *liveWorld) accountToken(t *testing.T) string {
	t.Helper()
	m, err := w.sys.Request("$SYS.REQ.ACCOUNT."+w.s.account+".CLAIMS.LOOKUP", nil, 5*time.Second)
	must(t, err)
	return string(m.Data)
}

// account is the claims of that record.
func (w *liveWorld) account(t *testing.T) *jwt.AccountClaims {
	t.Helper()
	c, err := jwt.DecodeAccountClaims(w.accountToken(t))
	must(t, err)
	return c
}

// hookCluster runs before ahead of each account push.
type hookCluster struct {
	policyapply.NATSCluster
	before func() error
}

func (c hookCluster) Push(ctx context.Context, tok string, expect []string) ([]apply.ServerAck, error) {
	if err := c.before(); err != nil {
		return nil, err
	}
	return c.NATSCluster.Push(ctx, tok, expect)
}

// applyHooked is Session.Apply of w's list set with before run ahead of each push.
func (w *liveWorld) applyHooked(before func() error) (policyapply.Status, error) {
	ctx := context.Background()
	w.s.mu.Lock()
	defer w.s.mu.Unlock()
	return w.s.run(ctx, w.ls, false, func(deps policyapply.ApplyDeps) (policyapply.Status, error) {
		deps.Cluster = hookCluster{w.s.cl, before}
		return policyapply.Apply(ctx, policyapply.ApplyRequest{ListSet: w.ls, Received: w.rcv}, deps)
	})
}

// keyLockHeld says whether another command finds the key directory lock taken now.
func (w *liveWorld) keyLockHeld() bool {
	unlock, err := w.keys.Lock(50 * time.Millisecond)
	if err != nil {
		return errors.Is(err, ctlkeys.ErrLocked)
	}
	unlock()
	return false
}

// A revocation that starts between apply's last read of the account and its push must be in the account afterwards
// (#2667).
func TestRevocationDuringApplySurvives(t *testing.T) {
	w := newLiveWorld(t)
	u, err := nkeys.CreateUser()
	must(t, err)
	victim, err := u.PublicKey()
	must(t, err)
	done := make(chan error, 1)
	started := false
	st, err := w.applyHooked(func() error {
		if started {
			return nil
		}
		started = true
		go func() {
			_, err := apply.RevokeUsers(context.Background(), apply.RevokeParams{Keys: w.keys,
				Resolver: apply.NATS{Conn: w.sys, Inventory: 1}, Servers: 1, LockWait: time.Minute}, []string{victim})
			done <- err
		}()
		select { // an unlocked apply lets the revocation finish before the push
		case err := <-done:
			done <- err
		case <-time.After(30 * time.Second):
		}
		return nil
	})
	if !started {
		t.Fatalf("no push: %v", err)
	}
	must(t, <-done)
	if err != nil || st.State != policyapply.StateApplied {
		t.Errorf("apply: state %q, err %v, failing %+v", st.State, err, st.Failing)
	}
	if _, ok := w.account(t).Revocations[victim]; !ok {
		t.Error("the revocation written while apply ran is not in the account")
	}
}

// The key directory lock is not free until apply has revoked its probes: nothing is written after it is released
// (#2666).
func TestApplyProbeRevocationIsUnderTheKeyLock(t *testing.T) {
	w := newLiveWorld(t)
	free := make(chan string, 1)
	started := false
	_, err := w.applyHooked(func() error {
		if started {
			return nil
		}
		started = true
		go func() {
			unlock, err := w.keys.Lock(time.Minute)
			if err != nil {
				free <- err.Error()
				return
			}
			defer unlock()
			free <- w.accountToken(t)
		}()
		time.Sleep(200 * time.Millisecond)
		return nil
	})
	must(t, err)
	if at, end := <-free, w.accountToken(t); at != end {
		t.Errorf("the account was written after the lock was free: %.80s then %.80s", at, end)
	}
	issued, _, err := w.s.adm.Issued(context.Background())
	must(t, err)
	revoked, probes := w.account(t).Revocations, 0
	for _, i := range issued {
		if i.Purpose != store.PurposeProbe {
			continue
		}
		probes++
		if _, ok := revoked[i.PublicKey]; !ok {
			t.Errorf("the probe key %s was not revoked", i.PublicKey)
		}
	}
	if probes == 0 {
		t.Error("no probe key was minted")
	}
}

// apply --finish holds the key directory lock at its push.
func TestFinishHoldsTheKeyLock(t *testing.T) {
	w := newLiveWorld(t)
	_, err := w.applyHooked(func() error { return errors.New("stopped here") })
	if err == nil {
		t.Fatal("the first apply did not fail")
	}
	// Finish through the same run, with the push watched.
	ctx := context.Background()
	ls, _, pend, err := policyapply.LoadPending(w.s.ledger)
	must(t, err)
	var held []bool
	w.s.mu.Lock()
	defer w.s.mu.Unlock()
	st, err := w.s.run(ctx, ls, false, func(deps policyapply.ApplyDeps) (policyapply.Status, error) {
		deps.Cluster = hookCluster{w.s.cl, func() error { held = append(held, w.keyLockHeld()); return nil }}
		return policyapply.Finish(ctx, policyapply.FinishRequest{Pending: &pend}, deps)
	})
	must(t, err)
	if st.State != policyapply.StateApplied || len(held) == 0 || !held[0] {
		t.Errorf("state %q, lock held at each push: %v", st.State, held)
	}
}

// failingRecord is an issue record that answers with err, or whose bucket does not exist when err is nil.
type failingRecord struct{ err error }

func (f failingRecord) Issued(context.Context) ([]store.Issued, bool, error) {
	return nil, false, f.err
}

// onceRecord is an issue record that is read once and then answers no more.
type onceRecord struct {
	policyapply.IssuedKeys
	reads int
	// locked says whether the caller's locks are held; underLock is its answer at each read.
	locked    func() bool
	underLock []bool
}

func (o *onceRecord) Issued(ctx context.Context) ([]store.Issued, bool, error) {
	if o.locked != nil {
		o.underLock = append(o.underLock, o.locked())
	}
	if o.reads++; o.reads > 1 {
		return nil, false, errors.New("no second answer")
	}
	return o.IssuedKeys.Issued(ctx)
}

// recordingRevoker records every call to revoke and writes nothing.
type recordingRevoker struct{ calls [][]string }

func (r *recordingRevoker) Revoke(_ context.Context, pubs []string) (string, error) {
	r.calls = append(r.calls, pubs)
	return "", nil
}

// An issue record that cannot be read, on the first read or under the locks, or does not exist, refuses apply and apply
// --finish before the witnesses are opened: nothing is minted, so there is nothing to revoke, and the account is not written at all.
func TestIssueRecordRefusesBeforeTheWitnesses(t *testing.T) {
	for _, finish := range []bool{false, true} {
		for name, tc := range map[string]struct {
			record func(policyapply.IssuedKeys) policyapply.IssuedKeys
			want   string
		}{
			"cannot be read": {func(policyapply.IssuedKeys) policyapply.IssuedKeys {
				return failingRecord{errors.New("no answer")}
			}, "no answer"},
			"does not exist": {func(policyapply.IssuedKeys) policyapply.IssuedKeys { return failingRecord{} }, "does not exist"},
			"is read once and then cannot be": {func(r policyapply.IssuedKeys) policyapply.IssuedKeys {
				return &onceRecord{IssuedKeys: r}
			}, "no second answer"},
		} {
			t.Run(map[bool]string{false: "apply ", true: "finish "}[finish]+name, func(t *testing.T) {
				ctx := context.Background()
				w := newLiveWorld(t)
				ls, pend := w.ls, listset.Record{}
				if finish {
					if _, err := w.applyHooked(func() error { return errors.New("stopped here") }); err == nil {
						t.Fatal("the first apply did not fail")
					}
					var err error
					ls, _, pend, err = policyapply.LoadPending(w.s.ledger)
					must(t, err)
				}
				before := w.accountToken(t)
				issuedBefore, _, err := w.s.adm.Issued(ctx)
				must(t, err)

				rv := &recordingRevoker{}
				opened, pushes := 0, 0
				var once *onceRecord
				w.s.mu.Lock()
				defer w.s.mu.Unlock()
				_, err = w.s.run(ctx, ls, false, func(deps policyapply.ApplyDeps) (policyapply.Status, error) {
					var minted policyapply.MintedSource
					open := deps.OpenWitnesses
					deps.OpenWitnesses = func(ctx context.Context, prev, target *listset.Compiled, exp policyapply.Expect) (policyapply.Witnesses, error) {
						opened++
						wit, err := open(ctx, prev, target, exp)
						minted, _ = wit.(policyapply.MintedSource)
						return wit, err
					}
					deps.Cluster = hookCluster{w.s.cl, func() error { pushes++; return nil }}
					deps.Issued = tc.record(deps.Issued)
					if o, ok := deps.Issued.(*onceRecord); ok {
						once, o.locked = o, func() bool {
							short, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
							defer cancel()
							unlock, err := w.s.ledger.Lock(short)
							if err == nil {
								unlock()
								return false
							}
							return w.keyLockHeld()
						}
					}
					var st policyapply.Status
					var err error
					if finish {
						st, err = policyapply.Finish(ctx, policyapply.FinishRequest{Pending: &pend}, deps)
					} else {
						st, err = policyapply.Apply(ctx, policyapply.ApplyRequest{ListSet: ls, Received: w.rcv}, deps)
					}
					// As Session.run does after it, with a revoker that records.
					return st, revokeAfterGate(ctx, rv, w.s.rec, err, minted)
				})
				if err == nil || !strings.Contains(err.Error(), "read the issue record") || !strings.Contains(err.Error(), tc.want) {
					t.Errorf("err = %v", err)
				}
				if once != nil && !slices.Equal(once.underLock, []bool{false, true}) {
					t.Errorf("both locks held at each read of the issue record: %v, want the second read under them", once.underLock)
				}
				if opened != 0 || len(rv.calls) != 0 || pushes != 0 {
					t.Errorf("witnesses opened %d times, %d revoke calls, %d pushes", opened, len(rv.calls), pushes)
				}
				if after := w.accountToken(t); after != before {
					t.Error("the account was written")
				}
				issued, _, err := w.s.adm.Issued(ctx)
				must(t, err)
				if len(issued) != len(issuedBefore) {
					t.Errorf("minted %d credentials", len(issued)-len(issuedBefore))
				}
			})
		}
	}
}

// An apply that cannot take the key directory lock is refused and changes nothing.
func TestApplyRefusedWhileTheKeyLockIsHeld(t *testing.T) {
	w := newLiveWorld(t)
	before := w.account(t).ID
	unlock, err := w.keys.Lock(time.Second)
	must(t, err)
	defer unlock()
	old := probeLockWait
	probeLockWait = time.Second
	t.Cleanup(func() { probeLockWait = old })
	pushes := 0
	_, err = w.applyHooked(func() error { pushes++; return nil })
	if !errors.Is(err, ctlkeys.ErrLocked) {
		t.Errorf("err = %v", err)
	}
	rec, rerr := w.s.ledger.InForce()
	must(t, rerr)
	_, pending, rerr := w.s.ledger.Pending()
	must(t, rerr)
	if pushes != 0 || pending || rec.Generation != 0 || w.account(t).ID != before {
		t.Errorf("pushes %d, pending %v, generation %d, account changed %v", pushes, pending, rec.Generation, w.account(t).ID != before)
	}
}
