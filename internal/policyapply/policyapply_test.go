package policyapply

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nats-io/jwt/v2"
	"github.com/nats-io/nkeys"

	"github.com/bogworks/mash/internal/listset"
	"github.com/bogworks/mash/internal/policy"
)

var update = flag.Bool("update", false, "rewrite the golden files in testdata")

type world struct {
	t        *testing.T
	k        keys
	c1, c2   *listset.Compiled
	j1, j2   string
	cluster  *fakeCluster
	prober   fakeProber
	wit      fakeWitnesses
	servers  []string
	expect   Expect
	previous *Candidate
}

func newWorld(t *testing.T, onGen1 ...string) *world {
	t.Helper()
	w := &world{t: t, k: newKeys(t), servers: []string{"s1", "s2"}}
	w.c1, w.c2 = compile(t, set1()), compile(t, set2())
	w.j1, w.j2 = w.k.build(t, w.c1), w.k.build(t, w.c2, w.k.revoked)
	w.cluster = newCluster(w.j1, w.servers...)
	w.prober = fakeProber{cluster: w.cluster, byGen: map[uint64]*listset.Compiled{1: w.c1, 2: w.c2}, allow: map[string]bool{}}
	w.wit = witnessesFor(w.servers, "foo.c.core", "foo.c.docs", "foo.c.sdk")
	var err error
	if w.expect, err = NewExpect(w.c1, w.c2, []string{w.k.revoked}); err != nil {
		t.Fatal(err)
	}
	w.previous = &Candidate{Generation: 1, Compiled: w.c1, Signers: w.k.signers}
	return w
}

// rec1 is the record in force of the first generation: its digest is that of c1.
func (w *world) rec1() listset.Record {
	return listset.Record{Generation: 1, Signed: listset.DigestCompiled(w.c1)}
}

func (w *world) gate() GateInput {
	rec, _, _ := listset.Accept(listset.Record{Generation: 1}, set2(), []byte("x"))
	return GateInput{
		Cluster: w.cluster, Prober: w.prober, Witnesses: w.wit, Account: w.k.acctPub,
		Record: rec, Compiled: w.c2, Previous: w.previous, Expect: w.expect, Signers: w.k.signers, OldKeys: w.oldKeys(), Now: fixedNow,
	}
}

// oldKeys is the inventory of the old credentials: core's is the revoked key, the others have none.
func (w *world) oldKeys() map[string][]OldKey {
	return map[string][]OldKey{"foo.c.core": {{PublicKey: w.k.revoked, IssuedAt: time.Unix(1000, 0)}}, "foo.c.docs": {}, "foo.c.sdk": {}}
}

func (w *world) run(l Ledger, ls listset.ListSet, received string) RunInput {
	return RunInput{
		Cluster: w.cluster, Prober: w.prober, Witnesses: w.wit, Ledger: l, Account: w.k.acctPub,
		ListSet: ls, Received: []byte(received), Previous: w.c1, Trust: w.k.trust(w.t),
		RevokedKeys: []string{w.k.revoked}, Now: fixedNow,
		Signers: w.k.signers, PreviousSigners: w.k.signers, OldKeys: w.oldKeys(),
		Signer: SignerFuncs{
			SignFn: func(_ listset.Record, c *listset.Compiled) (string, error) {
				return w.k.build(w.t, c, w.k.revoked), nil
			},
		},
	}
}

func gens(st Status) map[string]string {
	out := map[string]string{}
	for _, s := range st.Servers {
		if s.Generation == nil {
			out[s.Server] = "null"
		} else {
			out[s.Server] = string(rune('0' + *s.Generation))
		}
	}
	return out
}

func hasFailure(st Status, server, sender, check string) bool {
	for _, f := range st.Failing {
		if f.Server == server && f.Sender == sender && f.Check == check {
			return true
		}
	}
	return false
}

func TestNewExpect(t *testing.T) {
	w := newWorld(t)
	if len(w.expect.Removed) != 8 {
		t.Fatalf("removed = %+v", w.expect.Removed)
	}
	// core's mail to itself is removed too (the shared verb closes), and sorts before its mail to sdk.
	if r0 := w.expect.Removed[0]; r0.Sender != "foo.c.core" || r0.Receiver != "foo.c.core" || r0.Verb != listset.Mail {
		t.Errorf("self-reach not listed first: %+v", r0)
	}
	r := w.expect.Removed[1]
	if r.Sender != "foo.c.core" || r.Receiver != "foo.c.sdk" || r.Verb != listset.Mail || r.Probe.Name != "core" {
		t.Errorf("first removed = %+v", r)
	}
	if len(r.Probe.Tags) == 0 {
		t.Error("probe has no old tags")
	}
	// core's allow of docs goes with the tag: the old tags still reach it under the new template.
	if len(w.expect.CredentialOnly) != 4 || w.expect.CredentialOnly[0].Receiver != "foo.c.docs" {
		t.Errorf("credential only = %+v", w.expect.CredentialOnly)
	}
	for _, r := range append(slices.Clone(w.expect.Removed), w.expect.CredentialOnly...) {
		if r.Current.Sender != r.Sender || r.Current.Name == "" {
			t.Errorf("current credential = %+v", r.Current)
		}
	}
	for _, r := range w.expect.CredentialOnly {
		if slices.Equal(r.Current.Tags, r.Probe.Tags) {
			t.Errorf("tag-only narrowing keeps the tags: %+v", r)
		}
	}
	for _, r := range w.expect.Removed {
		if (r.Verb == listset.Heartbeat) != (r.Op == OpSub) {
			t.Errorf("op %s for verb %s", r.Op, r.Verb)
		}
	}
	first, err := NewExpect(nil, w.c1, nil)
	if err != nil || len(first.Removed) != 0 {
		t.Errorf("first generation: %+v %v", first, err)
	}
}

func TestGenerationOf(t *testing.T) {
	w := newWorld(t)
	cands := []Candidate{{Generation: 2, Compiled: w.c2, RevokedKeys: []string{w.k.revoked}}, {Generation: 1, Compiled: w.c1}}
	if g, ok := GenerationOf(w.j2, cands); !ok || g != 2 {
		t.Errorf("j2 = %d %v", g, ok)
	}
	if g, ok := GenerationOf(w.j1, cands); !ok || g != 1 {
		t.Errorf("j1 = %d %v", g, ok)
	}
	if _, ok := GenerationOf("not a jwt", cands); ok {
		t.Error("garbage matched")
	}
	other := compile(t, listset.ListSet{Owner: "foo", Switches: switches("foo.c", "shared", "shared", "shared", "shared"),
		Senders: []listset.SenderLists{{Sender: "foo.c.core"}}})
	if _, ok := GenerationOf(w.k.build(t, other), cands); ok {
		t.Error("unknown templates matched")
	}
	// Target templates without the revocation do not count as the target.
	if _, ok := GenerationOf(w.k.build(t, w.c2), cands); ok {
		t.Error("missing revocation matched")
	}
}

func TestGateApplied(t *testing.T) {
	w := newWorld(t)
	w.cluster.set("s1", w.j2)
	w.cluster.set("s2", w.j2)
	st, err := Gate(context.Background(), w.gate())
	if err != nil {
		t.Fatal(err)
	}
	if st.State != StateApplied || !st.InForce || len(st.Failing) != 0 {
		t.Fatalf("%+v", st)
	}
}

func TestGateHeldBackServerIsPartial(t *testing.T) {
	w := newWorld(t)
	w.cluster.set("s1", w.j2)
	st, _ := Gate(context.Background(), w.gate())
	if st.State != StatePartial || st.InForce {
		t.Fatalf("%+v", st)
	}
	if g := gens(st); g["s1"] != "2" || g["s2"] != "1" {
		t.Errorf("servers = %v", g)
	}
	if !hasFailure(st, "s2", "", CheckGeneration) || hasFailure(st, "s1", "", CheckGeneration) {
		t.Errorf("failing = %+v", st.Failing)
	}
	if !hasFailure(st, "s2", "foo.c.core", CheckRefused) {
		t.Errorf("s2 should allow the removed reach: %+v", st.Failing)
	}
	if !hasFailure(st, "s2", "", CheckRevoked) {
		t.Errorf("s2 lacks the revocation: %+v", st.Failing)
	}
}

func TestGateRevokedMissing(t *testing.T) {
	w := newWorld(t)
	w.cluster.set("s1", w.j2)
	w.cluster.set("s2", w.k.build(t, w.c2)) // target templates, no revocation
	st, _ := Gate(context.Background(), w.gate())
	var found bool
	for _, f := range st.Failing {
		if f.Server == "s2" && f.Check == CheckRevoked && strings.Contains(f.Detail, w.k.revoked) {
			found = true
		}
	}
	if !found || hasFailure(st, "s1", "", CheckRevoked) {
		t.Errorf("failing = %+v", st.Failing)
	}
	if st.State != StatePartial {
		t.Errorf("state = %s", st.State)
	}
}

func TestGateWitnessOpen(t *testing.T) {
	w := newWorld(t)
	w.cluster.set("s1", w.j2)
	w.cluster.set("s2", w.j2)
	w.wit.open[WitnessKey{"s2", "foo.c.core"}] = true
	st, _ := Gate(context.Background(), w.gate())
	if st.State != StatePartial || !hasFailure(st, "s2", "foo.c.core", CheckWitness) || len(st.Failing) != 1 {
		t.Fatalf("%+v", st)
	}
}

func TestGateRemovedReachAllowedOnOneServer(t *testing.T) {
	w := newWorld(t)
	w.cluster.set("s1", w.j2)
	w.cluster.set("s2", w.j2)
	w.prober.allow["s2"] = true
	st, _ := Gate(context.Background(), w.gate())
	if st.State != StatePartial || !hasFailure(st, "s2", "foo.c.core", CheckRefused) || hasFailure(st, "s1", "foo.c.core", CheckRefused) {
		t.Fatalf("%+v", st.Failing)
	}
}

// A tag-only narrowing: the old tags still reach the receiver under the target template, the target tags do not. With
// every server on the target generation the target credential is refused and the gate applies.
func TestGateTagOnlyNarrowingTargetRefused(t *testing.T) {
	w := newWorld(t)
	if len(w.expect.CredentialOnly) == 0 {
		t.Fatal("no tag-only narrowing in the fixture")
	}
	w.cluster.set("s1", w.j2)
	w.cluster.set("s2", w.j2)
	st, _ := Gate(context.Background(), w.gate())
	if st.State != StateApplied || !st.InForce || len(st.Failing) != 0 {
		t.Fatalf("%+v", st)
	}
}

// A server that still holds the previous generation grants the target tags the receiver: refused_current names it.
func TestGateTagOnlyNarrowingTargetStillGranted(t *testing.T) {
	w := newWorld(t)
	w.cluster.set("s1", w.j2)
	st, _ := Gate(context.Background(), w.gate())
	if st.State != StatePartial || st.InForce {
		t.Fatalf("%+v", st)
	}
	co := w.expect.CredentialOnly[0]
	found := false
	for _, f := range st.Failing {
		if f.Check == CheckRefusedCurrent && f.Server == "s2" && f.Sender == co.Sender &&
			strings.Contains(f.Detail, co.Receiver) && strings.Contains(f.Detail, string(co.Verb)) {
			found = true
		}
		if f.Check == CheckRefusedCurrent && f.Server == "s1" {
			t.Errorf("s1 holds the target: %+v", f)
		}
	}
	if !found {
		t.Fatalf("no refused_current for s2/%s: %+v", co.Sender, st.Failing)
	}
}

func TestGateIncompleteServerSet(t *testing.T) {
	w := newWorld(t)
	w.cluster.expected = 3
	st, _ := Gate(context.Background(), w.gate())
	if st.State != StatePartial || st.InForce || !hasFailure(st, "", "", CheckServerSet) {
		t.Fatalf("%+v", st)
	}
}

func TestGateUnknownGenerationIsNull(t *testing.T) {
	w := newWorld(t)
	w.cluster.set("s1", w.j2)
	w.cluster.set("s2", "garbage")
	w.prober.allow["s2"] = true
	st, _ := Gate(context.Background(), w.gate())
	b, _ := json.Marshal(st)
	if !strings.Contains(string(b), `{"server":"s2","generation":null}`) {
		t.Errorf("json = %s", b)
	}
	if st.State != StatePartial {
		t.Errorf("state = %s", st.State)
	}
}

func TestRunApplied(t *testing.T) {
	w := newWorld(t)
	l := NewMemLedgerWith(w.rec1(), InForceDetail{JWT: w.j1})
	var seen []State
	in := w.run(l, set2(), "bytes-2")
	in.OnStatus = func(s Status) { seen = append(seen, s.State) }
	st, err := Run(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	if st.State != StateApplied || !st.InForce || st.Generation != 2 {
		t.Fatalf("%+v", st)
	}
	if rec, _ := l.InForce(); rec.Generation != 2 {
		t.Errorf("in force = %d", rec.Generation)
	}
	if len(seen) != 1 || seen[0] != StateApplying {
		t.Errorf("seen = %v", seen)
	}
}

func TestRunForwardFinishesDroppedPush(t *testing.T) {
	w := newWorld(t)
	w.cluster.dropN["s2"] = 1 // the first push never reaches s2
	l := NewMemLedgerWith(w.rec1(), InForceDetail{JWT: w.j1})
	st, err := Run(context.Background(), w.run(l, set2(), "bytes-2"))
	if err != nil || st.State != StateApplied {
		t.Fatalf("%+v %v", st, err)
	}
	if rec, _ := l.InForce(); rec.Generation != 2 {
		t.Errorf("in force = %d", rec.Generation)
	}
	if len(w.cluster.pushes) != 2 {
		t.Errorf("pushes = %d", len(w.cluster.pushes))
	}
}

// noOlderPush fails when any JWT pushed to the cluster is not one of the target generation's (every push is the target,
// or carries generation 2): no write re-pushes an older account record.
func noOlderPush(t *testing.T, w *world) {
	t.Helper()
	if len(w.cluster.pushes) == 0 {
		t.Fatal("nothing was pushed")
	}
	for i, tok := range w.cluster.pushes {
		claims, err := jwt.DecodeAccountClaims(tok)
		if err != nil {
			t.Fatal(err)
		}
		if g, ok := generationOfClaims(claims, []Candidate{{Generation: 2, Compiled: w.c2, Signers: w.k.signers}}); !ok || g != 2 {
			t.Errorf("push %d is not the target generation: an older account record was pushed", i)
		}
	}
}

// A server that refuses every push: the run is partial, the generation stays pending with the target JWT, and no
// older JWT ever reaches any server. A second run of the same file, once the server takes the push, finishes it.
func TestRunForwardOnlyRefusingServerStaysPending(t *testing.T) {
	w := newWorld(t)
	w.cluster.failPush["s2"] = true
	l := NewMemLedgerWith(w.rec1(), InForceDetail{JWT: w.j1})
	st, err := Run(context.Background(), w.run(l, set2(), "bytes-2"))
	if err != nil {
		t.Fatal(err)
	}
	if st.State != StatePartial || st.InForce {
		t.Fatalf("%+v", st)
	}
	if g := gens(st); g["s1"] != "2" || g["s2"] != "1" {
		t.Errorf("servers = %v (s1 holds the target, s2 is left where it was)", g)
	}
	noOlderPush(t, w)
	if rec, _ := l.InForce(); rec.Generation != 1 {
		t.Errorf("committed generation %d", rec.Generation)
	}
	rec, ok, _ := l.Pending()
	if !ok || rec.Generation != 2 {
		t.Fatalf("pending = %+v %v, want generation 2", rec, ok)
	}
	if pj, _ := l.PendingJWT(); pj != w.j2 {
		t.Errorf("pending JWT = %q, want the target JWT", pj)
	}
	if jwts, _ := w.cluster.AccountJWTs(context.Background(), ""); jwts["s1"] != w.j2 || jwts["s2"] != w.j1 {
		t.Error("the servers were not left holding the target on s1 and what they had on s2")
	}

	// The same file again, with the server taking pushes: it finishes forward.
	w.cluster.failPush["s2"] = false
	st, err = Run(context.Background(), w.run(l, set2(), "bytes-2"))
	if err != nil || st.State != StateApplied {
		t.Fatalf("second run: %+v %v", st, err)
	}
	noOlderPush(t, w)
	if rec, _ := l.InForce(); rec.Generation != 2 {
		t.Errorf("in force = %d", rec.Generation)
	}
	if _, ok, _ := l.Pending(); ok {
		t.Error("pending not cleared after the second run")
	}
}

// A second run of the same file, with the server still refusing, stays pending and still pushes nothing older.
func TestRunForwardOnlyRetryStillRefusedStaysPending(t *testing.T) {
	w := newWorld(t)
	w.cluster.failPush["s2"] = true
	l := NewMemLedgerWith(w.rec1(), InForceDetail{JWT: w.j1})
	for i := range 2 {
		st, err := Run(context.Background(), w.run(l, set2(), "bytes-2"))
		if err != nil || st.State != StatePartial {
			t.Fatalf("run %d: %+v %v", i, st, err)
		}
		noOlderPush(t, w)
		if _, ok, _ := l.Pending(); !ok {
			t.Fatalf("run %d: pending cleared", i)
		}
	}
}

func TestRunNotCommittedWhenCheckFails(t *testing.T) {
	w := newWorld(t)
	w.prober.allow["s1"] = true
	l := NewMemLedgerWith(w.rec1(), InForceDetail{JWT: w.j1})
	st, err := Run(context.Background(), w.run(l, set2(), "bytes-2"))
	if err != nil || st.State != StatePartial || !hasFailure(st, "s1", "foo.c.core", CheckRefused) {
		t.Fatalf("%+v %v", st, err)
	}
	if rec, _ := l.InForce(); rec.Generation != 1 {
		t.Errorf("committed generation %d", rec.Generation)
	}
	if len(w.cluster.pushes) != 1 {
		t.Errorf("re-pushed although every server held the target: %d pushes", len(w.cluster.pushes))
	}
}

func TestRunConcurrentSingleWinner(t *testing.T) {
	w := newWorld(t)
	l := NewMemLedgerWith(w.rec1(), InForceDetail{JWT: w.j1})
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i := range errs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, errs[i] = Run(context.Background(), w.run(l, set2(), "bytes-"+string(rune('a'+i))))
		}()
	}
	wg.Wait()
	var ok, stale int
	for _, e := range errs {
		switch {
		case e == nil:
			ok++
		case errors.Is(e, listset.ErrStaleBase), errors.Is(e, ErrPreviousMismatch): // the loser reads generation 2 in force
			stale++
		default:
			t.Errorf("unexpected error %v", e)
		}
	}
	if ok != 1 || stale != 1 {
		t.Fatalf("ok=%d stale=%d", ok, stale)
	}
}

func TestRunMutatedCompiledRefusedBeforePush(t *testing.T) {
	w := newWorld(t)
	l := NewMemLedgerWith(w.rec1(), InForceDetail{JWT: w.j1})
	in := w.run(l, set2(), "bytes-2")
	in.Signer = withSign(in.Signer, func(_ listset.Record, c *listset.Compiled) (string, error) {
		c.Users[0].Tags = append(c.Users[0].Tags, "allow:foo.c.sdk")
		return w.k.build(t, c, w.k.revoked), nil
	})
	_, err := Run(context.Background(), in)
	if !errors.Is(err, ErrSignedMismatch) {
		t.Fatalf("err = %v", err)
	}
	if len(w.cluster.pushes) != 0 {
		t.Error("pushed")
	}
}

func TestRunJWTNotCarryingTargetRefused(t *testing.T) {
	w := newWorld(t)
	l := NewMemLedgerWith(w.rec1(), InForceDetail{JWT: w.j1})
	in := w.run(l, set2(), "bytes-2")
	in.Signer = withSign(in.Signer, func(listset.Record, *listset.Compiled) (string, error) { return w.j1, nil })
	if _, err := Run(context.Background(), in); !errors.Is(err, ErrSignedMismatch) || len(w.cluster.pushes) != 0 {
		t.Fatalf("err = %v, pushes %d", err, len(w.cluster.pushes))
	}
}

func TestRunRefusedListSet(t *testing.T) {
	w := newWorld(t)
	l := NewMemLedgerWith(w.rec1(), InForceDetail{JWT: w.j1})
	bad := set2()
	bad.Senders = append(bad.Senders, listset.SenderLists{Sender: "bar.c.x"})
	st, err := Run(context.Background(), w.run(l, bad, "b"))
	if err != nil || st.State != StateRefused || len(st.Refusals) == 0 || st.InForce {
		t.Fatalf("%+v %v", st, err)
	}
	if len(w.cluster.pushes) != 0 {
		t.Error("pushed")
	}
	stale := set2()
	stale.Base = 0
	if _, err := Run(context.Background(), w.run(l, stale, "b")); !errors.Is(err, listset.ErrStaleBase) {
		t.Errorf("err = %v", err)
	}
}

func TestMemLedgerCompareAndCommit(t *testing.T) {
	l := NewMemLedger(listset.Record{Generation: 3})
	if err := l.CompareAndCommit(2, listset.Record{Generation: 3}); !errors.Is(err, listset.ErrStaleBase) {
		t.Errorf("err = %v", err)
	}
	if err := l.CompareAndCommit(3, listset.Record{Generation: 4}); err != nil {
		t.Fatal(err)
	}
	if rec, _ := l.InForce(); rec.Generation != 4 {
		t.Errorf("generation %d", rec.Generation)
	}
}

func TestStatusGolden(t *testing.T) {
	w := newWorld(t)
	w.cluster.set("s1", w.j2)
	st, _ := Gate(context.Background(), w.gate())
	got, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	got = append(got, '\n')
	path := filepath.Join("testdata", "status_partial.golden.json")
	if *update {
		if err := os.MkdirAll("testdata", 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, got, 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("%v (run go test -run Golden -update)", err)
	}
	if !bytes.Equal(got, want) {
		t.Errorf("status differs from %s (run with -update to rewrite):\n%s", path, got)
	}
}

func TestGenerationOfSigners(t *testing.T) {
	w := newWorld(t)
	cands := []Candidate{{Generation: 2, Compiled: w.c2, RevokedKeys: []string{w.k.revoked}, Signers: w.k.signers}}
	if g, ok := GenerationOf(w.j2, cands); !ok || g != 2 {
		t.Fatalf("expected signers = %d %v", g, ok)
	}
	extraKP, _ := nkeys.CreateAccount()
	extra, _ := extraKP.PublicKey()
	if _, ok := GenerationOf(w.k.buildWith(t, w.c2, w.k.signers, []string{extra}, w.k.revoked), cands); ok {
		t.Error("a JWT with an extra signing key was read as the target")
	}
	if _, ok := GenerationOf(w.k.buildWith(t, w.c2, map[string]string{"foo.c": extra}, nil, w.k.revoked), cands); ok {
		t.Error("a JWT with another signer was read as the target")
	}
}

func TestGateRefusesTargetWithoutSigners(t *testing.T) {
	w := newWorld(t)
	w.cluster.set("s1", w.j2)
	w.cluster.set("s2", w.j2)
	in := w.gate()
	in.Signers = nil
	st, _ := Gate(context.Background(), in)
	if st.State != StatePartial || !hasFailure(st, "", "", CheckGeneration) || st.Failing[0].Detail != NoSignersDetail {
		t.Fatalf("%+v", st)
	}
	r := w.run(NewMemLedgerWith(w.rec1(), InForceDetail{JWT: w.j1}), set2(), "bytes-2")
	r.Signers = nil
	st, err := Run(context.Background(), r)
	if err != nil || st.State != StatePartial || !hasFailure(st, "", "", CheckGeneration) || len(w.cluster.pushes) != 0 {
		t.Fatalf("%+v %v pushes %d", st, err, len(w.cluster.pushes))
	}
}

func TestGateOldKeyNotRevoked(t *testing.T) {
	w := newWorld(t)
	w.cluster.set("s1", w.j2)
	w.cluster.set("s2", w.j2)
	// Tag-only narrowing, and the old key is not among the revoked keys.
	in := w.gate()
	in.Expect.RevokedKeys = nil
	st, _ := Gate(context.Background(), in)
	if st.State == StateApplied || !hasFailure(st, "", "foo.c.core", CheckOldKeyNotRevoked) {
		t.Fatalf("empty RevokedKeys: %+v", st)
	}
	var named bool
	for _, f := range st.Failing {
		named = named || (f.Check == CheckOldKeyNotRevoked && strings.Contains(f.Detail, w.k.revoked))
	}
	if !named {
		t.Errorf("the key is not named: %+v", st.Failing)
	}
	// Missing inventory fails closed.
	in = w.gate()
	in.OldKeys = nil
	if st, _ = Gate(context.Background(), in); st.State == StateApplied || !hasFailure(st, "", "foo.c.core", CheckOldKeyNotRevoked) {
		t.Fatalf("no inventory: %+v", st)
	}
	// With the old key revoked the gate applies.
	if st, _ = Gate(context.Background(), w.gate()); st.State != StateApplied {
		t.Fatalf("%+v", st)
	}
	// A removed sender's keys must be revoked too.
	in = w.gate()
	in.Compiled = &listset.Compiled{Owner: w.c2.Owner, Templates: w.c2.Templates, Users: w.c2.Users[1:]}
	in.OldKeys = map[string][]OldKey{"foo.c.core": {{PublicKey: "UOLD"}}, "foo.c.docs": {}, "foo.c.sdk": {}}
	if st, _ = Gate(context.Background(), in); !hasFailure(st, "", "foo.c.core", CheckOldKeyNotRevoked) {
		t.Fatalf("removed sender: %+v", st.Failing)
	}
}

func TestRunPendingGeneration(t *testing.T) {
	w := newWorld(t)
	w.prober.allow["s1"] = true
	l := NewMemLedgerWith(w.rec1(), InForceDetail{JWT: w.j1})
	st, err := Run(context.Background(), w.run(l, set2(), "bytes-2"))
	if err != nil || st.State != StatePartial {
		t.Fatalf("%+v %v", st, err)
	}
	pend, ok, _ := l.Pending()
	if !ok || pend.Generation != 2 {
		t.Fatalf("pending = %+v %v", pend, ok)
	}
	pushes := len(w.cluster.pushes)

	other := set2()
	other.Senders[0].Allow = []string{"foo.c.docs"}
	in := w.run(l, other, "bytes-other")
	in.Signer = withSign(in.Signer, func(listset.Record, *listset.Compiled) (string, error) {
		t.Error("signed while a generation is pending")
		return "", errors.New("signed")
	})
	if _, err := Run(context.Background(), in); !errors.Is(err, ErrPendingGeneration) {
		t.Fatalf("err = %v", err)
	}
	if len(w.cluster.pushes) != pushes {
		t.Error("pushed while a generation is pending")
	}

	delete(w.prober.allow, "s1")
	st, err = Run(context.Background(), w.run(l, set2(), "bytes-2"))
	if err != nil || st.State != StateApplied {
		t.Fatalf("%+v %v", st, err)
	}
	if rec, _ := l.InForce(); rec.Generation != 2 {
		t.Errorf("in force = %d", rec.Generation)
	}
	if _, ok, _ := l.Pending(); ok {
		t.Error("pending not cleared")
	}
}

func TestRunRefusesOversizedJWT(t *testing.T) {
	w := newWorld(t)
	l := NewMemLedgerWith(w.rec1(), InForceDetail{JWT: w.j1})
	in := w.run(l, set2(), "bytes-2")
	in.Signer = withSign(in.Signer, func(listset.Record, *listset.Compiled) (string, error) {
		return strings.Repeat("a", policy.AccountJWTLimit+1), nil
	})
	_, err := Run(context.Background(), in)
	if !errors.Is(err, ErrAccountJWTTooLarge) || !strings.Contains(err.Error(), strconv.Itoa(policy.AccountJWTLimit+1)) || len(w.cluster.pushes) != 0 {
		t.Fatalf("err = %v pushes %d", err, len(w.cluster.pushes))
	}
}

func TestMemLedgerLockHonorsContext(t *testing.T) {
	l := NewMemLedger(listset.Record{})
	unlock, err := l.Lock(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := l.Lock(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v", err)
	}
	unlock()
	u2, err := l.Lock(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	u2()
}

// An allow list may name a receiver that is not a sender: removing it is still a removed reach, and it is probed.
func TestNewExpectReceiverNotASender(t *testing.T) {
	prev := set1()
	prev.Senders = []listset.SenderLists{{Sender: "foo.c.core", Allow: []string{"foo.d.ext"}}}
	target := set1()
	target.Senders = []listset.SenderLists{{Sender: "foo.c.core"}}
	e, err := NewExpect(compile(t, prev), compile(t, target), nil)
	if err != nil {
		t.Fatal(err)
	}
	var found bool
	for _, r := range slices.Concat(e.Removed, e.CredentialOnly) {
		found = found || (r.Sender == "foo.c.core" && r.Receiver == "foo.d.ext")
	}
	if !found {
		t.Fatalf("no removed reach to foo.d.ext: %+v", e)
	}
}

// A sender the target drops needs a closed witness on every server.
func TestGateRemovedSenderWitness(t *testing.T) {
	prev := set1()
	target := set1()
	target.Senders = prev.Senders[:2]
	e, err := NewExpect(compile(t, prev), compile(t, target), nil)
	if err != nil || !slices.Equal(e.RemovedSenders, []string{"foo.c.sdk"}) {
		t.Fatalf("%+v %v", e, err)
	}
	w := newWorld(t)
	w.cluster.set("s1", w.j2)
	w.cluster.set("s2", w.j2)
	in := w.gate()
	in.Expect.RemovedSenders = []string{"foo.c.gone"}
	w.wit.all = append(w.wit.all, WitnessKey{"s1", "foo.c.gone"}, WitnessKey{"s2", "foo.c.gone"})
	w.wit.open[WitnessKey{"s2", "foo.c.gone"}] = true
	in.Witnesses = w.wit
	st, _ := Gate(context.Background(), in)
	if st.State == StateApplied || !hasFailure(st, "s2", "foo.c.gone", CheckWitness) || hasFailure(st, "s1", "foo.c.gone", CheckWitness) {
		t.Fatalf("open: %+v", st.Failing)
	}
	delete(w.wit.open, WitnessKey{"s2", "foo.c.gone"})
	in.Witnesses = w.wit
	if st, _ = Gate(context.Background(), in); st.State != StateApplied {
		t.Fatalf("closed: %+v", st.Failing)
	}
	// With no witness reported at all for the removed sender, it is not proven closed.
	w.wit.all = w.wit.all[:len(w.wit.all)-2]
	in.Witnesses = w.wit
	if st, _ = Gate(context.Background(), in); !hasFailure(st, "s1", "foo.c.gone", CheckWitness) {
		t.Fatalf("missing: %+v", st.Failing)
	}
}

func TestRunRequiresOKAckFromEveryServer(t *testing.T) {
	w := newWorld(t)
	w.cluster.badAck["s2"] = true // s2 holds the target but did not acknowledge it
	l := NewMemLedgerWith(w.rec1(), InForceDetail{JWT: w.j1})
	st, err := Run(context.Background(), w.run(l, set2(), "bytes-2"))
	if err != nil || st.State == StateApplied || !hasFailure(st, "s2", "", CheckPush) {
		t.Fatalf("%+v %v", st, err)
	}
	if rec, _ := l.InForce(); rec.Generation != 1 {
		t.Errorf("committed generation %d", rec.Generation)
	}
}

// reencode returns tok with a different name, so the same templates, signers and revocations get another claims ID.
func reencode(t *testing.T, k keys, tok, name string) string {
	t.Helper()
	c, err := jwt.DecodeAccountClaims(tok)
	if err != nil {
		t.Fatal(err)
	}
	c.Name = name
	out, err := c.Encode(k.acct)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestGateTargetEqualToPreviousNeedsTheSignedToken(t *testing.T) {
	w := newWorld(t)
	target := reencode(t, w.k, w.j1, "target") // same content as generation 1, another claims ID
	w.cluster.set("s1", target)
	w.cluster.set("s2", w.j1) // the push to s2 was dropped
	in := w.gate()
	in.Compiled = w.c1
	in.Expect, _ = NewExpect(w.c1, w.c1, nil)
	in.OldKeys = map[string][]OldKey{}
	if st, _ := Gate(context.Background(), in); st.State != StateApplied {
		t.Fatalf("without the token content matching reads both as the target: %+v", st)
	}
	in.TargetJWT = target
	st, _ := Gate(context.Background(), in)
	if st.State == StateApplied || !hasFailure(st, "s2", "", CheckGeneration) || gens(st)["s2"] != "1" || gens(st)["s1"] != "2" {
		t.Fatalf("%+v", st)
	}
}

func TestGateRevocationOlderThanCredentialIssue(t *testing.T) {
	w := newWorld(t)
	revokeAt := func(at time.Time) string {
		c, _ := jwt.DecodeAccountClaims(w.j2)
		c.Revocations[w.k.revoked] = at.Unix()
		tok, err := c.Encode(w.k.acct)
		if err != nil {
			t.Fatal(err)
		}
		return tok
	}
	issued := time.Unix(5000, 0)
	keys := map[string][]OldKey{"foo.c.core": {{PublicKey: w.k.revoked, IssuedAt: issued}}, "foo.c.docs": {}, "foo.c.sdk": {}}
	for _, tc := range []struct {
		at      time.Time
		applied bool
	}{{issued.Add(-time.Second), false}, {issued, true}, {issued.Add(time.Hour), true}} {
		tok := revokeAt(tc.at)
		w.cluster.set("s1", tok)
		w.cluster.set("s2", tok)
		in := w.gate()
		in.OldKeys = keys
		st, _ := Gate(context.Background(), in)
		if (st.State == StateApplied) != tc.applied {
			t.Fatalf("revoked at %v: %+v", tc.at.Unix(), st)
		}
		if !tc.applied {
			var named bool
			for _, f := range st.Failing {
				named = named || (f.Check == CheckRevoked && strings.Contains(f.Detail, w.k.revoked) && strings.Contains(f.Detail, "older than the credential"))
			}
			if !named {
				t.Errorf("not named: %+v", st.Failing)
			}
		}
	}
}

func TestRunRefusesOversizedListSet(t *testing.T) {
	w := newWorld(t)
	l := NewMemLedgerWith(w.rec1(), InForceDetail{JWT: w.j1})
	in := w.run(l, set2(), "bytes-2")
	in.ServerLimits = []listset.ServerLimits{{Server: "tiny", MaxConnectLine: 400}}
	signed := false
	in.Signer = withSign(in.Signer, func(listset.Record, *listset.Compiled) (string, error) { signed = true; return "", nil })
	st, err := Run(context.Background(), in)
	if err != nil || st.State != StateRefused || len(st.Refusals) == 0 || st.Refusals[0].Stage != "size" || signed || len(w.cluster.pushes) != 0 {
		t.Fatalf("%+v %v signed %v pushes %d", st, err, signed, len(w.cluster.pushes))
	}
}

// A sender whose only removed reach is to its own address (its group's shared mail closes and it has no other
// receivers) is still listed, and the gate requires a probe refusal and a closed witness for it.
func TestGateSelfReachOnlyRemoval(t *testing.T) {
	solo := func(mail listset.Switch) listset.ListSet {
		return listset.ListSet{
			Owner:    "foo",
			Switches: switches("foo.c", mail, listset.Closed, listset.Closed, listset.Closed),
			Senders:  []listset.SenderLists{{Sender: "foo.c.solo"}},
		}
	}
	c1, c2 := compile(t, solo(listset.Shared)), compile(t, solo(listset.Closed))
	e, err := NewExpect(c1, c2, nil)
	if err != nil {
		t.Fatal(err)
	}
	all := slices.Concat(e.Removed, e.CredentialOnly)
	if len(all) != 1 || all[0].Sender != "foo.c.solo" || all[0].Receiver != "foo.c.solo" || all[0].Verb != listset.Mail || all[0].Op != OpPub {
		t.Fatalf("expect = %+v", e)
	}

	w := newWorld(t)
	servers := []string{"s1", "s2"}
	j2 := w.k.build(t, c2)
	w.cluster = newCluster(j2, servers...)
	w.prober = fakeProber{cluster: w.cluster, byGen: map[uint64]*listset.Compiled{1: c1, 2: c2}, allow: map[string]bool{}}
	w.wit = witnessesFor(servers, "foo.c.solo")
	in := w.gate()
	in.Compiled, in.Previous, in.Expect = c2, &Candidate{Generation: 1, Compiled: c1, Signers: w.k.signers}, e
	in.TargetJWT, in.OldKeys = j2, map[string][]OldKey{"foo.c.solo": {}}
	in.Prober, in.Witnesses = w.prober, w.wit

	if st, _ := Gate(context.Background(), in); st.State != StateApplied {
		t.Fatalf("closed: %+v", st.Failing)
	}
	w.prober.allow["s2"] = true
	in.Prober = w.prober
	if st, _ := Gate(context.Background(), in); st.State == StateApplied || !hasFailure(st, "s2", "foo.c.solo", CheckRefused) {
		t.Fatalf("probe accepted: %+v", st.Failing)
	}
	w.prober.allow["s2"] = false
	w.wit.open[WitnessKey{"s1", "foo.c.solo"}] = true
	in.Prober, in.Witnesses = w.prober, w.wit
	if st, _ := Gate(context.Background(), in); st.State == StateApplied || !hasFailure(st, "s1", "foo.c.solo", CheckWitness) {
		t.Fatalf("witness open: %+v", st.Failing)
	}
}

// TestRunPreviousMustBeInForce (H1): Previous must be the compiled output of the generation in force.
func TestRunPreviousMustBeInForce(t *testing.T) {
	cases := map[string]func(w *world, in *RunInput, l **MemLedger){
		"nil previous": func(_ *world, in *RunInput, _ **MemLedger) { in.Previous = nil },
		"other compiled": func(w *world, in *RunInput, _ **MemLedger) {
			in.Previous = compile(t, set2())
		},
		"previous with nothing in force": func(_ *world, _ *RunInput, l **MemLedger) { *l = NewMemLedger(listset.Record{}) },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			l := NewMemLedgerWith(w.rec1(), InForceDetail{JWT: w.j1})
			in := w.run(l, set2(), "bytes-2")
			mutate(w, &in, &l)
			in.Ledger = l
			in.Signer = withSign(in.Signer, func(listset.Record, *listset.Compiled) (string, error) {
				t.Error("signed with a mismatched previous")
				return "", errors.New("signed")
			})
			if _, err := Run(context.Background(), in); !errors.Is(err, ErrPreviousMismatch) {
				t.Fatalf("err = %v", err)
			}
			if len(w.cluster.pushes) != 0 {
				t.Error("pushed with a mismatched previous")
			}
		})
	}
	w := newWorld(t)
	st, err := Run(context.Background(), w.run(NewMemLedgerWith(w.rec1(), InForceDetail{JWT: w.j1}), set2(), "bytes-2"))
	if err != nil || st.State != StateApplied {
		t.Fatalf("matching previous: %+v %v", st, err)
	}
}

// TestRunBeforeCommitFailureIsPartial (M): a failed hook leaves the Status partial and not in force, and pending.
func TestRunBeforeCommitFailureIsPartial(t *testing.T) {
	w := newWorld(t)
	l := NewMemLedgerWith(w.rec1(), InForceDetail{JWT: w.j1})
	in := w.run(l, set2(), "bytes-2")
	in.BeforeCommit = func(context.Context, Accepted, Status) error { return errors.New("hook failed") }
	st, err := Run(context.Background(), in)
	if err == nil || st.State != StatePartial || st.InForce || !hasFailure(st, "", "", CheckProvision) {
		t.Fatalf("%+v %v", st, err)
	}
	if rec, _ := l.InForce(); rec.Generation != 1 {
		t.Errorf("in force = %d", rec.Generation)
	}
	if pend, ok, _ := l.Pending(); !ok || pend.Generation != 2 {
		t.Errorf("pending = %+v %v", pend, ok)
	}
}

// withSign returns s (a SignerFuncs) with Sign replaced by f.
func withSign(s Signer, f func(listset.Record, *listset.Compiled) (string, error)) Signer {
	sf := s.(SignerFuncs)
	sf.SignFn = f
	return sf
}
