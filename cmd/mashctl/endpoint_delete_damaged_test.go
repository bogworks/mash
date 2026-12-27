package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nats-io/jwt/v2"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/nats-io/nkeys"

	"github.com/bogworks/mash/internal/admin"
	"github.com/bogworks/mash/internal/apply"
	"github.com/bogworks/mash/internal/config"
	"github.com/bogworks/mash/internal/ctl"
	"github.com/bogworks/mash/internal/ctlkeys"
	"github.com/bogworks/mash/internal/sap"
	"github.com/bogworks/mash/internal/store"
	"github.com/bogworks/mash/internal/storedmsg"
	"github.com/bogworks/mash/internal/testenv"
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
	prev := revokeUsers
	revokeUsers = revokeUserKeys
	t.Cleanup(func() { revokeUsers = prev })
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

func (d *damageWorld) refused(want string) string {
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
	return strings.Join(strings.Fields(r.errs), " ")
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

// The key in the signed record that delete read is cancelled too when that record is damaged afterwards and the issue
// record does not name the key any more, beside every other key that it names.
func TestEndpointDeleteKeepsTheKeyOfTheSignedRecord(t *testing.T) {
	for name, c := range map[string]struct{ older, renewed bool }{"alone": {}, "beside an older key": {older: true}, "renewed, beside an older key": {true, true}} {
		t.Run(name, func(t *testing.T) {
			d := newDamageWorld(t)
			d.dropCreds()
			keys := []string{d.key}
			if c.older {
				keys = append(keys, d.olderKey())
			}
			if c.renewed {
				d.renewed()
			}
			afterRetireRead = func() { d.flood(d.key); d.damage() }
			t.Cleanup(func() { afterRetireRead = nil })
			r := d.run("endpoint", "delete", "acme.demo.bad", "--yes")
			if r.code != 0 {
				t.Fatalf("exit %d %q %q", r.code, r.out, r.errs)
			}
			if d.connects() {
				t.Error("the credential still connects")
			}
			for _, k := range keys {
				if !revokedNow(d, k) {
					t.Errorf("the account does not cancel %.8s", k)
				}
			}
		})
	}
}

// stopped checks that delete ended with exit 1 after it cancelled the keys, says so with their names, and left the record,
// the inbox and the name as they were.
func (d *damageWorld) stopped(why, hint string, keys ...string) {
	d.t.Helper()
	_, noCreds := os.Stat(d.creds())
	r := d.run("endpoint", "delete", "acme.demo.bad", "--yes")
	d.t.Log(r.errs)
	text := strings.Join(strings.Fields(r.errs), " ")
	for _, want := range append([]string{"acme.demo.bad was not deleted: " + why, "cancelled and nothing else was changed", "hint: " + hint}, keys...) {
		if !strings.Contains(text, want) {
			d.t.Errorf("lacks %q", want)
		}
	}
	if r.code != 1 || strings.Contains(r.out, "Deleted endpoint") || strings.Contains(text, "nothing was changed") {
		d.t.Errorf("exit %d %q", r.code, r.out)
	}
	for _, k := range keys {
		if !revokedNow(d, k) {
			d.t.Errorf("the account does not cancel %.8s", k)
		}
	}
	if s, err := d.adm.RetireState(d.ctx, d.addr); err != nil || s != "" {
		d.t.Errorf("the retired name: %q %v", s, err)
	}
	if _, err := d.js.Stream(d.ctx, d.addr.InboxStream()); err != nil {
		d.t.Errorf("the inbox: %v", err)
	}
	if ok, err := d.adm.Exists(d.ctx, d.addr); err != nil || !ok {
		d.t.Errorf("the record: %v %v", ok, err)
	}
	if _, err := os.Stat(d.creds()); err != nil && noCreds == nil {
		d.t.Errorf("the creds file: %v", err)
	}
}

// olderKey is another key that the issue record gives to the endpoint, not cancelled.
func (d *damageWorld) olderKey() string {
	d.t.Helper()
	k := newUserKey(d.t)
	if err := d.adm.RecordIssued(d.ctx, store.Issued{PublicKey: k, Address: d.addr.Flat(), Kind: store.IssuedEndpoint}); err != nil {
		d.t.Fatal(err)
	}
	return k
}

// When the issue record cannot be read in time, delete cancels the keys that it knows and removes nothing. With more time
// it cancels the others too and removes the endpoint. It does not matter when the directory record was damaged.
func TestEndpointDeleteStopsWhenTheIssueRecordWasNotRead(t *testing.T) {
	for name, before := range map[string]bool{"damaged before": true, "damaged while the prompt is open": false} {
		t.Run(name, func(t *testing.T) {
			d := newDamageWorld(t)
			older := d.olderKey()
			unread := func() { issueShare = func(context.Context) time.Duration { return 0 } }
			t.Cleanup(func() { issueShare, afterRetireRead = adminShare, nil })
			if before {
				d.damage()
				unread()
				r := d.run("endpoint", "delete", "acme.demo.bad", "--dry-run")
				if text := strings.Join(strings.Fields(r.errs), " "); r.code != 1 || !strings.Contains(text, "would not be deleted: the issue record could not be read in time") || !strings.Contains(text, "only the known key would be cancelled: "+d.key) || revokedNow(d, d.key) {
					t.Errorf("the dry run: exit %d %q", r.code, r.errs)
				}
			} else {
				afterRetireRead = func() { d.damage(); unread() }
			}
			d.stopped("the issue record could not be read in time", "run it again with a longer admin_timeout", d.key)
			if revokedNow(d, older) {
				t.Error("the other key was cancelled, so the rest of this test shows nothing")
			}
			issueShare, afterRetireRead = adminShare, nil
			d.do("endpoint", "delete", "acme.demo.bad", "--yes")
			d.gone(d.key, older)
			if !revokedNow(d, older) {
				t.Error("the other key still works")
			}
		})
	}
}

// Another key of the endpoint may be hidden by unsigned entries while one is known: delete cancels the known one, names the
// other and removes nothing, and the way out in docs/operations.md cancels the other.
func TestEndpointDeleteStopsWhenAKeyIsHidden(t *testing.T) {
	d := newDamageWorld(t)
	d.dropCreds()
	older := d.olderKey()
	d.flood(d.key)
	d.damage()
	d.stopped("unsigned entries fill the issue record of 1 key", "see docs/operations.md, A key that the issue record hides, for "+d.key, older)
	if !d.connects() {
		t.Fatal("the hidden key was cancelled, so the rest of this test shows nothing")
	}
	if out, code := d.signRecords("-address", "acme.demo.bad", "-key", "acme.demo.bad="+d.key); code != 0 {
		t.Fatalf("the script: exit %d: %s", code, out)
	}
	d.do("endpoint", "delete", "acme.demo.bad", "--yes")
	d.gone()
	for _, k := range []string{older, d.key} {
		if !revokedNow(d, k) {
			t.Errorf("the account does not cancel %.8s", k)
		}
	}
}

// renewed leaves the endpoint as a renewal that keeps the key does: the account cancels what was issued before, and the
// credential is newer.
func (d *damageWorld) renewed() {
	d.t.Helper()
	cfg, env := d.config()
	if _, err := revokeUserKeys(d.ctx, cfg, env, serverCount(cfg), []string{d.key}, io.Discard, func(string) time.Time { return time.Now().Add(-10 * time.Minute) }, nil); err != nil {
		d.t.Fatal(err)
	}
	if !revokedNow(d, d.key) || !d.connects() {
		d.t.Fatal("not a renewed key: the account does not cancel it, or its credential does not connect")
	}
}

// A revocation says nothing of a credential that the key got afterwards. A hidden key that has one stops delete too, and
// the way out cancels it.
func TestEndpointDeleteStopsWhenARenewedKeyIsHidden(t *testing.T) {
	d := newDamageWorld(t)
	d.dropCreds()
	older := d.olderKey()
	d.renewed()
	d.flood(d.key)
	d.damage()
	d.stopped("unsigned entries fill the issue record of 1 key, of which a cancelled one may have been renewed", "see docs/operations.md, A key that the issue record hides, for "+d.key, older)
	if !d.connects() {
		t.Fatal("the hidden key was cancelled, so the rest of this test shows nothing")
	}
	if out, code := d.signRecords("-address", "acme.demo.bad", "-key", "acme.demo.bad="+d.key); code != 0 {
		t.Fatalf("the script: exit %d: %s", code, out)
	}
	d.do("endpoint", "delete", "acme.demo.bad", "--yes")
	d.gone()

	// Cancelled for every issue time, it is no longer a hidden key of another endpoint.
	d.do("endpoint", "create", "acme.demo.next")
	d.put(store.DirectoryBucket, "acme_demo_next")
	d.do("endpoint", "delete", "acme.demo.next", "--yes")
}

// When delete stops because there may be other keys and cannot take back its entry in the retired names, it says so.
func TestEndpointDeleteThatStopsSaysWhatIsLeft(t *testing.T) {
	d := newDamageWorld(t)
	older := d.olderKey()
	d.dropCreds()
	d.flood(d.key)
	d.damage()
	prev := revokeUsers
	var lose func() // set inside the removal, run after its revocation
	revokeUsers = func(ctx context.Context, cfg config.Config, env func(string) string, servers int, keys []string, out io.Writer, at func(string) time.Time, check func(context.Context) error) (int, error) {
		fmt.Fprintln(out, "warning: said by the revocation")
		n, err := prev(ctx, cfg, env, servers, keys, out, at, check)
		if lose != nil {
			lose()
		}
		return n, err
	}
	beforeRetireRevoke = func() { // the name's lock is lost once the known key is cancelled
		lose = func() {
			kv, err := d.js.KeyValue(d.ctx, store.LeaseBucket)
			if err == nil {
				err = kv.Delete(d.ctx, "limits-lock."+d.addr.Flat())
			}
			if err != nil {
				t.Error(err)
			}
		}
	}
	t.Cleanup(func() { revokeUsers, beforeRetireRevoke = prev, nil })
	r := d.run("endpoint", "delete", "acme.demo.bad", "--yes")
	t.Log(r.errs)
	text := strings.Join(strings.Fields(r.errs), " ")
	for _, want := range []string{"warning: said by the revocation", "acme.demo.bad was not deleted: ", "the known key is cancelled: " + older, "The entry in the retired names that this removal wrote could not be taken away", "hint: mashctl endpoint delete acme.demo.bad"} {
		if !strings.Contains(text, want) {
			t.Errorf("lacks %q", want)
		}
	}
	if r.code != 1 || strings.Contains(text, "nothing else was changed") {
		t.Errorf("exit %d", r.code)
	}
	if s, err := d.adm.RetireState(d.ctx, d.addr); err != nil || s != store.RetiredPending {
		t.Errorf("the retired name: %q %v", s, err)
	}
	beforeRetireRevoke, lose = nil, nil
	r = d.run("endpoint", "delete", "acme.demo.bad", "--yes")
	if text := strings.Join(strings.Fields(r.errs), " "); r.code != 1 || !strings.Contains(text, "acme.demo.bad is deleted and its known key cancelled") || !strings.Contains(text, d.key) {
		t.Errorf("again: exit %d %q %q", r.code, r.out, r.errs)
	}
}

// A removal that began has retired the name, so the way out is closed: delete finishes it, and names the hidden key.
func TestEndpointDeleteFinishesAPendingRemovalWithAHiddenKey(t *testing.T) {
	d := newDamageWorld(t)
	hidden := newUserKey(t)
	d.flood(hidden)
	d.pending(d.key)
	d.damage()
	r := d.run("endpoint", "delete", "acme.demo.bad", "--yes")
	t.Log(r.errs)
	text := strings.Join(strings.Fields(r.errs), " ")
	if !strings.Contains(r.errs, d.creds()+".deleted") {
		t.Error("does not say where the creds file went")
	}
	if r.code != 1 || !strings.Contains(text, "acme.demo.bad is deleted and its known key cancelled, but unsigned entries fill the issue record of 1 key") || !strings.Contains(text, hidden) {
		t.Errorf("exit %d %q %q", r.code, r.out, r.errs)
	}
	d.gone(d.key)
}

// While another record is unreadable, nothing says whose the hidden key is: also a removal that began stops then, and it
// finishes when that record is repaired.
func TestEndpointDeleteOfAPendingRemovalWaitsForAnotherRecord(t *testing.T) {
	d := newDamageWorld(t)
	d.dropCreds()
	d.do("endpoint", "create", "acme.demo.other")
	hidden := newUserKey(t)
	d.flood(hidden)
	d.pending(d.key)
	d.damage()
	d.put(store.DirectoryBucket, "acme_demo_other")
	r := d.run("endpoint", "delete", "acme.demo.bad", "--yes")
	t.Log(r.errs)
	text := strings.Join(strings.Fields(r.errs), " ")
	if r.code != 1 || !strings.Contains(text, "acme.demo.bad was not deleted: whose the unknown keys are could not be checked: unreadable: acme.demo.other") || !strings.Contains(text, "hint: run it again") || strings.Contains(text, hidden) {
		t.Errorf("exit %d %q %q", r.code, r.out, r.errs)
	}
	if !revokedNow(d, d.key) {
		t.Error("the account does not cancel the known key")
	}
	if s, err := d.adm.RetireState(d.ctx, d.addr); err != nil || s != store.RetiredPending {
		t.Errorf("the retired name: %q %v", s, err)
	}
	if _, err := d.js.Stream(d.ctx, d.addr.InboxStream()); err != nil {
		t.Errorf("the inbox: %v", err)
	}
	if ok, err := d.adm.Exists(d.ctx, d.addr); err != nil || !ok {
		t.Errorf("the record: %v %v", ok, err)
	}

	if out, code := d.signRecords("-address", "acme.demo.other"); code != 0 {
		t.Fatalf("the script: exit %d: %s", code, out)
	}
	r = d.run("endpoint", "delete", "acme.demo.bad", "--yes")
	if text := strings.Join(strings.Fields(r.errs), " "); r.code != 1 || !strings.Contains(text, "acme.demo.bad is deleted and its known key cancelled") || !strings.Contains(text, hidden) {
		t.Errorf("after the repair: exit %d %q %q", r.code, r.out, r.errs)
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
	is, err := keyRevokedAt(d.ctx, cfg, env, serverCount(cfg), key, revReadFull)
	if err != nil {
		d.t.Fatal(err)
	}
	return is.All
}

// The keys that are known of the endpoint are cancelled and the record of its newest one is pushed out: delete does not say
// it is removed. It names the key, and the way of docs/operations.md finishes the removal.
func TestEndpointDeleteOfADamagedRecordWithAHiddenKey(t *testing.T) {
	d := newDamageWorld(t)
	d.dropCreds()
	d.cancelledKey()
	const newer = "it may have a newer one"

	d.do("endpoint", "create", "acme.demo.other")
	other, err := sap.ParseAddress("acme.demo.other")
	if err != nil {
		t.Fatal(err)
	}
	otherKey, _, err := d.adm.UserOf(d.ctx, other)
	if err != nil {
		t.Fatal(err)
	}
	d.flood(d.key)
	d.flood(otherKey)
	d.damage()
	errs := d.refused(newer)
	if !strings.Contains(errs, "for "+d.key) || strings.Contains(errs, otherKey) {
		t.Errorf("not its key, or the key of another endpoint: %q", errs)
	}

	// While the record of the other one is unreadable too, no key is named.
	d.put(store.DirectoryBucket, other.Flat())
	if errs := d.refused("could not be checked: unreadable: acme.demo.other"); strings.Contains(errs, d.key) || strings.Contains(errs, otherKey) || !strings.Contains(errs, "hint: run it again") {
		t.Errorf("names a key: %q", errs)
	}
	if !d.connects() {
		t.Error("the key was cancelled")
	}
}

// signRecords runs the script signrecords with the configuration of the administrator.
func (d *damageWorld) signRecords(args ...string) (string, int) {
	d.t.Helper()
	bin := filepath.Join(d.t.TempDir(), "signrecords")
	if out, err := exec.Command("go", "build", "-o", bin, "../../scripts/signrecords").CombinedOutput(); err != nil {
		d.t.Fatalf("go build: %v\n%s", err, out)
	}
	cmd := exec.Command(bin, args...)
	for k, v := range d.a.env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	out, err := cmd.CombinedOutput()
	if err != nil && cmd.ProcessState == nil {
		d.t.Fatal(err)
	}
	d.t.Logf("signrecords %s\n%s", strings.Join(args, " "), out)
	return strings.Join(strings.Fields(string(out)), " "), cmd.ProcessState.ExitCode()
}

// The way out of docs/operations.md, "A key that the issue record hides": the administrator gives the key to the script,
// then the delete cancels it. That works for one key: afterwards the name is retired.
func TestEndpointDeleteOfAKeyThatTheIssueRecordHides(t *testing.T) {
	d := newDamageWorld(t)
	d.dropCreds()
	d.cancelledKey()
	other := newUserKey(t)
	d.flood(d.key)
	d.flood(other)
	d.damage()
	if errs := d.refused("hint: see docs/operations.md, A key that the issue record hides, for "); !strings.Contains(errs, d.key) || !strings.Contains(errs, other) {
		t.Errorf("does not name both keys: %q", errs)
	}
	if out, code := d.signRecords("-address", "acme.demo.bad", "-key", "acme.demo.bad="+d.key); code != 0 {
		t.Fatalf("exit %d: %s", code, out)
	}
	d.do("endpoint", "delete", "acme.demo.bad", "--yes")
	d.gone(d.key)
	if out, code := d.signRecords("-address", "acme.demo.bad", "-key", "acme.demo.bad="+other); code != 1 || !strings.Contains(out, "is being or was removed") {
		t.Errorf("exit %d: %s", code, out)
	}
}

// An endpoint can fill the issue record with keys. When it can't be read in time, the refusal says so and names the
// setting, and with more time the removal works.
func TestEndpointDeleteWhenTheIssueRecordTakesTooLong(t *testing.T) {
	d := newDamageWorld(t)
	d.dropCreds()
	var key string
	for range 400 {
		key = newUserKey(t)
		for range store.IssuedHistory {
			if _, err := d.js.PublishAsync("$KV."+store.IssuedBucket+"."+key, []byte("{}")); err != nil {
				t.Fatal(err)
			}
		}
		<-d.js.PublishAsyncComplete()
	}
	d.damage()
	d.a.env["MASH_SERVER"] = testenv.NewRTTProxy(t, d.url, 36*time.Millisecond).URL()
	d.a.env["MASH_ADMIN_TIMEOUT"] = "24s" // reading the account takes several seconds of it
	if errs := d.refused("the issue record could not be read in time"); !strings.Contains(errs, "hint: run it again with a longer admin_timeout, such as MASH_ADMIN_TIMEOUT=30m") {
		t.Errorf("no way out: %q", errs)
	}
	if out, code := d.signRecords("-address", "acme.demo.bad", "-timeout", "5s"); code != 1 || !strings.Contains(out, "The time ran out. Run it again with a longer -timeout.") {
		t.Errorf("the script: exit %d: %s", code, out)
	}
	d.a.env["MASH_ADMIN_TIMEOUT"] = "30m"
	d.stopped("unsigned entries fill the issue record of 400 keys", "see docs/operations.md, A key that the issue record hides, for ", d.key)
	if out, code := d.signRecords("-address", "acme.demo.bad", "-key", "acme.demo.bad="+key, "-timeout", "30m"); code != 0 {
		t.Fatalf("the script: exit %d: %s", code, out)
	}
	d.do("endpoint", "delete", "acme.demo.bad", "--yes")
	d.gone(d.key)
}

// The clock of an older mashctl may have stood ahead when it issued a credential. Its entry is not signed, and the one
// that the script signs later has an earlier time: the key is then cancelled for every issue time. An ordinary entry of
// an older mashctl is a moment later than the credential, and the key is cancelled up to now as before.
func TestAKeyThatAnOlderMashctlDatedAhead(t *testing.T) {
	for name, c := range map[string]struct {
		after  time.Duration // the entry of the older mashctl, after now
		forAll bool
	}{
		"ahead":    {24 * time.Hour, true},
		"ordinary": {-time.Hour + 2*time.Second, false},
	} {
		t.Run(name, func(t *testing.T) {
			d := newDamageWorld(t)
			keep := func(n int64) { // with 1 the entry of the older mashctl replaces the signed one
				t.Helper()
				s, err := d.js.Stream(d.ctx, store.IssuedStreamName)
				if err != nil {
					t.Fatal(err)
				}
				sc := s.CachedInfo().Config
				sc.MaxMsgsPerSubject = n
				if _, err := d.js.UpdateStream(d.ctx, sc); err != nil {
					t.Fatal(err)
				}
			}
			keep(1)
			rec := store.Issued{PublicKey: d.key, Address: d.addr.Flat(), Owner: d.addr.Owner, Kind: store.IssuedEndpoint, Tags: []string{},
				Purpose: store.PurposeIssue, IssuedAt: time.Now().Add(c.after).UTC().Format(time.RFC3339)}
			b, err := json.Marshal(rec)
			if err == nil {
				_, err = d.js.Publish(d.ctx, "$KV."+store.IssuedBucket+"."+d.key, b)
			}
			if err != nil {
				t.Fatal(err)
			}
			keep(store.IssuedHistory)
			rec.IssuedAt = time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)
			if err := d.adm.RecordIssued(d.ctx, rec); err != nil {
				t.Fatal(err)
			}
			if r := d.run("endpoint", "delete", "acme.demo.bad", "--yes"); r.code != 0 || r.errs != "" {
				t.Fatalf("exit %d\n%s%s", r.code, r.out, r.errs)
			}
			cfg, env := d.config()
			at, err := accountRevocations(d.ctx, cfg, env, serverCount(cfg))
			if err != nil || at[d.key].Equal(ctl.RevokedForAll) != c.forAll || !c.forAll && time.Since(at[d.key]).Abs() > time.Minute {
				t.Errorf("cancelled up to %s: %v", at[d.key], err)
			}
			if d.connects() {
				t.Error("the credential still connects")
			}
		})
	}
}

// An endpoint can fill the history of its own key, and then nothing says whether a credential of it is dated ahead. A key
// that is given up is cancelled for every issue time, also when a run that stopped has cancelled it up to its own time.
func TestAKeyWithAFullHistoryIsCancelledForEveryIssueTime(t *testing.T) {
	before := func() time.Time { return time.Now().Add(-10 * time.Minute) }
	prevRetire, prevReissue := retireRevokeNow, epRevokeNow
	retireRevokeNow, epRevokeNow = before, before
	t.Cleanup(func() { retireRevokeNow, epRevokeNow = prevRetire, prevReissue })
	del := []string{"endpoint", "delete", "acme.demo.bad", "--yes"}
	for name, c := range map[string]struct {
		prepare func(d *damageWorld)
		args    []string
		signed  bool // a signed entry is left
	}{
		"delete": {func(d *damageWorld) { d.flood(d.key) }, del, false},
		"delete, one signed entry left": {func(d *damageWorld) { // without max_issued_at, which would make the times known
			d.flood(d.key)
			b, err := json.Marshal(store.Issued{PublicKey: d.key, Address: d.addr.Flat(), Owner: d.addr.Owner, Kind: store.IssuedEndpoint,
				Tags: []string{}, Purpose: store.PurposeIssue, IssuedAt: time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)})
			if err != nil {
				d.t.Fatal(err)
			}
			kv, err := testenv.SignedBy(d.ctx, d.js, store.IssuedBucket, keysAccountKey(d.t, d.a.src.ks))
			if err != nil {
				d.t.Fatal(err)
			}
			if _, err := kv.Put(d.ctx, d.key, b); err != nil {
				d.t.Fatal(err)
			}
		}, del, true},
		"delete after a run that stopped": {func(d *damageWorld) {
			cfg, env := d.config()
			if _, err := revokeUserKeys(d.ctx, cfg, env, serverCount(cfg), []string{d.key}, io.Discard, func(string) time.Time { return before() }, nil); err != nil {
				d.t.Fatal(err)
			}
			d.flood(d.key)
		}, del, false},
		"reissue": {func(d *damageWorld) { d.flood(d.key) }, []string{"endpoint", "reissue", "acme.demo.bad"}, false},
	} {
		t.Run(name, func(t *testing.T) {
			d := newDamageWorld(t)
			c.prepare(d)
			if !d.connects() {
				t.Fatal("the credential does not connect before")
			}
			r := d.run(c.args...)
			if r.code != 0 || strings.Contains(r.errs, "future") {
				t.Fatalf("exit %d\n%s%s", r.code, r.out, r.errs)
			}
			if d.connects() {
				t.Error("the credential still connects")
			}
			cfg, env := d.config()
			at, err := accountRevocations(d.ctx, cfg, env, serverCount(cfg))
			if err != nil || !at[d.key].Equal(ctl.RevokedForAll) {
				t.Errorf("cancelled up to %s: %v", at[d.key], err)
			}
			rec, found, err := d.adm.IssuedByKey(d.ctx, d.key)
			if err != nil || found != c.signed {
				t.Fatalf("the issue record: %+v %v %v", rec, found, err)
			}
			if c.signed {
				if got, err := time.Parse(time.RFC3339, rec.RevokedAt); err != nil || got.After(time.Now()) {
					t.Errorf("revoked_at is not the real time: %q", rec.RevokedAt)
				}
			}
			pub := filepath.Join(t.TempDir(), "key.pub")
			if err := os.WriteFile(pub, []byte(d.key+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if r := d.run("endpoint", "create", "acme.demo.again", "--public-key", pub, "--out", filepath.Join(t.TempDir(), "again.join")); r.code != 1 {
				t.Errorf("the key was given again: exit %d %s%s", r.code, r.out, r.errs)
			}
			r = d.run("doctor")
			if strings.Contains(r.out, "cancelled") || strings.Contains(r.out, "2126") {
				t.Errorf("doctor: %s", r.out)
			}
		})
	}
}

// A few unsigned entries push nothing out, so they do not stop a removal.
func TestEndpointDeleteWithAFewUnsignedKeys(t *testing.T) {
	d := newDamageWorld(t)
	d.dropCreds()
	if err := d.adm.MarkRevoked(d.ctx, d.key, time.Now()); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		d.put(store.IssuedBucket, newUserKey(t))
	}
	d.damage()
	d.do("endpoint", "delete", "acme.demo.bad", "--yes")
}

func newUserKey(t *testing.T) string {
	t.Helper()
	kp, err := nkeys.CreateUser()
	if err != nil {
		t.Fatal(err)
	}
	pub, _ := kp.PublicKey()
	return pub
}

// cancelledKey records an earlier key of the endpoint, cancelled.
func (d *damageWorld) cancelledKey() string {
	d.t.Helper()
	old := newUserKey(d.t)
	if err := d.adm.RecordIssued(d.ctx, store.Issued{PublicKey: old, Address: d.addr.Flat(), Kind: store.IssuedEndpoint}); err != nil {
		d.t.Fatal(err)
	}
	if err := d.adm.MarkRevoked(d.ctx, old, time.Now()); err != nil {
		d.t.Fatal(err)
	}
	return old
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

// pending is the signed entry of a removal that began, for key.
func (d *damageWorld) pending(key string) {
	d.t.Helper()
	b, err := json.Marshal(store.Retired{Owner: d.addr.Owner, Group: d.addr.Group, Instance: d.addr.Instance, User: key, RetiredAt: "2026-01-01T00:00:00Z", State: store.RetiredPending})
	if err != nil {
		d.t.Fatal(err)
	}
	cfg, env := d.config()
	ks, err := openKeys(cfg, env)
	if err != nil {
		d.t.Fatal(err)
	}
	kp, _, err := ks.Account()
	if err != nil {
		d.t.Fatal(err)
	}
	defer kp.Wipe()
	if _, err := storedmsg.PutEntry(d.ctx, d.js, kp, store.RetiredBucket, d.addr.Flat(), b, 0); err != nil {
		d.t.Fatal(err)
	}
}

// A signed marker says that a removal began, not that the key was cancelled.
func TestEndpointDeleteFinishesAPendingRemoval(t *testing.T) {
	d := newDamageWorld(t)
	d.pending(d.key)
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
	stopped := d.adm.WithRevoker(func(ctx context.Context, _ admin.NameLock, u string) error {
		_, err := revokeUserKeys(ctx, cfg, env, serverCount(cfg), []string{u}, io.Discard, nil, nil)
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

// An entry under a name that no endpoint has is one unreadable entry: list and doctor go on with the others.
func TestAnEntryWithAnOddNameDoesNotStopTheLists(t *testing.T) {
	d := newDamageWorld(t)
	d.put(store.DirectoryBucket, "a/b")
	d.put(store.DirectoryBucket, "a~b")
	if r := d.run("endpoint", "list"); !strings.Contains(r.out, "acme.demo.bad") || !strings.Contains(strings.Join(strings.Fields(r.errs), " "), "skipping directory record a/b: ") {
		t.Errorf("list: exit %d %q %q", r.code, r.out, r.errs)
	}
	r := d.run("doctor")
	if got := strings.Join(strings.Fields(r.out), " "); r.code != 1 || !strings.Contains(got, "endpoints FAIL 1 endpoint record is unreadable: a/b; 1 entry with a name that no endpoint can have does no harm") || strings.Contains(got, "invalid key") {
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
	if _, err := revokeUserKeys(d.ctx, cfg, env, serverCount(cfg), []string{d.key}, io.Discard, nil, nil); err != nil {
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

// The issue record is signed, so the script has run: the only record is damaged, not waiting for the script.
func TestDoctorNamesTheOnlyRecordWhenItIsDamaged(t *testing.T) {
	d := newDamageWorld(t)
	d.damage()
	r := d.run("doctor")
	if got := strings.Join(strings.Fields(r.out), " "); r.code != 1 || !strings.Contains(got, "1 endpoint record is unreadable: acme.demo.bad") || strings.Contains(got, storedmsg.SignCommand) {
		t.Errorf("exit %d\n%s%s", r.code, r.out, r.errs)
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

// The refusal does not say that no source names a key when one does, and the key is cancelled.
func TestEndpointDeleteSaysThatTheKnownKeysAreCancelled(t *testing.T) {
	d := newDamageWorld(t)
	d.dropCreds()
	d.cancelledKey()
	d.flood(d.key)
	d.damage()
	if errs := d.refused("is damaged and the keys known of it are cancelled, but it may have a newer one; nothing was changed (unsigned entries fill the issue record of 1 key)"); strings.Contains(errs, "no trusted source") {
		t.Errorf("says both: %q", errs)
	}
}

// Without the issue record doctor cannot tell a damaged record from one that was never signed, so it names the record.
func TestDoctorDoesNotSayNotSignedWithoutTheIssueRecord(t *testing.T) {
	d := newDamageWorld(t)
	d.flood(d.key)
	d.damage()
	snap, err := d.adm.Audit(d.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if why := noneUsable(d.ctx, d.adm, snap); !strings.Contains(why, storedmsg.SignCommand) {
		t.Errorf("the issue record has no signed entry of an endpoint: %q", why)
	}
	ctx, cancel := context.WithCancel(d.ctx)
	cancel()
	if why := noneUsable(ctx, d.adm, snap); why != "" {
		t.Errorf("the issue record cannot be read: %q", why)
	}
}

// cancelledOnOneServer cancels the key up to at in the account, and lets a second server answer with the copy from before
// it until the next change of the account. The test keeps the production read windows: the second copy is a late one, and
// its deletes are what keeps the default (readWait 0) covered.
func (d *damageWorld) cancelledOnOneServer(key string, at time.Time) {
	d.t.Helper()
	realWindows(d.t)
	cfg, env := d.config()
	ks, err := openKeys(cfg, env)
	if err != nil {
		d.t.Fatal(err)
	}
	kp, account, err := ks.Account()
	if err != nil {
		d.t.Fatal(err)
	}
	kp.Wipe()
	nc, err := connectSys(cfg, "", env)
	if err != nil {
		d.t.Fatal(err)
	}
	d.t.Cleanup(nc.Close)
	before, err := apply.NATS{Conn: nc, Inventory: 1}.LookupAll(d.ctx, account, 1)
	if err != nil || len(before) != 1 {
		d.t.Fatalf("%d copies: %v", len(before), err)
	}
	time.Sleep(1100 * time.Millisecond) // the copies differ in their issue time, which is in seconds
	if _, err := revokeUserKeys(d.ctx, cfg, env, serverCount(cfg), []string{key}, io.Discard, func(string) time.Time { return at }, nil); err != nil {
		d.t.Fatal(err)
	}
	var changed atomic.Bool
	if _, err := nc.Subscribe("$SYS.REQ.CLAIMS.UPDATE", func(*nats.Msg) { changed.Store(true) }); err != nil {
		d.t.Fatal(err)
	}
	if _, err := nc.Subscribe("$SYS.REQ.ACCOUNT."+account+".CLAIMS.LOOKUP", func(m *nats.Msg) {
		time.Sleep(time.Second) // after the real one, and later than testReadWait: a read window cut short misses it
		if !changed.Load() {
			_ = m.Respond([]byte(before[0]))
		}
	}); err != nil {
		d.t.Fatal(err)
	}
	if err := nc.Flush(); err != nil {
		d.t.Fatal(err)
	}
}

// A key that one server's copy of the account does not cancel still works there, so delete cancels it again.
func TestEndpointDeleteOfADamagedRecordWithAKeyCancelledOnOneServer(t *testing.T) {
	d := newDamageWorld(t)
	older := d.olderKey()
	d.cancelledOnOneServer(older, time.Now().Add(time.Minute))
	d.damage()
	r := d.run("endpoint", "delete", "acme.demo.bad", "--yes")
	if r.code != 0 || !strings.Contains(r.out, "2 keys of it were cancelled.\n") {
		t.Fatalf("exit %d %q %q", r.code, r.out, r.errs)
	}
	d.gone(d.key, older)
}

// The same key with a full history of unsigned entries is one of the hidden keys, also when the other copy cancels it for
// every issue time.
func TestEndpointDeleteStopsWhenAHiddenKeyIsCancelledOnOneServer(t *testing.T) {
	d := newDamageWorld(t)
	older := d.olderKey()
	d.cancelledOnOneServer(older, ctl.RevokedForAll)
	d.flood(older)
	d.damage()
	d.stopped("unsigned entries fill the issue record of 1 key", "see docs/operations.md, A key that the issue record hides, for "+older, d.key)
}

// The issue record of a key is read one entry at a time, so over a slow connection a delete can need longer than the lock
// of its endpoint lasts. The lock is extended meanwhile, and the first run deletes.
func TestEndpointDeleteOverASlowConnection(t *testing.T) {
	for _, oneWay := range []time.Duration{36 * time.Millisecond, 100 * time.Millisecond} {
		t.Run((2 * oneWay).String(), func(t *testing.T) {
			d := newDamageWorld(t)
			d.flood(d.key)
			d.a.env["MASH_SERVER"] = testenv.NewRTTProxy(t, d.url, oneWay).URL()
			d.a.env["MASH_ADMIN_TIMEOUT"] = "30m"
			d.do("endpoint", "delete", "acme.demo.bad", "--yes")
			d.gone(d.key)
		})
	}
}
