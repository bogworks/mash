package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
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

	"github.com/bogworks/mash/internal/admin"
	"github.com/bogworks/mash/internal/config"
	"github.com/bogworks/mash/internal/ctlkeys"
	"github.com/bogworks/mash/internal/sap"
	"github.com/bogworks/mash/internal/store"
	"github.com/bogworks/mash/internal/storedmsg"
)

// damageWorld is a mesh with the endpoint acme.demo.bad, whose record and issue record others write to.
type damageWorld struct {
	*confWorld
	addr sap.Address
	key  string
	kept string // a copy of its creds file
}

func newDamageWorld(t *testing.T) *damageWorld {
	t.Helper()
	prevRevoke, prevRevoked := revokeUsers, keyRevoked
	revokeUsers, keyRevoked = revokeUserKeys, revokedInAccount
	t.Cleanup(func() { revokeUsers, keyRevoked = prevRevoke, prevRevoked })
	d := &damageWorld{confWorld: newConfWorld(t, true)}
	d.do("endpoint", "create", "acme.demo.bad")
	var err error
	if d.addr, err = sap.ParseAddress("acme.demo.bad"); err != nil {
		t.Fatal(err)
	}
	if d.key, _, err = d.adm.UserOf(d.ctx, d.addr); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(d.creds())
	if err != nil {
		t.Fatal(err)
	}
	d.kept = filepath.Join(t.TempDir(), "kept")
	if err := os.WriteFile(d.kept, b, 0o600); err != nil {
		t.Fatal(err)
	}
	return d
}

func (d *damageWorld) creds() string {
	return filepath.Join(d.a.env["MASH_CONFIG_DIR"], "acme.demo.bad.creds")
}

func (d *damageWorld) put(bucket, key string) {
	d.t.Helper()
	if _, err := d.js.Publish(d.ctx, "$KV."+bucket+"."+key, []byte("{}")); err != nil {
		d.t.Fatal(err)
	}
}

func (d *damageWorld) damage() { d.put(store.DirectoryBucket, d.addr.Flat()) }

// flood pushes every signed entry of key out of the issue record.
func (d *damageWorld) flood(key string) {
	for range store.IssuedHistory {
		d.put(store.IssuedBucket, key)
	}
}

func (d *damageWorld) dropCreds() {
	d.t.Helper()
	if err := os.Rename(d.creds(), d.creds()+".away"); err != nil {
		d.t.Fatal(err)
	}
}

// overwrite damages the record all the time until the returned function is called.
func (d *damageWorld) overwrite() func() {
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
					_, _ = d.js.Publish(d.ctx, "$KV."+store.DirectoryBucket+"."+d.addr.Flat(), []byte("{}"))
				}
			}
		})
	}
	return sync.OnceFunc(func() { close(stop); wg.Wait() })
}

func (d *damageWorld) connects() bool {
	nc, err := nats.Connect(d.url, nats.UserCredentials(d.kept), nats.NoReconnect(), nats.Timeout(5*time.Second))
	if err == nil {
		nc.Close()
	}
	return err == nil
}

func (d *damageWorld) gone(keys ...string) {
	d.t.Helper()
	if d.connects() {
		d.t.Error("the credential still connects")
	}
	for _, k := range keys {
		if r, found, err := d.adm.IssuedByKey(d.ctx, k); err != nil || found && r.RevokedAt == "" {
			d.t.Errorf("the issue record of %.8s: %+v %v", k, r, err)
		}
	}
	if s, err := d.adm.RetireState(d.ctx, d.addr); err != nil || s != store.RetiredFinal {
		d.t.Errorf("the retired name: %q %v", s, err)
	}
	if _, err := d.js.Stream(d.ctx, d.addr.InboxStream()); err == nil {
		d.t.Error("the inbox is still there")
	}
	if r := d.run("endpoint", "create", "acme.demo.bad"); r.code != 1 {
		d.t.Errorf("the name was given again: %q", r.out)
	}
}

func (d *damageWorld) refused(want string) {
	d.t.Helper()
	r := d.run("endpoint", "delete", "acme.demo.bad", "--yes")
	if text := strings.Join(strings.Fields(r.errs), " "); r.code != 1 || !strings.Contains(text, want) || !strings.Contains(text, "nothing was changed") {
		d.t.Errorf("exit %d %q lacks %q", r.code, r.errs, want)
	}
	d.t.Log(r.errs)
	if s, err := d.adm.RetireState(d.ctx, d.addr); err != nil || s != "" {
		d.t.Errorf("the retired name: %q %v", s, err)
	}
	if _, err := d.js.Stream(d.ctx, d.addr.InboxStream()); err != nil {
		d.t.Errorf("the inbox: %v", err)
	}
}

// An endpoint that damages its own record all the time, and fills its issue record, does not keep its access by it.
func TestEndpointDeleteWithADamagedRecord(t *testing.T) {
	for name, prepare := range map[string]func(d *damageWorld){
		"issue record": func(d *damageWorld) { d.dropCreds() },
		"creds file":   func(d *damageWorld) { d.flood(d.key) },
		"session": func(d *damageWorld) {
			d.dropCreds()
			d.flood(d.key)
			nc, err := nats.Connect(d.url, nats.UserCredentials(d.kept), nats.NoReconnect())
			if err != nil {
				d.t.Fatal(err)
			}
			d.t.Cleanup(nc.Close)
		},
	} {
		t.Run(name, func(t *testing.T) {
			d := newDamageWorld(t)
			prepare(d)
			d.damage()
			stop := d.overwrite()
			defer stop()
			r := d.run("endpoint", "delete", "acme.demo.bad", "--yes")
			stop()
			if r.code != 0 || strings.Contains(r.out, "keys of it") {
				t.Fatalf("exit %d %q %q", r.code, r.out, r.errs)
			}
			d.gone(d.key)
			// What was written after the removal is cleaned up by the next run, or there is nothing left.
			d.damage()
			d.do("endpoint", "delete", "acme.demo.bad", "--yes")
			d.gone(d.key)
		})
	}
}

// The record was good when delete read it, and is damaged before the removal holds the name's lock.
func TestEndpointDeleteWhileItsRecordIsDamaged(t *testing.T) {
	d := newDamageWorld(t)
	n := 0
	afterRetireRead = func() { n++; d.damage() }
	t.Cleanup(func() { afterRetireRead = nil })
	d.do("endpoint", "delete", "acme.demo.bad", "--yes")
	if n != 1 {
		t.Errorf("the seam ran %d times", n)
	}
	d.gone(d.key)
}

func TestEndpointDeleteOfADamagedRecordNeedsATrustedKey(t *testing.T) {
	d := newDamageWorld(t)
	d.dropCreds()
	d.flood(d.key)
	d.damage()
	d.refused("no trusted source names its key")
	if r := d.run("endpoint", "delete", "acme.demo.bad", "--dry-run"); r.code != 1 {
		t.Errorf("the dry run: %d %q", r.code, r.out)
	}
	if !d.connects() {
		t.Error("the key was cancelled")
	}
}

// Every key that the administrator gave to the endpoint is cancelled.
func TestEndpointDeleteOfADamagedRecordWithTwoKeys(t *testing.T) {
	d := newDamageWorld(t)
	kp, err := nkeys.CreateUser()
	if err != nil {
		t.Fatal(err)
	}
	second, _ := kp.PublicKey()
	if err := d.adm.RecordIssued(d.ctx, store.Issued{PublicKey: second, Address: d.addr.Flat(), Kind: store.IssuedEndpoint}); err != nil {
		t.Fatal(err)
	}
	d.damage()
	r := d.run("endpoint", "delete", "acme.demo.bad", "--yes")
	if r.code != 0 || !strings.Contains(r.out, "2 keys of it were cancelled.\n") {
		t.Fatalf("exit %d %q %q", r.code, r.out, r.errs)
	}
	d.gone(d.key, second)
	for _, k := range []string{d.key, second} {
		if got := revokedNow(d, k); !got {
			t.Errorf("the account does not cancel %.8s", k)
		}
	}
}

func (d *damageWorld) config() (config.Config, func(string) string) {
	d.t.Helper()
	env := func(k string) string { return d.a.env[k] }
	cfg, err := loadCtlConfig(env, func(k string) (string, bool) { v, ok := d.a.env[k]; return v, ok }, true)
	if err != nil {
		d.t.Fatal(err)
	}
	return cfg, env
}

func revokedNow(d *damageWorld, key string) bool {
	d.t.Helper()
	cfg, env := d.config()
	is, err := revokedInAccount(d.ctx, cfg, env, serverCount(cfg), key)
	if err != nil {
		d.t.Fatal(err)
	}
	return is
}

// When the only key that is known is cancelled, a newer one may have been pushed out of the issue record.
func TestEndpointDeleteOfADamagedRecordWithAHiddenKey(t *testing.T) {
	d := newDamageWorld(t)
	d.dropCreds()
	kp, err := nkeys.CreateUser()
	if err != nil {
		t.Fatal(err)
	}
	old, _ := kp.PublicKey()
	if err := d.adm.RecordIssued(d.ctx, store.Issued{PublicKey: old, Address: d.addr.Flat(), Kind: store.IssuedEndpoint}); err != nil {
		t.Fatal(err)
	}
	if err := d.adm.MarkRevoked(d.ctx, old, time.Now()); err != nil {
		t.Fatal(err)
	}
	d.flood(d.key)
	d.damage()
	d.refused("it may have a newer one")
	if !d.connects() {
		t.Error("the key was cancelled")
	}
}

// A removal that stopped after the key was cancelled is finished, also when another endpoint has overwritten the record.
func TestEndpointDeleteAgainAfterTheRecordWasDamaged(t *testing.T) {
	d := newDamageWorld(t)
	d.dropCreds()
	d.stopAfterRevocation()
	d.flood(d.key)
	d.damage()
	d.do("endpoint", "delete", "acme.demo.bad", "--yes")
	d.gone()
}

func (d *damageWorld) dropRecord() {
	d.t.Helper()
	st, err := d.js.Stream(d.ctx, "KV_"+store.DirectoryBucket)
	if err != nil {
		d.t.Fatal(err)
	}
	if err := st.Purge(d.ctx, jetstream.WithPurgeSubject("$KV."+store.DirectoryBucket+"."+d.addr.Flat())); err != nil {
		d.t.Fatal(err)
	}
}

// An entry in the retired names that nobody signed starts no removal: without a key from elsewhere nothing is changed, and
// with one that key is cancelled first. A removal that 0.6.5 left unfinished looks the same.
func TestEndpointDeleteWithAnUnsignedRetiredName(t *testing.T) {
	d := newDamageWorld(t)
	d.dropRecord()
	d.put(store.RetiredBucket, d.addr.Flat())
	issued, err := os.ReadFile(d.creds())
	if err != nil {
		t.Fatal(err)
	}
	d.dropCreds()
	d.flood(d.key)
	r := d.run("endpoint", "delete", "acme.demo.bad", "--yes")
	if text := strings.Join(strings.Fields(r.errs), " "); r.code != 1 || !strings.Contains(text, "no key was cancelled and nothing was changed") {
		t.Errorf("exit %d %q", r.code, r.errs)
	}
	t.Log(r.errs)
	if s, err := d.adm.RetireState(d.ctx, d.addr); err != nil || s != admin.RetireUnsigned {
		t.Errorf("the retired name: %q %v", s, err)
	}
	if _, err := d.js.Stream(d.ctx, d.addr.InboxStream()); err != nil {
		t.Errorf("the inbox: %v", err)
	}
	if !d.connects() {
		t.Error("the key was cancelled")
	}

	if err := os.WriteFile(d.creds(), issued, 0o600); err != nil {
		t.Fatal(err)
	}
	d.do("endpoint", "delete", "acme.demo.bad", "--yes")
	d.gone()
	if !revokedNow(d, d.key) {
		t.Error("the account does not cancel the key")
	}
}

// A signed marker says that a removal began, not that the key was cancelled.
func TestEndpointDeleteFinishesAPendingRemoval(t *testing.T) {
	d := newDamageWorld(t)
	b, err := json.Marshal(store.Retired{Owner: d.addr.Owner, Group: d.addr.Group, Instance: d.addr.Instance, User: d.key, RetiredAt: "2026-01-01T00:00:00Z", State: store.RetiredPending})
	if err != nil {
		t.Fatal(err)
	}
	cfg, env := d.config()
	ks, err := openKeys(cfg, env)
	if err != nil {
		t.Fatal(err)
	}
	kp, _, err := ks.Account()
	if err != nil {
		t.Fatal(err)
	}
	defer kp.Wipe()
	if _, err := storedmsg.PutEntry(d.ctx, d.js, kp, store.RetiredBucket, d.addr.Flat(), b, 0); err != nil {
		t.Fatal(err)
	}
	d.dropRecord()
	d.do("endpoint", "delete", "acme.demo.bad", "--yes")
	d.gone(d.key)
	if !revokedNow(d, d.key) {
		t.Error("the account does not cancel the key")
	}
}

// stopAfterRevocation is a removal that stops once the key is cancelled.
func (d *damageWorld) stopAfterRevocation() {
	d.t.Helper()
	cfg, env := d.config()
	ctx, cancel := context.WithCancel(d.ctx)
	stopped := d.adm.WithRevoker(func(ctx context.Context, u string) error {
		_, err := revokeUserKeys(ctx, cfg, env, serverCount(cfg), []string{u}, io.Discard, nil)
		defer cancel()
		if err == nil {
			err = d.adm.MarkRevoked(d.ctx, u, time.Now())
		}
		return err
	})
	if err := stopped.DeprovisionIfUser(ctx, d.addr, d.key); err == nil {
		d.t.Fatal("the removal did not stop")
	}
	if s, err := d.adm.RetireState(d.ctx, d.addr); err != nil || s != store.RetiredPending {
		d.t.Fatalf("the retired name: %q %v", s, err)
	}
}

// The entry that says a key is cancelled can be the one that fills its history. That does not stop the next run.
func TestEndpointDeleteAgainWithAFullHistory(t *testing.T) {
	d := newDamageWorld(t)
	rec, _, err := d.adm.IssuedByKey(d.ctx, d.key)
	if err != nil {
		t.Fatal(err)
	}
	for range store.IssuedHistory - 2 {
		if err := d.adm.RecordIssued(d.ctx, rec); err != nil {
			t.Fatal(err)
		}
	}
	d.stopAfterRevocation()
	if h, _, err := d.adm.IssuedHistoryByKey(d.ctx, d.key); err != nil || !h.Truncated {
		t.Fatalf("the history is not full: %+v %v", h, err)
	}
	d.do("endpoint", "delete", "acme.demo.bad", "--yes")
	d.gone(d.key)
}

// An entry under a name that no endpoint can have is one unreadable entry: list and doctor go on with the others.
func TestAnEntryWithAnOddNameDoesNotStopTheLists(t *testing.T) {
	d := newDamageWorld(t)
	d.put(store.DirectoryBucket, "a~b")
	if r := d.run("endpoint", "list"); !strings.Contains(r.out, "acme.demo.bad") || !strings.Contains(strings.Join(strings.Fields(r.errs), " "), "skipping directory record a~b: not the name of an endpoint") {
		t.Errorf("list: exit %d %q %q", r.code, r.out, r.errs)
	}
	r := d.run("doctor")
	if got := strings.Join(strings.Fields(r.out), " "); r.code != 1 || !strings.Contains(got, "endpoints FAIL 1 endpoint record is unreadable: a~b") || strings.Contains(got, "invalid key") {
		t.Errorf("doctor: exit %d %q", r.code, r.out)
	}
	t.Log("\n" + r.out)
}

// doctor says so when it cannot tell which keys are cancelled.
func TestDoctorSaysThatCancelledKeysWereNotChecked(t *testing.T) {
	d := newDamageWorld(t)
	doctor := func() string {
		t.Helper()
		r := d.run("doctor")
		return strings.Join(strings.Fields(r.out), " ")
	}
	if got := doctor(); strings.Contains(got, "not checked") {
		t.Fatalf("a healthy one: %q", got)
	}
	prev := readAccountCopies
	readAccountCopies = func(context.Context, config.Config, func(string) string, *ctlkeys.Authority) ([]*jwt.AccountClaims, error) {
		return nil, errors.New("1 of 2 servers did not answer")
	}
	got := doctor()
	readAccountCopies = prev
	if !strings.Contains(got, "endpoints FAIL cancelled keys were not checked: 1 of 2 servers did not answer") {
		t.Errorf("no account: %q", got)
	}
	cfg, env := d.config()
	if _, err := revokeUserKeys(d.ctx, cfg, env, serverCount(cfg), []string{d.key}, io.Discard, nil); err != nil {
		t.Fatal(err)
	}
	if got := doctor(); !strings.Contains(got, "the key of 1 endpoint is cancelled: acme.demo.bad") {
		t.Errorf("a cancelled key: %q", got)
	}
	if err := d.js.DeleteStream(d.ctx, "KV_"+store.IssuedBucket); err != nil {
		t.Fatal(err)
	}
	if _, err := d.js.CreateStream(d.ctx, jetstream.StreamConfig{Name: "KV_" + store.IssuedBucket}); err != nil { // not a bucket
		t.Fatal(err)
	}
	rec := store.Record{Owner: d.addr.Owner, Group: d.addr.Group, Instance: d.addr.Instance, User: d.key}
	if got, err := cancelledRecords(d.ctx, d.adm, cfg, env, []store.Record{rec}); err == nil || len(got) != 0 {
		t.Errorf("an unusable issue record: %q %v", got, err)
	}
}

// Before the script has run nothing is signed. doctor gives its command once.
func TestDoctorGivesTheSigningCommandOnce(t *testing.T) {
	d := newDamageWorld(t)
	for _, bucket := range []string{store.IssuedBucket, store.DirectoryBucket} {
		st, err := d.js.Stream(d.ctx, "KV_"+bucket)
		if err != nil {
			t.Fatal(err)
		}
		in, err := st.Info(d.ctx, jetstream.WithSubjectFilter("$KV."+bucket+".>"))
		if err != nil {
			t.Fatal(err)
		}
		for subject := range in.State.Subjects {
			m, err := st.GetLastMsgForSubject(d.ctx, subject)
			if err != nil {
				t.Fatal(err)
			}
			for range store.IssuedHistory { // until no signed one is left
				if _, err := d.js.Publish(d.ctx, subject, m.Data); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
	r := d.run("doctor")
	got := strings.Join(strings.Fields(r.out+r.errs), " ")
	if r.code != 1 || strings.Count(got, storedmsg.SignCommand) != 1 || !strings.Contains(got, "the endpoint records are not signed yet") || !strings.Contains(got, "keys FAIL the issue record is not signed yet") {
		t.Errorf("exit %d\n%s%s", r.code, r.out, r.errs)
	}
	t.Log("\n" + r.out)
}
