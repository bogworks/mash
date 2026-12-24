//go:build policy

package main

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/bogworks/mash/internal/config"
	"github.com/bogworks/mash/internal/ctl"
	"github.com/bogworks/mash/internal/listset"
	"github.com/bogworks/mash/internal/policyapply"
	"github.com/bogworks/mash/internal/store"
)

// policyInForce puts generation 1 in force, with the endpoint in its list set.
func (d *damageWorld) policyInForce() {
	d.t.Helper()
	d.a.env["MASH_FEATURES"], d.a.env[policyapply.PolicyBucketEnv] = "policy", showBucketPattern
	name, err := policyapply.PolicyBucket(showBucketPattern, d.addr.Owner)
	if err != nil {
		d.t.Fatal(err)
	}
	if _, err := d.js.CreateKeyValue(d.ctx, jetstream.KeyValueConfig{Bucket: name, History: 8}); err != nil {
		d.t.Fatal(err)
	}
	kp, pub, err := d.a.src.ks.Account()
	if err != nil {
		d.t.Fatal(err)
	}
	kp.Wipe()
	ledger, err := policyapply.NewKVLedger(d.ctx, d.js, pub, policyapply.KVLedgerOptions{Bucket: name})
	if err != nil {
		d.t.Fatal(err)
	}
	unlock, err := ledger.Lock(d.ctx)
	if err != nil {
		d.t.Fatal(err)
	}
	defer unlock()
	ls, err := listset.Lower(listset.GroupFile{Owner: d.addr.Owner}, []string{d.addr.String()})
	if err != nil {
		d.t.Fatal(err)
	}
	rec := listset.Record{Generation: 1, Received: listset.Digest{1}, Content: listset.Digest{2}, Signed: listset.Digest{3}}
	if err := ledger.CompareAndCommitDetail(0, rec, policyapply.InForceDetail{ListSet: &ls}); err != nil {
		d.t.Fatal(err)
	}
}

// Under a policy the engine's one write takes one key; the others that a damaged record left are revoked too. The key
// whose history is full is cancelled for every issue time, whichever way it goes.
func TestDeleteUnderPolicyOfADamagedRecordCancelsEveryKey(t *testing.T) {
	d := newDamageWorld(t)
	second := newUserKey(t)
	if err := d.adm.RecordIssued(d.ctx, store.Issued{PublicKey: second, Address: d.addr.Flat(), Kind: store.IssuedEndpoint}); err != nil {
		t.Fatal(err)
	}
	d.flood(d.key)
	d.damage()
	d.policyInForce()
	fake := &fakeDeleteEngine{}
	prev := policyDeleteConnect
	policyDeleteConnect = func(context.Context, config.Config) (deleteEngine, error) { return fake, nil }
	t.Cleanup(func() { policyDeleteConnect = prev })

	r := d.run("endpoint", "delete", "acme.demo.bad", "--yes")
	if r.code != 0 {
		t.Fatalf("exit %d\n%s%s", r.code, r.out, r.errs)
	}
	if len(fake.users) != 1 || len(fake.gens) != 1 || fake.gens[0] != 1 {
		t.Fatalf("the engine wrote %v at generation %v", fake.users, fake.gens)
	}
	cfg, env := d.config()
	at, err := accountRevocations(d.ctx, cfg, env, serverCount(cfg))
	if err != nil {
		t.Fatal(err)
	}
	if len(at) != 1 {
		t.Errorf("revoked besides the engine's write: %v", at)
	}
	at[fake.users[0]] = fake.ats[0]
	if !at[d.key].Equal(ctl.RevokedForAll) {
		t.Errorf("the key with the full history is cancelled up to %s", at[d.key])
	}
	if got := at[second]; got.IsZero() || got.After(time.Now().Add(time.Hour)) {
		t.Errorf("the second key is cancelled up to %s", got)
	}
	if s, err := d.adm.RetireState(d.ctx, d.addr); err != nil || s != store.RetiredFinal {
		t.Errorf("the retired name: %q %v", s, err)
	}
}

// Under a policy delete stops before the engine's write when the endpoint may have other keys: a stop after it would leave
// the policy without an endpoint that still exists.
func TestDeleteUnderPolicyStopsBeforeTheWrite(t *testing.T) {
	d := newDamageWorld(t)
	d.policyInForce()
	d.damage()
	fake := &fakeDeleteEngine{}
	prev := policyDeleteConnect
	policyDeleteConnect = func(context.Context, config.Config) (deleteEngine, error) { return fake, nil }
	issueShare = func(context.Context) time.Duration { return 0 }
	t.Cleanup(func() { policyDeleteConnect, issueShare = prev, adminShare })
	errs := d.refused("acme.demo.bad was not deleted: the issue record could not be read in time, so it may have other keys")
	if !strings.Contains(errs, "hint: run it again with a longer admin_timeout") {
		t.Errorf("no way out: %q", errs)
	}
	if len(fake.gens) != 1 || len(fake.users) != 0 || revokedNow(d, d.key) {
		t.Errorf("the engine ran at %v and wrote %v", fake.gens, fake.users)
	}
	issueShare = adminShare
	d.do("endpoint", "delete", "acme.demo.bad", "--yes")
	if len(fake.users) != 1 || fake.users[0] != d.key {
		t.Errorf("the engine wrote %v", fake.users)
	}
}

// The record is damaged after it was read, and nothing else names the key: the engine writes the key of the signed record.
func TestDeleteUnderPolicyWhileItsRecordIsDamaged(t *testing.T) {
	d := newDamageWorld(t)
	d.dropCreds()
	d.flood(d.key)
	d.policyInForce()
	fake := &fakeDeleteEngine{}
	prev := policyDeleteConnect
	policyDeleteConnect = func(context.Context, config.Config) (deleteEngine, error) { return fake, nil }
	afterRetireRead = d.damage
	t.Cleanup(func() { policyDeleteConnect, afterRetireRead = prev, nil })
	d.do("endpoint", "delete", "acme.demo.bad", "--yes")
	if len(fake.gens) != 1 || len(fake.users) != 1 || fake.users[0] != d.key {
		t.Errorf("the engine ran at %v and wrote %v", fake.gens, fake.users)
	}
}

func TestReissueUnderPolicyOfAKeyWithAFullHistory(t *testing.T) {
	s := newShowEnv(t, true)
	s.state(3, 0, policyapply.StateApplied)
	dir, oldPub := createUnderPolicy(t, s, "full")
	js, err := jetstream.New(s.e.Conn(t, s.e.AdminCreds))
	if err != nil {
		t.Fatal(err)
	}
	for range store.IssuedHistory {
		if _, err := js.Publish(context.Background(), "$KV."+store.IssuedBucket+"."+oldPub, []byte("{}")); err != nil {
			t.Fatal(err)
		}
	}
	fake, calls := fakeReissue(t, s, true)
	_, newFile, _ := epKey(t, dir, "new")
	out, se, code := s.run("endpoint", "reissue", ad("full").String(), "--out", filepath.Join(dir, "new.join"), "--public-key", newFile)
	if code != 0 {
		t.Fatalf("exit %d, stdout %q, stderr %q", code, out, se)
	}
	if len(fake.users) != 1 || fake.users[0] != oldPub || !fake.ats[0].Equal(ctl.RevokedForAll) || len(*calls) != 0 {
		t.Errorf("the engine wrote %v at %v, other revocations %+v", fake.users, fake.ats, *calls)
	}
}
