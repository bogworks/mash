//go:build e2e

package policye2e

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"testing"
	"time"

	"github.com/nats-io/jwt/v2"
	"github.com/nats-io/nkeys"

	"github.com/bogworks/mash/internal/apply"
	"github.com/bogworks/mash/internal/ctl"
	"github.com/bogworks/mash/internal/listset"
	"github.com/bogworks/mash/internal/sap"
	"github.com/bogworks/mash/internal/store"
)

// loseRevocations writes the account as another tool would that worked from an older copy of it: as the servers hold
// it, without the revocations of ids, in one push.
func (d *deployment) loseRevocations(ctx context.Context, t *testing.T, ids ...string) {
	t.Helper()
	d.writeRevocations(ctx, t, func(list jwt.RevocationList) {
		for _, id := range ids {
			if _, had := list[id]; !had {
				t.Fatalf("the user key %s is not revoked", id)
			}
			delete(list, id)
		}
	})
	step(t, "another writer pushed the account without the revocations of %v", ids)
}

// revokedPostQuantumKey records a post-quantum user key as an earlier key of addr that is revoked, in the issue record
// and in the account, and returns the ID a revocation list names it by. mashctl cannot issue for such a key while the
// account's signing keys are classical, so the test writes both records itself.
func (d *deployment) revokedPostQuantumKey(ctx context.Context, t *testing.T, addr string) string {
	t.Helper()
	kp, err := nkeys.CreatePairWithAlg(nkeys.PrefixByteUser, nkeys.AlgMLDSA44)
	if err != nil {
		t.Fatal(err)
	}
	pub, err := kp.PublicKey()
	kp.Wipe()
	if err != nil {
		t.Fatal(err)
	}
	a, err := sap.ParseAddress(addr)
	if err != nil {
		t.Fatal(err)
	}
	adm, _, done, err := ctl.OpenAdminWith("policye2e", d.driver(ctx, t).cfg, os.Getenv)
	if err != nil {
		t.Fatal(err)
	}
	defer done()
	at := time.Now().Truncate(time.Second)
	if err := adm.RecordIssued(ctx, store.Issued{PublicKey: pub, Address: a.Flat(), Kind: store.IssuedEndpoint}); err != nil {
		t.Fatal(err)
	}
	if err := adm.MarkRevoked(ctx, pub, at); err != nil {
		t.Fatal(err)
	}
	id := apply.RevocationKey(pub)
	d.writeRevocations(ctx, t, func(list jwt.RevocationList) { list[id] = at.Unix() })
	step(t, "the post-quantum key %s is an earlier key of %s, revoked", id, addr)
	return id
}

// writeRevocations pushes the account as the servers hold it, with edit's changes to its revocations.
func (d *deployment) writeRevocations(ctx context.Context, t *testing.T, edit func(jwt.RevocationList)) {
	t.Helper()
	v := d.driver(ctx, t)
	tok, err := v.res.Lookup(ctx, v.account)
	if err != nil {
		t.Fatalf("read the account JWT: %v", err)
	}
	ac, err := jwt.DecodeAccountClaims(tok)
	if err != nil {
		t.Fatalf("decode the account JWT: %v", err)
	}
	if ac.Revocations == nil {
		ac.Revocations = jwt.RevocationList{}
	}
	edit(ac.Revocations)
	op, _, err := v.ks.Operator()
	if err != nil {
		t.Fatalf("the operator key: %v", err)
	}
	defer op.Wipe()
	if tok, err = ac.Encode(op); err != nil {
		t.Fatal(err)
	}
	if _, err := v.cl.Push(ctx, tok, nil); err != nil {
		t.Fatalf("push the account JWT: %v", err)
	}
	time.Sleep(2 * time.Second) // the server applies it
}

// killedDelete starts a real `mashctl endpoint delete addr`, and kills it with SIGKILL (by its recorded pid) once the
// servers' account record no longer has the scoped key. The policy record in force must still name the key then.
func (d *deployment) killedDelete(ctx context.Context, t *testing.T, addr, scoped string) {
	t.Helper()
	v := d.driver(ctx, t)
	e := append(d.adminEnv(), "MASH_FEATURES=policy", "MASH_POLICY_BUCKET="+policyBucketPattern())
	c := host{name: "mash-a"}.cmd(context.Background(), e, ctlPolicy, "endpoint", "delete", addr, "--yes")
	var buf bytes.Buffer
	c.Stdout, c.Stderr = &buf, &buf
	if err := c.Start(); err != nil {
		t.Fatalf("start the delete: %v", err)
	}
	exited := make(chan error, 1)
	go func() { exited <- c.Wait() }()
	deadline := time.Now().Add(createBound)
	for {
		if tok, err := v.res.Lookup(ctx, v.account); err == nil {
			if ac, err := jwt.DecodeAccountClaims(tok); err == nil {
				if _, has := ac.SigningKeys[scoped]; !has {
					break
				}
			}
		}
		select {
		case <-exited:
			t.Fatalf("the delete ended before the kill; output:\n%s", buf.String())
		case <-time.After(20 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			_ = c.Process.Kill()
			<-exited
			t.Fatalf("the scoped key never left the account; output:\n%s", buf.String())
		}
	}
	killErr := c.Process.Signal(syscall.SIGKILL)
	<-exited
	tok, err := v.ledger.InForceJWT()
	if err != nil {
		t.Fatal(err)
	}
	ac, err := jwt.DecodeAccountClaims(tok)
	if err != nil {
		t.Fatal(err)
	}
	if _, has := ac.SigningKeys[scoped]; !has {
		t.Fatalf("the kill (%v) came after the policy record was updated, so this run did not test a stopped delete; run it again", killErr)
	}
	step(t, "a delete of %s was killed after its push and before the policy record was updated", addr)
}

// Extra coverage for #3029 (not a counted scenario). Another writer of the account drops several revocations of
// mash's at once. Create and apply refuse and name the way out; one reissue or delete puts all of them back, each at its
// own time. A delete stopped between its push and the policy record is finished although an earlier key was lost too. One
// of the lost keys is a post-quantum one, which a revocation list names by its ID.
func TestE2ELostRevocationsArePutBack(t *testing.T) {
	recordExtra(t)
	d := newDeployment(t, "lost", t.Cleanup)
	ctx, cancel := context.WithTimeout(context.Background(), time.Hour)
	t.Cleanup(cancel)
	d.migrate(ctx, t)
	d.driver(ctx, t) // makes the policy bucket
	file := filepath.Join(d.dir, "policy1.json")
	if err := os.WriteFile(file, groupDoc(devToDev(), nil), 0o600); err != nil {
		t.Fatal(err)
	}
	wantOut(t, "apply", d.policyCtl(ctx, nil, "apply", file), 0, "applied: generation 1 is in force")

	const next, third = "acme.dev.next", "acme.dev.third"
	creds := func(addr string) (raw []byte, user string) {
		t.Helper()
		raw, err := os.ReadFile(filepath.Join(d.mash, addr+".creds"))
		if err != nil {
			t.Fatal(err)
		}
		c, err := credsClaims(raw)
		if err != nil {
			t.Fatal(err)
		}
		return raw, c.Subject
	}
	base := d.readAccount(ctx, t)
	wantOut(t, "create "+gus, d.policyCtlRaw(ctx, "endpoint", "create", gus), 0, "created "+gus+" on")
	var scoped string
	for k := range d.readAccount(ctx, t).keys {
		if _, had := base.keys[k]; !had {
			scoped = k
		}
	}
	wantOut(t, "create "+next, d.policyCtlRaw(ctx, "endpoint", "create", next), 0, "created "+next+" on")
	gusRaw, gusKey := creds(gus)
	nextRaw, nextKey := creds(next)

	pqID := d.revokedPostQuantumKey(ctx, t, next)
	wantOut(t, "reissue "+gus, d.policyCtlRaw(ctx, "endpoint", "reissue", gus), 0, "reissued "+gus)
	wantOut(t, "reissue "+next, d.policyCtlRaw(ctx, "endpoint", "reissue", next), 0, "reissued "+next)
	times := d.readRevocationTimes(ctx, t)
	for _, id := range []string{gusKey, nextKey, pqID} {
		if times[id] == 0 {
			t.Fatalf("the user key %s is not revoked after the reissues", id)
		}
	}

	// repaired: every key of ids is revoked no earlier than before, those of same at the same time, and the record in
	// force is the one the servers hold.
	repaired := func(what string, same ...string) {
		t.Helper()
		now := d.readRevocationTimes(ctx, t)
		for _, id := range []string{gusKey, nextKey, pqID} {
			if now[id] < times[id] || (slices.Contains(same, id) && now[id] != times[id]) {
				t.Errorf("after %s the key %s is revoked at %d, before it was at %d", what, id, now[id], times[id])
			}
		}
		for addr, raw := range map[string][]byte{gus: gusRaw, next: nextRaw} {
			if err := d.connectWith(ctx, t, raw); err == nil || !authRefused(err) {
				t.Errorf("a connect with %s's first credential after %s: %v, want it refused", addr, what, err)
			}
		}
		v := d.driver(ctx, t)
		held, err := v.res.Lookup(ctx, v.account)
		if err != nil {
			t.Fatalf("read the account JWT: %v", err)
		}
		if inForce, err := v.ledger.InForceJWT(); err != nil || inForce != held {
			t.Errorf("after %s the record in force is not the one the servers hold (%v)", what, err)
		}
		d.wantShown(ctx, t, 1, 0)
		step(t, "after %s every lost revocation is back, the first credentials of %s and %s are refused, and the record in force is the one the servers hold", what, gus, next)
		times = now
	}

	// 1. three revocations of two endpoints lost at once.
	d.loseRevocations(ctx, t, gusKey, nextKey, pqID)
	for addr, raw := range map[string][]byte{gus: gusRaw, next: nextRaw} {
		if err := d.connectWith(ctx, t, raw); err != nil {
			t.Fatalf("%s's first credential does not work with its revocation gone: %v", addr, err)
		}
	}
	wantOut(t, "create "+third+" with lost revocations", d.policyCtlRaw(ctx, "endpoint", "create", third), 1, "mashctl endpoint reissue")
	file2 := filepath.Join(d.dir, "policy2.json")
	if err := os.WriteFile(file2, groupDoc(append(devToDev(), rule("dev", "ops", "", listset.Mail)), nil), 0o600); err != nil {
		t.Fatal(err)
	}
	wantOut(t, "apply with lost revocations", d.policyCtl(ctx, nil, "apply", file2), 1, "mashctl endpoint reissue")
	r := d.policyCtlRaw(ctx, "endpoint", "reissue", gus)
	recordCommand(d.policyShow("endpoint reissue "+gus), r.Out, r.RC)
	wantOut(t, "reissue "+gus+" with lost revocations", r, 0, "Cancelled an earlier key of "+gus+" again", "Put back 2 lost revocations of other keys")
	repaired("the reissue of "+gus, nextKey, pqID)

	// 2. a stopped delete, and then the revocations of its earlier key and of another endpoint's lost.
	d.killedDelete(ctx, t, gus, scoped)
	d.loseRevocations(ctx, t, gusKey, nextKey)
	step(t, "waiting until the policy lock of the killed run has run out")
	time.Sleep(125 * time.Second)
	r = d.policyCtlRaw(ctx, "endpoint", "delete", gus, "--yes")
	recordCommand(d.policyShow("endpoint delete "+gus+" --yes"), r.Out, r.RC)
	wantOut(t, "delete "+gus+" again after the kill", r, 0, "Cancelled an earlier key of "+gus+" again", "Put back 1 lost revocation of another key")
	repaired("the finished delete of "+gus, nextKey, pqID)
	if _, has := d.readAccount(ctx, t).keys[scoped]; has {
		t.Errorf("the scoped key of %s is still in the account after its delete", gus)
	}

	// 3. a deleted endpoint's key and another endpoint's lost.
	d.loseRevocations(ctx, t, gusKey, nextKey, pqID)
	r = d.policyCtlRaw(ctx, "endpoint", "delete", gus)
	recordCommand(d.policyShow("endpoint delete "+gus), r.Out, r.RC)
	wantOut(t, "delete "+gus+", which is deleted", r, 0, "Cancelled the key of "+gus+" again", "Put back 2 lost revocations of other keys")
	repaired("the second delete of "+gus, nextKey, pqID)
}
