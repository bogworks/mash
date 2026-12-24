package main

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/jwt/v2"
	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/bogworks/mash/internal/config"
	"github.com/bogworks/mash/internal/features"
	"github.com/bogworks/mash/internal/listset"
	"github.com/bogworks/mash/internal/policyapply"
)

// narrow gives each endpoint's scoped key a narrower template than step 1's, as a policy does.
func (f *fixture) narrow() {
	f.t.Helper()
	ac, err := jwt.DecodeAccountClaims(f.acct.token)
	if err != nil {
		f.t.Fatal(err)
	}
	for _, a := range addrs {
		sc, ok := ac.SigningKeys.GetScope(f.pub(a))
		if !ok {
			f.t.Fatal("no scoped key", a)
		}
		us := *sc.(*jwt.UserScope)
		us.Template.Permissions = jwt.Permissions{Pub: jwt.Permission{Allow: []string{"agents.hb." + a}}}
		ac.SigningKeys.AddScopedSigner(&us)
	}
	if f.acct.token, err = ac.Encode(f.acct.op); err != nil {
		f.t.Fatal(err)
	}
}

func policyIs(gen, pending uint64, err error) PolicyState {
	return func(context.Context) (uint64, uint64, error) { return gen, pending, err }
}

var policyStates = []struct {
	name  string
	state PolicyState
	want  string
}{
	{"in force", policyIs(3, 0, nil), "a policy is in force for owner alice (generation 3)"},
	{"pending", policyIs(0, 1, nil), "generation 1 of the policy of owner alice is pending"},
	{"pending over in force", policyIs(3, 4, nil), "generation 4 of the policy of owner alice is pending"},
	{"unreadable", policyIs(0, 0, errors.New("no responders")), "cannot read the policy state of owner alice: no responders"},
}

func TestKeysRefusesUnderPolicy(t *testing.T) {
	for _, c := range policyStates {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t)
			if err := f.keyStep(); err != nil {
				t.Fatal(err)
			}
			f.narrow()
			before, writes := f.acct.token, f.acct.writes
			f.m.Policy = c.state
			err := f.keyStep()
			var r *refusal
			if !errors.As(err, &r) {
				t.Fatalf("want a refusal, got %v", err)
			}
			msg := flat(r.msg)
			if r.changed || r.next != showPolicy || !strings.Contains(msg, c.want) || !strings.Contains(msg, "nothing was changed") {
				t.Errorf("refusal (changed %v, next %q): %s", r.changed, r.next, msg)
			}
			if f.acct.writes != writes || f.acct.token != before {
				t.Error("the account was written")
			}
		})
		// before step 1 ever ran, no key is made either
		t.Run(c.name+", no keys yet", func(t *testing.T) {
			f := newFixture(t)
			f.m.Policy = c.state
			if err := f.keyStep(); err == nil {
				t.Fatal("want a refusal")
			}
			if f.keys.created != 0 || f.acct.writes != 0 {
				t.Errorf("keys made %d, account writes %d", f.keys.created, f.acct.writes)
			}
		})
	}
}

func TestCredentialsUnderPolicyDoesNotPointToKeys(t *testing.T) {
	for _, c := range policyStates {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t)
			if err := f.keyStep(); err != nil {
				t.Fatal(err)
			}
			f.narrow()
			f.m.Policy = c.state
			err := f.credStep()
			var r *refusal
			if !errors.As(err, &r) {
				t.Fatalf("want a refusal, got %v", err)
			}
			if strings.Contains(r.msg+r.next, "policymigrate keys") {
				t.Errorf("points to keys: %s / %s", r.msg, r.next)
			}
			if !strings.Contains(flat(r.msg), "nothing was changed") || f.issues.records != 0 {
				t.Errorf("records %d: %s", f.issues.records, r.msg)
			}
		})
	}
}

func TestStatusUnderPolicyDoesNotPointToKeys(t *testing.T) {
	next := func(t *testing.T, f *fixture) string {
		t.Helper()
		f.out.Reset()
		if err := f.m.StepStatus(context.Background()); err != nil {
			t.Fatal(err)
		}
		_, n, _ := strings.Cut(f.out.String(), "\nNext: ")
		return strings.TrimSpace(n)
	}
	for _, c := range policyStates {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t)
			if err := f.keyStep(); err != nil {
				t.Fatal(err)
			}
			f.narrow()
			// with no policy, a key that is not as step 1 left it is step 1's to do
			f.m.Policy = policyIs(0, 0, nil)
			if got := next(t, f); got != "policymigrate keys" {
				t.Errorf("no policy: next = %q", got)
			}
			f.m.Policy = c.state
			if got := next(t, f); got != showPolicy {
				t.Errorf("next = %q", got)
			}
		})
		t.Run(c.name+", no keys yet", func(t *testing.T) {
			f := newFixture(t)
			f.m.Policy = c.state
			if got := next(t, f); got != showPolicy {
				t.Errorf("next = %q", got)
			}
		})
	}
}

// With a generation in force, a reissue is named for the endpoints that have a scoped key, and only for them.
func TestCredentialsUnderPolicyNamesReissue(t *testing.T) {
	f := newFixture(t)
	if err := f.keyStep(); err != nil {
		t.Fatal(err)
	}
	f.narrow()
	ac, _ := jwt.DecodeAccountClaims(f.acct.token)
	delete(ac.SigningKeys, f.pub(addrs[1]))
	f.acct.token, _ = ac.Encode(f.acct.op)
	f.m.Policy = policyIs(1, 0, nil)
	var r *refusal
	if err := f.credStep(); !errors.As(err, &r) {
		t.Fatalf("want a refusal, got %v", err)
	}
	if r.next != "mashctl endpoint reissue <address>" {
		t.Errorf("next = %q", r.next)
	}
	msg := flat(r.msg)
	for _, w := range []string{
		"under the policy to: " + addrs[0] + ". Run it",
		"A reissue can refuse if another endpoint's scoped key is missing from the account.",
		"which have no scoped key under the policy: " + addrs[1] + ".",
	} {
		if !strings.Contains(msg, w) {
			t.Errorf("message lacks %q: %s", w, msg)
		}
	}
	for _, l := range strings.Split(r.msg, "\n") {
		if len(l) > 79 {
			t.Errorf("line over 79 columns: %q", l)
		}
	}

	// none has a scoped key: no reissue is named
	delete(ac.SigningKeys, f.pub(addrs[0]))
	f.acct.token, _ = ac.Encode(f.acct.op)
	if err := f.credStep(); !errors.As(err, &r) {
		t.Fatalf("want a refusal, got %v", err)
	}
	if r.next != showPolicy || strings.Contains(r.msg, "A reissue gives") {
		t.Errorf("next %q: %s", r.next, r.msg)
	}
}

// A policy that goes pending while step 1 signs is seen by the second read: nothing is pushed or kept.
func TestKeysReadsThePolicyAgainBeforeThePush(t *testing.T) {
	f := newFixture(t)
	signed, reads := false, 0
	f.acct.beforeSign = func() { signed = true }
	f.m.Policy = func(context.Context) (uint64, uint64, error) {
		reads++
		if reads == 1 {
			return 0, 0, nil
		}
		if !signed {
			t.Error("the second read came before the account record was read")
		}
		return 0, 1, nil
	}
	before := f.acct.token
	err := f.keyStep()
	var r *refusal
	if !errors.As(err, &r) || !strings.Contains(flat(r.msg), "generation 1 of the policy of owner alice is pending") {
		t.Fatalf("want a refusal, got %v", err)
	}
	// the endpoint keys were made before the second read, so the refusal does not say that nothing was changed
	want := "; the account is unchanged, but endpoint keys may have been made in the key store"
	if msg := flat(r.msg); !strings.HasSuffix(msg, want) || strings.Contains(msg, "nothing was changed") || f.keys.created == 0 {
		t.Errorf("keys made %d, refusal: %s", f.keys.created, msg)
	}
	for _, l := range strings.Split(r.msg, "\n") {
		if len(l) > 79 {
			t.Errorf("line over 79 columns: %q", l)
		}
	}
	if reads != 2 || f.acct.writes != 0 || f.acct.token != before {
		t.Errorf("reads %d, account writes %d, changed %v", reads, f.acct.writes, f.acct.token != before)
	}
	if _, err := os.Stat(f.m.keysPath()); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a signed record was kept: %v", err)
	}
}

// committing is a ledger with generation 1 pending that commits it right after the first read.
type committing struct{ reads int }

func (c *committing) Pending() (listset.Record, bool, error) {
	c.reads++
	if c.reads > 1 {
		return listset.Record{}, false, nil
	}
	return listset.Record{Generation: 1}, true, nil
}

func (c *committing) InForce() (listset.Record, error) {
	c.reads++
	if c.reads > 1 {
		return listset.Record{Generation: 1}, nil
	}
	return listset.Record{}, nil
}

func TestGenerationsReadsPendingFirst(t *testing.T) {
	if gen, pend, err := generations(&committing{}); gen == 0 && pend == 0 || err != nil {
		t.Errorf("a commit between the two reads: %d, %d, %v", gen, pend, err)
	}
}

// The ledger as the script reads it, on a JetStream server of the test's own.
func TestLivePolicyReadsTheLedger(t *testing.T) {
	s, err := server.NewServer(&server.Options{Host: "127.0.0.1", Port: -1, JetStream: true, StoreDir: t.TempDir(), NoLog: true, NoSigs: true})
	if err != nil {
		t.Fatal(err)
	}
	go s.Start()
	if !s.ReadyForConnections(10 * time.Second) {
		t.Fatal("the JetStream server did not start")
	}
	t.Cleanup(func() { s.Shutdown(); s.WaitForShutdown() })
	nc, err := nats.Connect(s.ClientURL(), nats.Timeout(15*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(nc.Close)
	ctx := context.Background()
	f := newFixture(t)
	env := map[string]string{}
	cfg := config.Config{Owner: "alice"}
	read := func() (uint64, uint64, error) {
		return livePolicy(cfg, func(k string) string { return env[k] }, nc, f.m.Account)(ctx)
	}
	none := func(what string) {
		t.Helper()
		if gen, pend, err := read(); gen != 0 || pend != 0 || err != nil {
			t.Errorf("%s: %d, %d, %v", what, gen, pend, err)
		}
	}

	none("switch off, no bucket named")
	// Asked for, the switch refuses in both builds: one without the policy tag keeps the name in Unknown.
	cfg.Features = features.Resolve(nil, "policy", nil)
	if _, _, err := read(); err == nil || !strings.Contains(err.Error(), "MASH_POLICY_BUCKET") {
		t.Errorf("switch asked for, no bucket named: err = %v", err)
	}
	cfg.Features = features.Set{}
	env[policyapply.PolicyBucketEnv] = "test_{owner}_policy"
	none("no bucket")

	js, err := jetstream.New(nc)
	if err != nil {
		t.Fatal(err)
	}
	kv, err := js.CreateKeyValue(ctx, jetstream.KeyValueConfig{Bucket: "test_alice_policy"})
	if err != nil {
		t.Fatal(err)
	}
	none("empty bucket")

	ledger, err := policyapply.NewKVLedger(ctx, js, f.m.Account, policyapply.KVLedgerOptions{Bucket: "test_alice_policy"})
	if err != nil {
		t.Fatal(err)
	}
	if err := ledger.SetPending(listset.Record{Generation: 1}); err != nil {
		t.Fatal(err)
	}
	if gen, pend, err := read(); gen != 0 || pend != 1 || err != nil {
		t.Errorf("pending: %d, %d, %v", gen, pend, err)
	}
	unlock, err := ledger.Lock(ctx)
	if err != nil {
		t.Fatal(err)
	}
	err = ledger.CompareAndCommit(0, listset.Record{Generation: 1})
	unlock()
	if err != nil {
		t.Fatal(err)
	}
	if gen, pend, err := read(); gen != 1 || pend != 0 || err != nil {
		t.Errorf("in force: %d, %d, %v", gen, pend, err)
	}

	// an unreadable ledger refuses step 1, with nothing made or written
	if _, err := kv.Put(ctx, policyapply.StatusKey(f.m.Account), []byte("not a ledger")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := read(); err == nil {
		t.Error("an unreadable ledger was read")
	}
	f.m.Policy = livePolicy(cfg, func(k string) string { return env[k] }, nc, f.m.Account)
	before := f.acct.token
	var r *refusal
	if err := f.keyStep(); !errors.As(err, &r) || !strings.Contains(flat(r.msg), "cannot read the policy state") {
		t.Fatalf("keys: %v", err)
	}
	if f.keys.created != 0 || f.acct.writes != 0 || f.acct.token != before {
		t.Error("step 1 made or wrote something")
	}
}
