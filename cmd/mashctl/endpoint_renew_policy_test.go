//go:build policy

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/jwt/v2"
	"github.com/nats-io/nkeys"

	"github.com/bogworks/mash/internal/admin"
	"github.com/bogworks/mash/internal/apply"
	"github.com/bogworks/mash/internal/config"
	"github.com/bogworks/mash/internal/listset"
	"github.com/bogworks/mash/internal/policy/engine"
	"github.com/bogworks/mash/internal/policyapply"
	"github.com/bogworks/mash/internal/sap"
)

// renewEngine is fakeReissueEngine with what a renewal needs: a step between the name lock and the push, a count of
// what was pushed, and the servers of fakeRenew holding what was pushed. As the engine it refuses another generation in
// force, and a write the servers already hold pushes nothing and repairs the record in force.
type renewEngine struct {
	*fakeReissueEngine
	t       *testing.T
	s       *showEnv
	servers *renewFake                // takes a pushed revocation; nil with none
	before  func()                    // runs before the record of a write
	after   func(ctx context.Context) // runs after a write that the servers have
	inside  bool                      // the engine, and so the policy lock, is held
	pushes  int
}

func (e *renewEngine) ReissueEndpoint(ctx context.Context, addr string, gen uint64,
	run func(context.Context, func(context.Context) (nkeys.KeyPair, error), engine.ReissueWriteFunc) error) (engine.ReissueEndpointResult, error) {
	e.inside = true
	defer func() { e.inside = false }()
	cur, err := e.s.ledger.InForce()
	if err != nil {
		return engine.ReissueEndpointResult{}, err
	}
	if cur.Generation != gen && e.pre == nil {
		return engine.ReissueEndpointResult{}, &engine.CreateMovedError{Expected: gen, Now: cur.Generation}
	}
	return e.fakeReissueEngine.ReissueEndpoint(ctx, addr, gen, func(ctx context.Context, scoped func(context.Context) (nkeys.KeyPair, error), write engine.ReissueWriteFunc) error {
		return run(ctx, scoped, func(ctx context.Context, users []string, at time.Time, record func(context.Context) error) (engine.ReissueWritten, error) {
			if e.before != nil {
				e.before()
			}
			e.done = e.servers.cancelled(users, at)
			pushed := false
			w, err := write(ctx, users, at, func(ctx context.Context) error {
				err := record(ctx)
				pushed = err == nil
				return err
			})
			var le *engine.LedgerUpdateError // on every server, not in the ledger
			if pushed && (err == nil || errors.As(err, &le)) {
				e.pushes++
				if f := e.servers; f != nil {
					f.mu.Lock()
					for _, u := range users {
						f.revoked[u] = at
					}
					f.mu.Unlock()
				}
				if e.after != nil {
					e.after(ctx)
				}
			}
			if err == nil && w.Done {
				replaceRecord(e.t, e.s, func(c *jwt.AccountClaims) {
					for _, u := range users {
						revokeKeyAt(u, at)(c)
					}
				})
			}
			return w, err
		})
	})
}

// cancelled reports whether the servers revoke every one of users at or after at.
func (f *renewFake) cancelled(users []string, at time.Time) bool {
	if f == nil {
		return false
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, u := range users {
		if held, ok := f.revoked[u]; !ok || held.Before(at) {
			return false
		}
	}
	return true
}

// useRenewEngine puts e between a renewal and the fake engine of fakeReissue.
func useRenewEngine(t *testing.T, s *showEnv, fake *fakeReissueEngine, f *renewFake) *renewEngine {
	t.Helper()
	e := &renewEngine{fakeReissueEngine: fake, t: t, s: s, servers: f}
	prev := policyReissueConnect
	policyReissueConnect = func(context.Context, config.Config) (reissueEngine, error) { return e, nil }
	t.Cleanup(func() { policyReissueConnect = prev })
	return e
}

// renewSeed is an endpoint signed by the account's key with a scoped key in the key store.
func renewSeed(t *testing.T, s *showEnv, a sap.Address) (user, scoped string) {
	t.Helper()
	s.seed(a)
	kp, err := s.keys().EndpointKey(a.String(), true)
	if err != nil {
		t.Fatal(err)
	}
	defer kp.Wipe()
	if scoped, err = kp.PublicKey(); err != nil {
		t.Fatal(err)
	}
	return userOf(t, s.fleetEnv, a), scoped
}

// issueMark is what the newest issue record of pub says.
func issueMark(t *testing.T, s *showEnv, pub string) string {
	t.Helper()
	rec, _, err := s.adminOf().IssuedByKey(context.Background(), pub)
	if err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf("%s %v %d", rec.Issuer, rec.IssuedAt, rec.Generation)
}

// commitRecord commits generation gen over prev, with the account record in force edited.
func commitRecord(t *testing.T, s *showEnv, prev, gen uint64, edit func(*jwt.AccountClaims)) {
	t.Helper()
	ctx := context.Background()
	unlock, err := s.ledger.Lock(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	ls, err := listset.Lower(showGroupFile(), strings.Fields(showEndpoints))
	if err != nil {
		t.Fatal(err)
	}
	rec := listset.Record{Generation: gen, Received: listset.Digest{1}, Content: listset.Digest{2}, Signed: listset.Digest{3}}
	d := policyapply.InForceDetail{ListSet: &ls, JWT: showResigned(t, showJWT(t, s.comp, "new"), edit)}
	if err := s.ledger.CompareAndCommitDetail(prev, rec, d); err != nil {
		t.Fatal(err)
	}
}

// replaceRecord edits the account record in force at its own generation, as a write of the engine does.
func replaceRecord(t *testing.T, s *showEnv, edit func(*jwt.AccountClaims)) {
	t.Helper()
	ctx := context.Background()
	unlock, err := s.ledger.Lock(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	rec, err := s.ledger.InForce()
	if err != nil {
		t.Fatal(err)
	}
	tok, err := s.ledger.InForceJWT()
	if err != nil {
		t.Fatal(err)
	}
	ls, _, err := s.ledger.InForceListSet()
	if err != nil {
		t.Fatal(err)
	}
	d := policyapply.InForceDetail{ListSet: &ls, JWT: showResigned(t, tok, edit)}
	if err := s.ledger.ReplaceInForce(ctx, rec.Generation, rec, d); err != nil {
		t.Fatal(err)
	}
}

// listed commits and pends as state does, with a in the list set in force too.
func listed(s *showEnv, a sap.Address, inForce, pending uint64) {
	s.t.Helper()
	s.stateOf(showGroupFile(), append(strings.Fields(showEndpoints), a.String()), inForce, pending, policyapply.StateApplied)
}

func revokeKeyAt(pub string, at time.Time) func(*jwt.AccountClaims) {
	return func(c *jwt.AccountClaims) {
		if c.Revocations == nil {
			c.Revocations = jwt.RevocationList{}
		}
		c.Revocations[apply.RevocationKey(pub)] = at.Unix()
	}
}

func TestRenewUnderPolicySignsWithScopedKeyAndCancelsThroughEngine(t *testing.T) {
	s := newShowEnv(t, true)
	a := ad("bob")
	user, scoped := renewSeed(t, s, a)
	s.state(3, 0, policyapply.StateApplied)
	fake, _ := fakeReissue(t, s, true)
	fake.putBack = 2
	var e *renewEngine
	heldInWait := false
	f := renewAtProof(t, s.fleetEnv, a, true, func(*renewFake, *jwt.UserClaims) { heldInWait = e.inside })
	e = useRenewEngine(t, s, fake, f)
	out, se, code := s.run("endpoint", "renew", a.String())
	if code != 0 {
		t.Fatalf("exit %d, %q %q", code, out, se)
	}
	_, uc := s.theMessage(a)
	if uc.Subject != user || uc.Issuer != scoped || uc.IssuerAccount != s.e.Account {
		t.Errorf("subject %s issuer %s account %s", uc.Subject, uc.Issuer, uc.IssuerAccount)
	}
	if p := uc.Permissions; len(p.Pub.Allow)+len(p.Pub.Deny)+len(p.Sub.Allow)+len(p.Sub.Deny) != 0 {
		t.Errorf("permissions of its own: %+v", p)
	}
	rec, _, err := s.adminOf().IssuedByKey(context.Background(), user)
	if err != nil || rec.Generation != 3 || rec.Issuer != scoped {
		t.Errorf("record %+v, %v", rec, err)
	}
	if len(fake.writes) != 1 || len(fake.writes[0]) != 1 || fake.writes[0][0] != user || e.pushes != 1 {
		t.Fatalf("writes %v, pushes %d", fake.writes, e.pushes)
	}
	// Dated a second before the new credential, so that one is not covered.
	if got := fake.ats[0].Unix(); got != uc.IssuedAt-1 {
		t.Errorf("cancelled at %d, new iat %d", got, uc.IssuedAt)
	}
	if len(f.revokeCalls()) != 0 {
		t.Errorf("revokeUsersAt was called: %v", f.revokeCalls())
	}
	if len(fake.gens) != 2 || fake.gens[0] != 3 || fake.gens[1] != 3 {
		t.Errorf("engine generations %v", fake.gens)
	}
	if heldInWait {
		t.Error("the policy lock was held while waiting for the new credential")
	}
	if !strings.Contains(se, putBackLine(2)) {
		t.Errorf("stderr lacks the revocations put back:\n%s", se)
	}
}

func TestRenewUnderPolicyRefusals(t *testing.T) {
	cases := []struct {
		name  string
		setup func(t *testing.T, s *showEnv, user string, fake *fakeReissueEngine)
		noKey bool // no operator key
		bare  bool // no scoped key
		gen   uint64
		pend  uint64
		dry   bool
		list  bool // the endpoint is in the list set in force
		want  []string
	}{
		{name: "generation unreadable", gen: 3, setup: func(_ *testing.T, s *showEnv, _ string, _ *fakeReissueEngine) {
			s.env[policyapply.PolicyBucketEnv] = ""
		}, want: []string{"MASH_POLICY_BUCKET is not set; nothing was changed"}},
		{name: "read fails", gen: 3, setup: func(_ *testing.T, s *showEnv, _ string, _ *fakeReissueEngine) {
			s.env[policyapply.PolicyBucketEnv] = "no bucket {owner}!"
		}, want: []string{"cannot read the policy in force: ", "; nothing was changed"}},
		{name: "read fails, dry run", gen: 3, dry: true, setup: func(_ *testing.T, s *showEnv, _ string, _ *fakeReissueEngine) {
			s.env[policyapply.PolicyBucketEnv] = "no bucket {owner}!"
		}, want: []string{"cannot read the policy in force: ", "; nothing was changed"}},
		{name: "pending, none in force", pend: 1, want: []string{"generation 1 is pending", "nothing was changed", "mashctl policy apply --finish"}},
		{name: "pending over one in force", gen: 3, setup: func(_ *testing.T, _ *showEnv, _ string, f *fakeReissueEngine) {
			f.pre = &engine.CreatePendingError{}
		}, want: []string{"nothing was changed"}},
		{name: "pending over one in force, dry run", gen: 3, pend: 4, dry: true, list: true, want: []string{
			"not applied: o.g.bob: generation 4 is pending, not on every server; nothing was changed", "hint: mashctl policy apply --finish"}},
		{name: "pending over one in force, dry run without the key", gen: 3, pend: 4, dry: true, list: true, noKey: true, want: []string{
			"not applied: o.g.bob: generation 4 is pending, not on every server; nothing was changed", "hint: mashctl policy apply --finish"}},
		{name: "not under the policy, dry run", gen: 3, dry: true, want: []string{
			"not applied: o.g.bob is not under the policy in force: it has no scoped key; nothing was changed", "hint: mashctl policy show"}},
		{name: "not under the policy, dry run without the key", gen: 3, dry: true, noKey: true, want: []string{
			"not applied: o.g.bob is not under the policy in force: it has no scoped key; nothing was changed", "hint: mashctl policy show"}},
		{name: "no operator key", gen: 3, noKey: true, want: []string{"not applied: under a policy, renew needs the operator key; nothing was changed"}},
		{name: "not under the policy", gen: 3, setup: func(_ *testing.T, _ *showEnv, _ string, f *fakeReissueEngine) {
			f.pre = errNoScoped
		}, want: []string{"is not under the policy in force", "nothing was changed"}},
		{name: "no scoped key", gen: 3, bare: true, want: []string{"it has no scoped key; nothing was changed"}},
		{name: "record in force revokes the key", gen: 3, setup: func(_ *testing.T, s *showEnv, user string, _ *fakeReissueEngine) {
			s.inForceEdit = revokeKeyAt(user, time.Now().Add(time.Hour))
		}, want: []string{"the record of the policy in force has a revocation", "nothing was changed"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := newShowEnv(t, true)
			a := ad("bob")
			var user string
			if c.bare {
				s.seed(a)
				user = userOf(t, s.fleetEnv, a)
			} else {
				user, _ = renewSeed(t, s, a)
			}
			fake, _ := fakeReissue(t, s, !c.noKey)
			f := fakeRenew(t, func(int) []apply.ConnzConn { return nil })
			e := useRenewEngine(t, s, fake, f)
			if c.setup != nil {
				c.setup(t, s, user, fake)
			}
			bucket := s.env[policyapply.PolicyBucketEnv]
			if c.list {
				listed(s, a, c.gen, c.pend)
			} else {
				s.state(c.gen, c.pend, policyapply.StateApplied)
			}
			s.env[policyapply.PolicyBucketEnv] = bucket
			before := issueMark(t, s, user)
			args := []string{"endpoint", "renew", a.String(), "--wait", "0s"}
			if c.dry {
				args = append(args, "--dry-run")
			}
			out, se, code := s.run(args...)
			if code != 1 || out != "" {
				t.Fatalf("exit %d, %q %q", code, out, se)
			}
			for _, w := range c.want {
				if !strings.Contains(flat(se), w) {
					t.Errorf("stderr lacks %q:\n%s", w, se)
				}
			}
			if after := issueMark(t, s, user); after != before {
				t.Errorf("record %q, was %q", after, before)
			}
			if n := len(s.inboxMessages(a)); n != 0 {
				t.Errorf("%d messages mailed", n)
			}
			if len(fake.writes) != 0 || e.pushes != 0 || len(f.revokeCalls()) != 0 {
				t.Errorf("pushed: %v %v", fake.writes, f.revokeCalls())
			}
		})
	}
}

func TestRenewUnderPolicyDryRun(t *testing.T) {
	s := newShowEnv(t, true)
	a := ad("bob")
	renewSeed(t, s, a)
	listed(s, a, 3, 0)
	fake, _ := fakeReissue(t, s, true)
	f := fakeRenew(t, func(int) []apply.ConnzConn { return nil })
	out, se, code := s.run("endpoint", "renew", a.String(), "--dry-run")
	if code != 0 || !strings.Contains(out, "Would renew the credential of "+a.String()) {
		t.Errorf("exit %d, %q %q", code, out, se)
	}
	if len(fake.calls) != 0 || len(s.inboxMessages(a)) != 0 || len(f.revokeCalls()) != 0 {
		t.Errorf("something was done: %v", fake.calls)
	}
}

func TestRenewUnderPolicyDryRunWithoutKey(t *testing.T) {
	s := newShowEnv(t, true)
	a := ad("bob")
	renewSeed(t, s, a)
	listed(s, a, 3, 0)
	fake, _ := fakeReissue(t, s, false)
	noAccountRead(t)
	out, se, code := s.run("endpoint", "renew", a.String(), "--dry-run")
	want := "warning: the servers and the keys of " + a.String() + " were not checked: under a policy that needs the operator key"
	if code != 0 || !strings.Contains(out, a.String()) || !strings.Contains(flat(se), want) {
		t.Errorf("exit %d, %q %q", code, out, se)
	}
	if len(fake.calls) != 0 || len(s.inboxMessages(a)) != 0 {
		t.Errorf("something was done: %v", fake.calls)
	}
}

// A credential sent and not yet used is finished only when the endpoint's scoped key signed it.
func TestRenewUnderPolicyPendingCredential(t *testing.T) {
	for _, byScoped := range []bool{true, false} {
		t.Run(fmt.Sprintf("scoped %v", byScoped), func(t *testing.T) {
			s := newShowEnv(t, true)
			a := ad("bob")
			user, scoped := renewSeed(t, s, a)
			fake, _ := fakeReissue(t, s, true)
			if byScoped {
				s.state(3, 0, policyapply.StateApplied)
			}
			f, first, connect := pendingRenew(t, s.fleetEnv, a, connOf)
			e := useRenewEngine(t, s, fake, f)
			if !byScoped {
				s.state(3, 0, policyapply.StateApplied)
			}
			connect()
			out, se, code := s.run("endpoint", "renew", a.String(), "--wait", "0s", "--json")
			var j map[string]any
			if json.Unmarshal([]byte(out), &j) != nil || j["signed"] != !byScoped {
				t.Fatalf("exit %d, %q %q", code, out, se)
			}
			msgs := s.inboxMessages(a)
			if byScoped {
				if code != 0 || len(msgs) != 1 || e.pushes != 1 || fake.ats[0].Unix() != first.IssuedAt-1 {
					t.Errorf("exit %d, %d messages, %d pushes, %q", code, len(msgs), e.pushes, se)
				}
				return
			}
			uc, err := jwt.DecodeUserClaims(string(msgs[len(msgs)-1].Data))
			if err != nil || len(msgs) != 2 || uc.Issuer != scoped || first.Issuer == scoped || uc.Subject != user {
				t.Errorf("%d messages, last %+v %v", len(msgs), uc, err)
			}
		})
	}
}

// A push that reached the servers and not the record in force is finished by the next run, not signed over.
func TestRenewUnderPolicyRunAgainAfterLedgerNotUpdated(t *testing.T) {
	s := newShowEnv(t, true)
	a := ad("bob")
	user, _ := renewSeed(t, s, a)
	s.state(3, 0, policyapply.StateApplied)
	fake, _ := fakeReissue(t, s, true)
	f := renewAtProof(t, s.fleetEnv, a, true, func(*renewFake, *jwt.UserClaims) {})
	e := useRenewEngine(t, s, fake, f)
	fake.writeErr = &engine.LedgerUpdateError{Err: errors.New("no ledger")}
	_, se, code := s.run("endpoint", "renew", a.String())
	if code != 1 || !strings.Contains(flat(se), "cancelled on every server but the policy record was not updated") {
		t.Fatalf("exit %d, %q", code, se)
	}
	fake.writeErr = nil
	out, se, code := s.run("endpoint", "renew", a.String())
	if code != 0 || len(s.inboxMessages(a)) != 1 || e.pushes != 1 || !fake.done {
		t.Errorf("exit %d, %d messages, %d pushes, %q %q", code, len(s.inboxMessages(a)), e.pushes, out, se)
	}
	tok, err := s.ledger.InForceJWT()
	if err != nil {
		t.Fatal(err)
	}
	ac, err := jwt.DecodeAccountClaims(tok)
	if err != nil {
		t.Fatal(err)
	}
	_, uc := s.theMessage(a)
	if got := ac.Revocations[apply.RevocationKey(user)]; got != uc.IssuedAt-1 {
		t.Errorf("the record in force revokes at %d, new iat %d", got, uc.IssuedAt)
	}
}

// The lock is lost after every server has cancelled the old credential, while the record in force is replaced: the message
// says that it is cancelled. The lock is extended, and so found lost, after 10 seconds.
func TestRenewUnderPolicyLosesTheLockAfterThePush(t *testing.T) {
	s := newShowEnv(t, true)
	a := ad("bob")
	renewSeed(t, s, a)
	s.state(3, 0, policyapply.StateApplied)
	fake, _ := fakeReissue(t, s, true)
	f := renewAtProof(t, s.fleetEnv, a, true, func(*renewFake, *jwt.UserClaims) {})
	e := useRenewEngine(t, s, fake, f)
	fake.writeErr = &engine.LedgerUpdateError{Err: context.Canceled}
	var cause error
	e.after = func(ctx context.Context) {
		s.holdNameLock(a)
		select {
		case <-ctx.Done():
		case <-time.After(time.Minute):
		}
		cause = context.Cause(ctx)
	}
	out, se, code := s.run("endpoint", "renew", a.String())
	if !errors.Is(cause, admin.ErrLockLost) || e.pushes != 1 {
		t.Fatalf("the lock was not lost after the push (%v, %d pushes), so this proves nothing", cause, e.pushes)
	}
	want := "error: o.g.bob uses the new credential, but the old one is cancelled on every server but the policy record was not updated: " +
		config.Clean(fake.writeErr.Error()) + "; run the same command again hint: mashctl endpoint renew o.g.bob"
	if code != 1 || out != "" || !strings.HasSuffix(flat(se), want) {
		t.Errorf("exit %d, %q %q, want it to end with %q", code, out, flat(se), want)
	}
}

// What stops the cancellation after the credential is out.
func TestRenewUnderPolicyCancellationStops(t *testing.T) {
	cases := []struct {
		name  string
		setup func(t *testing.T, s *showEnv, a sap.Address, e *renewEngine) func(user string, iat int64)
		want  []string
	}{
		{"name lock lost", func(_ *testing.T, s *showEnv, a sap.Address, e *renewEngine) func(string, int64) {
			e.before = func() { s.holdNameLock(a) }
			return nil
		}, []string{"this run did not cancel the old one", "run the same command again"}},
		{"engine refuses", func(_ *testing.T, _ *showEnv, _ sap.Address, e *renewEngine) func(string, int64) {
			return func(string, int64) { e.pre = &engine.CreatePendingError{Generation: 4} }
		}, []string{"uses the new credential, but the old one is not cancelled: generation 4 is pending, not on every server; " +
			"finish the policy first, then run the same command again", "hint: mashctl policy apply --finish"}},
		{"record revokes at the new credential", func(t *testing.T, s *showEnv, _ sap.Address, _ *renewEngine) func(string, int64) {
			return func(user string, iat int64) { replaceRecord(t, s, revokeKeyAt(user, time.Unix(iat, 0))) }
		}, []string{"the record of the policy in force has a revocation", "so this run cancelled nothing"}},
		{"another generation applied", func(t *testing.T, s *showEnv, _ sap.Address, _ *renewEngine) func(string, int64) {
			return func(string, int64) { commitRecord(t, s, 3, 4, func(*jwt.AccountClaims) {}) }
		}, []string{"uses the new credential, but the old one is not cancelled: generation 4 was applied by another run; " +
			"run the same command again", "hint: mashctl endpoint renew o.g.bob"}},
		{"write fails", func(_ *testing.T, _ *showEnv, _ sap.Address, e *renewEngine) func(string, int64) {
			e.writeErr = errors.New("boom")
			return nil
		}, []string{"uses the new credential, but the old one is not cancelled: boom"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := newShowEnv(t, true)
			a := ad("bob")
			renewSeed(t, s, a)
			s.state(3, 0, policyapply.StateApplied)
			fake, _ := fakeReissue(t, s, true)
			var during func(string, int64)
			f := renewAtProof(t, s.fleetEnv, a, true, func(_ *renewFake, uc *jwt.UserClaims) {
				if during != nil {
					during(uc.Subject, uc.IssuedAt)
				}
			})
			e := useRenewEngine(t, s, fake, f)
			during = c.setup(t, s, a, e)
			out, se, code := s.run("endpoint", "renew", a.String())
			if code != 1 || out != "" || e.pushes != 0 || len(f.revokeCalls()) != 0 {
				t.Fatalf("exit %d, %d pushes, %q %q", code, e.pushes, out, se)
			}
			for _, w := range c.want {
				if !strings.Contains(flat(se), w) {
					t.Errorf("stderr lacks %q:\n%s", w, se)
				}
			}
			if strings.Contains(se, "nothing was changed") {
				t.Errorf("says nothing was changed:\n%s", se)
			}
		})
	}
}

// A policy applied after renew read that there is none stops it, before the signature or before the cancellation.
func TestRenewPolicyAppears(t *testing.T) {
	for _, pending := range []bool{false, true} {
		for _, when := range []string{"before the signature", "during the wait"} {
			t.Run(fmt.Sprintf("%s, pending %v", when, pending), func(t *testing.T) {
				s := newShowEnv(t, true)
				a := ad("bob")
				user, _ := renewSeed(t, s, a)
				fake, _ := fakeReissue(t, s, true)
				appear := func() {
					if pending {
						s.state(0, 1, policyapply.StateApplied)
						return
					}
					s.state(3, 0, policyapply.StateApplied)
				}
				heldInWait := false
				f := renewAtProof(t, s.fleetEnv, a, true, func(*renewFake, *jwt.UserClaims) {
					ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
					defer cancel()
					unlock, err := s.ledger.Lock(ctx)
					if heldInWait = err != nil; err == nil {
						unlock()
					}
					if when == "during the wait" {
						appear()
					}
				})
				if when == "before the signature" { // the probe opens after the first reads and before the signature
					prev := renewOpenProbe
					renewOpenProbe = func(c config.Config, env func(string) string) (connProbe, func(), error) {
						appear()
						return prev(c, env)
					}
					t.Cleanup(func() { renewOpenProbe = prev })
				}
				before := issueMark(t, s, user)
				out, se, code := s.run("endpoint", "renew", a.String())
				if code != 1 || out != "" || len(f.revokeCalls()) != 0 || len(fake.calls) != 0 {
					t.Fatalf("exit %d, revoked %v, %q %q", code, f.revokeCalls(), out, se)
				}
				why := "a policy was applied meanwhile"
				if pending {
					why = "generation 1 is pending"
				}
				want := []string{why}
				if when == "before the signature" {
					want = append(want, "nothing was changed")
					if after := issueMark(t, s, user); after != before || len(s.inboxMessages(a)) != 0 {
						t.Errorf("signed: %q, was %q", after, before)
					}
				} else {
					want = append(want, "uses the new credential, but the old one is not cancelled", "run the same command again")
					if heldInWait {
						t.Error("the policy lock was held while waiting")
					}
				}
				for _, w := range want {
					if !strings.Contains(flat(se), w) {
						t.Errorf("stderr lacks %q:\n%s", w, se)
					}
				}
			})
		}
	}
}

// With the switch on and no policy committed, renew signs with the account's key and revokes as before.
func TestRenewWithNoPolicyInForce(t *testing.T) {
	s := newShowEnv(t, true)
	a := ad("bob")
	user, scoped := renewSeed(t, s, a)
	fake, _ := fakeReissue(t, s, true)
	f := renewAtProof(t, s.fleetEnv, a, true, func(*renewFake, *jwt.UserClaims) {})
	out, se, code := s.run("endpoint", "renew", a.String())
	if code != 0 {
		t.Fatalf("exit %d, %q %q", code, out, se)
	}
	_, uc := s.theMessage(a)
	if uc.Issuer == scoped || len(uc.Permissions.Sub.Allow) == 0 {
		t.Errorf("issuer %s, %+v", uc.Issuer, uc.Permissions)
	}
	if issuedGen(t, s, user) != 0 || len(f.revokeCalls()) != 1 || len(fake.calls) != 0 {
		t.Errorf("generation %d, revokes %v, engine %v", issuedGen(t, s, user), f.revokeCalls(), fake.calls)
	}
}
