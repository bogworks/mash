//go:build policy

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bogworks/mash/internal/admin"
	"github.com/bogworks/mash/internal/config"
	"github.com/bogworks/mash/internal/policy/engine"
	"github.com/bogworks/mash/internal/policyapply"
	"github.com/bogworks/mash/internal/sap"
	"github.com/bogworks/mash/internal/store"
	"github.com/bogworks/mash/internal/testenv"
	"github.com/nats-io/jwt/v2"
)

// fakeDeleteEngine stands in for the account write of a delete: it calls the removal the way the engine does and
// records what the write was asked, and writes nothing to any server.
type fakeDeleteEngine struct {
	pre        error // returned before the removal runs (the engine's own refusals)
	writeErr   error // returned by the write
	done       bool  // the write finds the removal done and pushes nothing
	calls      []string
	gens       []uint64
	users      []string
	ats        []time.Time
	closed     int
	cancels    [][]string // the keys of each CancelKeys
	cancelErr  error
	cancelGens []uint64
	holds      int
	lockErr    error                                 // returned by LockPolicy
	lock       func(context.Context) (func(), error) // the lock LockPolicy takes, when set
	onWrite    func()                                // called after a write that succeeds
	writes     [][]string                            // the keys of each write of a delete
	putBack    int                                   // the revocations each write puts back
	reading    func()                                // the engine's reads, after which a write asks the caller's check
}

// ask runs the caller's check where the engine runs it, and words its failure as the engine does.
func (f *fakeDeleteEngine) ask(ctx context.Context, check func(context.Context) error) error {
	if f.reading != nil {
		f.reading()
	}
	if err := check(ctx); err != nil {
		return fmt.Errorf("%w (nothing was pushed)", err)
	}
	return nil
}

func (f *fakeDeleteEngine) LockPolicy(ctx context.Context) (func(), error) {
	f.holds++
	if f.lockErr != nil {
		return nil, f.lockErr
	}
	if f.lock != nil {
		return f.lock(ctx)
	}
	return func() {}, nil
}

func (f *fakeDeleteEngine) DeleteEndpoint(ctx context.Context, addr string, gen uint64, run func(context.Context, engine.DeleteWriteFunc) error) (engine.DeleteEndpointResult, error) {
	f.calls, f.gens = append(f.calls, addr), append(f.gens, gen)
	if f.pre != nil {
		return engine.DeleteEndpointResult{}, f.pre
	}
	write := func(ctx context.Context, users []string, at time.Time, check func(context.Context) error) (engine.DeleteEndpointResult, error) {
		if err := f.ask(ctx, check); err != nil {
			return engine.DeleteEndpointResult{}, err
		}
		f.users, f.ats = append(f.users, users...), append(f.ats, at)
		f.writes = append(f.writes, users)
		if f.writeErr != nil {
			return engine.DeleteEndpointResult{}, f.writeErr
		}
		if f.onWrite != nil {
			f.onWrite()
		}
		return engine.DeleteEndpointResult{Proved: 2, Servers: 2, Done: f.done, Generation: int(gen),
			ByApplied: []string{"nats-2"}, ByStored: []string{"nats-10"}, PutBack: f.putBack}, nil
	}
	return engine.DeleteEndpointResult{}, run(ctx, write)
}

func (f *fakeDeleteEngine) CancelKeys(ctx context.Context, addr string, gen uint64, users []string, _ time.Time, check func(context.Context) error) (engine.ReissueWritten, error) {
	if err := f.ask(ctx, check); err != nil {
		return engine.ReissueWritten{}, err
	}
	f.cancels, f.cancelGens = append(f.cancels, users), append(f.cancelGens, gen)
	if f.cancelErr != nil {
		return engine.ReissueWritten{}, f.cancelErr
	}
	return engine.ReissueWritten{Proved: 2, Servers: 2, ByApplied: []string{"nats-1"}, ByStored: []string{"nats-3"}, PutBack: f.putBack}, nil
}

func (f *fakeDeleteEngine) Close() { f.closed++ }

// fakeDelete replaces the engine of a delete; without withKey it removes the operator key newShowEnv put into the
// store. revokeUsers is faked too: under a policy it must not be called.
func fakeDelete(t *testing.T, s *showEnv, withKey bool) (*fakeDeleteEngine, *[]revokeCall) {
	t.Helper()
	if !withKey {
		if err := os.Remove(filepath.Join(s.env["MASH_KEYS_DIR"], "operator.nk")); err != nil {
			t.Fatal(err)
		}
	}
	calls := fakeRevoke(t, nil)
	f := &fakeDeleteEngine{}
	prev := policyDeleteConnect
	policyDeleteConnect = func(context.Context, config.Config) (deleteEngine, error) { return f, nil }
	t.Cleanup(func() { policyDeleteConnect = prev })
	return f, calls
}

func TestDeleteUnderPolicyWithoutOperatorKeyStops(t *testing.T) {
	s := newShowEnv(t, true)
	s.state(3, 0, policyapply.StateApplied)
	s.seed(ad("nokey"))
	fake, calls := fakeDelete(t, s, false)
	creds := s.creds(ad("nokey"))
	before, _ := os.ReadFile(creds)
	recs := s.records()
	out, se, code := s.run("endpoint", "delete", "o.g.nokey", "--yes")
	dir := s.env["MASH_KEYS_DIR"]
	want := strings.Replace(operatorStop, "create needs", "delete needs", 1)
	want = strings.Replace(want, "no operator key in %s", "no operator key in "+dir, 1)
	if len(dir) > 59 { // the path goes on a line of its own when the line would pass 80 columns
		want = strings.Replace(strings.Replace(operatorStop, "create needs", "delete needs", 1), "no operator key in %s", "no operator key in\n  "+dir, 1)
	}
	if code != 1 || out != "" || se != want {
		t.Fatalf("exit %d, stdout %q, stderr:\n%q\nwant:\n%q", code, out, se, want)
	}
	if len(fake.calls) != 0 || len(*calls) != 0 {
		t.Errorf("something was called: engine %v, revoke %v", fake.calls, *calls)
	}
	if after, _ := os.ReadFile(creds); string(after) != string(before) {
		t.Error("the creds file changed")
	}
	if got := s.records(); strings.Join(got, ",") != strings.Join(recs, ",") {
		t.Errorf("records %v, were %v", got, recs)
	}
}

func TestDeleteUnderPolicyDryRunNeedsNoKey(t *testing.T) {
	s := newShowEnv(t, true)
	s.state(3, 0, policyapply.StateApplied)
	s.seed(ad("dry"))
	fake, calls := fakeDelete(t, s, false)
	out, se, code := s.run("endpoint", "delete", "o.g.dry", "--dry-run")
	if code != 0 || !strings.HasPrefix(out, "Would delete endpoint o.g.dry") {
		t.Fatalf("exit %d, stdout %q, stderr %q", code, out, se)
	}
	if len(fake.calls) != 0 || len(*calls) != 0 {
		t.Errorf("something was called: engine %v, revoke %v", fake.calls, *calls)
	}
	if _, ok := s.record(ad("dry")); !ok {
		t.Error("the record was removed")
	}
}

func TestDeleteUnderPolicyRemovesWithOneWrite(t *testing.T) {
	s := newShowEnv(t, true)
	s.state(3, 0, policyapply.StateApplied)
	s.seed(ad("gus"))
	rec, _ := s.record(ad("gus"))
	fake, calls := fakeDelete(t, s, true)
	base := time.Now().Add(time.Hour)
	reads := 0
	prev := retireRevokeNow
	retireRevokeNow = func() time.Time { reads++; return base.Add(time.Duration(reads-1) * time.Hour) }
	t.Cleanup(func() { retireRevokeNow = prev })
	out, se, code := s.run("endpoint", "delete", "o.g.gus", "--yes")
	if code != 0 {
		t.Fatalf("exit %d, stdout %q, stderr %q", code, out, se)
	}
	if !strings.HasPrefix(out, "deleted o.g.gus on 2 of 2 servers; its credential no longer works\n") || strings.Contains(out, "Deleted endpoint") {
		t.Errorf("stdout %q", out)
	}
	if len(fake.calls) != 1 || fake.calls[0] != "o.g.gus" || fake.gens[0] != 3 {
		t.Errorf("engine calls %v at %v", fake.calls, fake.gens)
	}
	if len(fake.users) != 1 || fake.users[0] != rec.User {
		t.Errorf("write users %v, want the record's user key %s", fake.users, rec.User)
	}
	if reads != 1 || len(fake.ats) != 1 || !fake.ats[0].Equal(base) {
		t.Errorf("clock read %d times, write at %v, want the checked time %v", reads, fake.ats, base)
	}
	if len(*calls) != 0 {
		t.Errorf("revokeUsers was called under a policy: %+v", *calls)
	}
	if _, ok := s.record(ad("gus")); ok {
		t.Error("the directory record is still there")
	}
	if st, err := s.adminOf().RetireState(context.Background(), ad("gus")); err != nil || st != "final" {
		t.Errorf("marker %q %v", st, err)
	}
	if fake.closed != 1 {
		t.Errorf("engine closed %d times", fake.closed)
	}
}

func TestDeleteUnderPolicyJSONShapeIsUnchanged(t *testing.T) {
	s := newShowEnv(t, true)
	s.state(3, 0, policyapply.StateApplied)
	s.seed(ad("js"))
	fakeDelete(t, s, true)
	out, se, code := s.run("endpoint", "delete", "o.g.js", "--yes", "--json")
	if code != 0 || strings.TrimSpace(out) != `{"address":"o.g.js","deleted":true,"messages_deleted":0,"dry_run":false}` {
		t.Fatalf("exit %d, stdout %q, stderr %q", code, out, se)
	}
}

// A refused or failed write leaves the endpoint as it was, the credential working, and the rerun finishes it.
func TestDeleteUnderPolicyRefusals(t *testing.T) {
	cases := []struct {
		name  string
		setup func(f *fakeDeleteEngine)
		want  string // stderr, after rawErr
	}{
		{"pending", func(f *fakeDeleteEngine) { f.pre = &engine.CreatePendingError{Generation: 4} },
			"not applied: o.g.ref: generation 4 is pending, not on every server;\n  nothing was changed\nhint: mashctl policy apply --finish\n"},
		{"moved", func(f *fakeDeleteEngine) { f.pre = &engine.CreateMovedError{Expected: 3, Now: 4} },
			"not applied: generation 4 was applied by another run; nothing was changed\nhint: mashctl endpoint delete o.g.ref --yes\n"},
		{"size", func(f *fakeDeleteEngine) { f.writeErr = policyapply.ErrValueTooLarge },
			"not applied: o.g.ref: the policy record would be too large to store;\n  nothing was changed\nhint: mashctl policy show\n"},
		{"no file kept", func(f *fakeDeleteEngine) { f.pre = policyapply.ErrNoReceivedInForce },
			"not applied: o.g.ref: the policy file in force is not kept; nothing was changed\nhint: apply the policy file again: mashctl policy apply FILE\n"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rawErr(t)
			s := newShowEnv(t, true)
			s.state(3, 0, policyapply.StateApplied)
			s.seed(ad("ref"))
			fake, calls := fakeDelete(t, s, true)
			c.setup(fake)
			creds := s.creds(ad("ref"))
			recs := s.records()
			out, se, code := s.run("endpoint", "delete", "o.g.ref", "--yes")
			if code != 1 || out != "" || se != c.want {
				t.Fatalf("exit %d, stdout %q, stderr:\n%q\nwant:\n%q", code, out, se, c.want)
			}
			if len(*calls) != 0 {
				t.Errorf("revokeUsers was called: %+v", *calls)
			}
			if _, err := os.Lstat(creds); err != nil {
				t.Errorf("the creds file is gone: %v", err)
			}
			if got := s.records(); strings.Join(got, ",") != strings.Join(recs, ",") {
				t.Errorf("records %v, were %v", got, recs)
			}
			if st, _ := s.adminOf().RetireState(context.Background(), ad("ref")); st == "pending" {
				t.Error("the retirement marker is left pending")
			}
			if fake.closed != 1 {
				t.Errorf("engine closed %d times", fake.closed)
			}
			// the rerun, with the cause gone, finishes it
			fake.pre, fake.writeErr = nil, nil
			out, se, code = s.run("endpoint", "delete", "o.g.ref", "--yes")
			if code != 0 || !strings.HasPrefix(out, "deleted o.g.ref on 2 of 2 servers") {
				t.Fatalf("rerun: exit %d, stdout %q, stderr %q", code, out, se)
			}
		})
	}
}

func TestDeleteUnderPolicyPartialWrite(t *testing.T) {
	rawErr(t)
	s := newShowEnv(t, true)
	s.state(3, 0, policyapply.StateApplied)
	s.seed(ad("part"))
	fake, calls := fakeDelete(t, s, true)
	fake.writeErr = &policyapply.PartialWriteError{
		Took:    []string{"n1"},
		NotTook: map[string]string{"n2": "timed out", "n3": "refused"},
		URLs:    map[string]string{"n1": "tls://a:1", "n2": "tls://b:2"},
	}
	recs := s.records()
	out, se, code := s.run("endpoint", "delete", "o.g.part", "--yes")
	want := "error: o.g.part: deleted on 1 of 3 servers; its credential may still work on\n" +
		"  tls://b:2, n3\n" +
		"  tls://a:1  deleted\n" +
		"  tls://b:2  write failed: timed out\n" +
		"  n3  write failed: refused\n" +
		"hint: when n2, n3 answer, finish it: mashctl endpoint delete o.g.part --yes\n"
	if code != 1 || out != "" {
		t.Fatalf("exit %d, stdout %q", code, out)
	}
	if got := strings.Join(strings.Fields(se), " "); got != strings.Join(strings.Fields(want), " ") {
		t.Errorf("stderr:\n%q\nwant:\n%q", se, want)
	}
	if !strings.Contains(se, "\n  tls://a:1  deleted\n  tls://b:2  write failed: timed out\n  n3  write failed: refused\nhint: when n2, n3 answer, finish it: mashctl endpoint delete o.g.part --yes\n") {
		t.Errorf("the rows or the hint are not as written:\n%s", se)
	}
	if !strings.HasPrefix(se, "error: o.g.part: deleted on 1 of 3 servers; its credential may still work on") {
		t.Errorf("headline: %q", se)
	}
	if len(*calls) != 0 {
		t.Errorf("revokeUsers was called: %+v", *calls)
	}
	if got := s.records(); strings.Join(got, ",") != strings.Join(recs, ",") {
		t.Errorf("records %v, were %v", got, recs)
	}
	if _, err := os.Lstat(s.creds(ad("part"))); err != nil {
		t.Errorf("the creds file is gone: %v", err)
	}
}

// REQ-011: a delete whose record no server applied names the likely cause and the repair, and removes nothing.
func TestDeleteUnderPolicyRejectedByEveryServer(t *testing.T) {
	rawErr(t)
	s := newShowEnv(t, true)
	s.state(3, 0, policyapply.StateApplied)
	s.seed(ad("rej"))
	fake, _ := fakeDelete(t, s, true)
	fake.writeErr = &policyapply.PartialWriteError{KeptPrevious: true,
		NotTook: map[string]string{"n1": "applies another record (jti ABCDEFGH)"},
		URLs:    map[string]string{"n1": "tls://a:1"}}
	recs := s.records()
	out, se, code := s.run("endpoint", "delete", "o.g.rej", "--yes")
	if code != 1 || out != "" {
		t.Fatalf("exit %d, stdout %q, stderr %q", code, out, se)
	}
	for _, want := range []string{
		"error: " + rejectedHead + "\n",
		"  o.g.rej: not deleted\n  the record before this write is still in force\n",
		"  tls://a:1  still applies the record before this write\n",
		"do not restart a server before the repair",
		"operator.nk\n  with the operator key\nhint: mashctl endpoint delete o.g.rej --yes\n",
	} {
		if !strings.Contains(se, want) {
			t.Errorf("stderr lacks %q:\n%s", want, se)
		}
	}
	if got := s.records(); strings.Join(got, ",") != strings.Join(recs, ",") {
		t.Errorf("records %v, were %v", got, recs)
	}
}

func TestDeleteWithPolicySwitchOnAndBucketUnsetIsRefused(t *testing.T) {
	s := newShowEnv(t, true)
	s.state(3, 0, policyapply.StateApplied)
	s.seed(ad("nob"))
	fake, calls := fakeDelete(t, s, true)
	delete(s.env, policyapply.PolicyBucketEnv)
	out, se, code := s.run("endpoint", "delete", "o.g.nob", "--yes")
	if code != 1 || out != "" || se != "error: policy is on but MASH_POLICY_BUCKET is not set; nothing was changed\n" {
		t.Fatalf("exit %d, stdout %q, stderr %q", code, out, se)
	}
	if len(fake.calls) != 0 || len(*calls) != 0 {
		t.Errorf("something was called: engine %v, revoke %v", fake.calls, *calls)
	}
	if _, ok := s.record(ad("nob")); !ok {
		t.Error("the record was removed")
	}
}

// The removal ran under a policy but pushed nothing (its key was already gone): no server count and no write claimed.
func TestPolicyDeleteRunWithoutAWrite(t *testing.T) {
	out, runErr, err := policyDeleteRun(context.Background(), &fakeDeleteEngine{}, ad("gone"), 3, "", "mashctl endpoint delete o.g.gone",
		func(retirePush) error { return nil })
	if err != nil || runErr != nil {
		t.Fatalf("err %v, runErr %v", err, runErr)
	}
	if out == nil || out.wrote {
		t.Fatalf("out %+v, want the policy path with no write", out)
	}
	if got := policyDeletedLine("o.g.gone", out); got != "deleted o.g.gone; its credential no longer works" {
		t.Errorf("line %q", got)
	}
	if got := policyDeletedLine("o.g.gus", &policyDeleted{servers: 2, wrote: true}); got != "deleted o.g.gus on 2 of 2 servers; its credential no longer works" {
		t.Errorf("line %q", got)
	}
	long := "acme.research.a-very-long-endpoint-name-indeed"
	got := policyDeletedLine(long, &policyDeleted{servers: 2, wrote: true})
	if !strings.Contains(got, "\n") {
		t.Errorf("the line is not folded at 80 columns: %q", got)
	}
	for _, l := range strings.Split(got, "\n") {
		if len(l) > 80 {
			t.Errorf("line over 80 columns: %q", l)
		}
	}
}

// A write that found the removal done pushed nothing: no write is claimed.
func TestPolicyDeleteRunWithADoneWrite(t *testing.T) {
	out, runErr, err := policyDeleteRun(context.Background(), &fakeDeleteEngine{done: true}, ad("gone"), 3, "", "mashctl endpoint delete o.g.gone",
		func(push retirePush) error {
			return push(context.Background(), []string{"UUSER"}, time.Now(), func(context.Context) error { return nil })
		})
	if err != nil || runErr != nil {
		t.Fatalf("err %v, runErr %v", err, runErr)
	}
	if out == nil || out.wrote {
		t.Fatalf("out %+v, want the policy path with no write", out)
	}
}

// A record that is not as mash left it stops the delete with the differences and the way to look.
func TestPolicyDeleteRecordError(t *testing.T) {
	differs := []string{"acme.dev.a: its scoped key is missing"}
	rerr := policyDeleteError(ad("ref"), &engine.CreateRecordError{Differs: differs}, 0, "", "mashctl endpoint delete o.g.ref")
	rawErr(t)
	var out, errb strings.Builder
	if code := epReport(&out, &errb, rerr, false); code != 1 {
		t.Fatalf("exit %d", code)
	}
	for _, want := range []string{"not applied: o.g.ref", "nothing was changed", differs[0], "mashctl policy show", "mashctl endpoint delete o.g.ref --yes"} {
		if !strings.Contains(errb.String(), want) {
			t.Errorf("no %q in:\n%s", want, errb.String())
		}
	}
}

// The hint of a moved generation or a generic failure reruns without asking again.
func TestPolicyDeleteHintsCarryYes(t *testing.T) {
	again := "mashctl endpoint delete o.g.ref"
	for _, err := range []error{&engine.CreateMovedError{Expected: 3, Now: 4}, os.ErrDeadlineExceeded} {
		var b strings.Builder
		rerr := policyDeleteError(ad("ref"), err, 0, "", again)
		rawErr(t)
		epReport(&b, &b, rerr, false)
		if !strings.Contains(b.String(), "hint: "+again+" --yes") {
			t.Errorf("%v: hint lacks --yes:\n%s", err, b.String())
		}
	}
}

// With the first apply pending no generation is in force: delete writes nothing and says to finish the apply.
func TestDeleteRefusedWhileFirstApplyIsPending(t *testing.T) {
	rawErr(t)
	s := newShowEnv(t, true)
	s.state(0, 1, policyapply.StatePartial)
	s.seed(ad("early"))
	fake, calls := fakeDelete(t, s, true)
	out, se, code := s.run("endpoint", "delete", "o.g.early", "--yes")
	want := "not applied: o.g.early: generation 1 is pending, not on every server;\n  nothing was changed\nhint: mashctl policy apply --finish\n"
	if code != 1 || out != "" || se != want {
		t.Fatalf("exit %d, stdout %q, stderr:\n%q\nwant:\n%q", code, out, se, want)
	}
	if len(fake.calls) != 0 || len(*calls) != 0 {
		t.Errorf("something was called: engine %v, revoke %v", fake.calls, *calls)
	}
	if _, ok := s.record(ad("early")); !ok {
		t.Error("the record was removed")
	}
}

// The earlier keys of a deleted endpoint are cancelled under a policy by the engine, in the generation in force: never
// with the ordinary revocation, and with nothing deleted again.
func TestDeleteAgainUnderPolicyCancelsThroughTheEngine(t *testing.T) {
	s := deletedWithALostKey(t)
	s.state(1, 0, policyapply.StateApplied)
	fake, calls := fakeDelete(t, s, true)
	fakeRevocations(t, onOneServerOnly) // fakeDelete's revoke sets another
	so, se, code := s.run("endpoint", "delete", "o.g.a", "--detail")
	if code != 0 || !strings.HasPrefix(so, "Cancelled the key of o.g.a again") {
		t.Fatalf("exit %d, stdout %q, stderr %q", code, so, se)
	}
	if flat := strings.Join(strings.Fields(so), " "); !strings.Contains(flat, "proved by applied record: nats-1") || !strings.Contains(flat, "proved by stored record: nats-3") {
		t.Errorf("--detail does not name the servers: %q", so)
	}
	if len(fake.cancels) != 1 || len(fake.cancels[0]) != 1 || !slices.Equal(fake.cancelGens, []uint64{1}) || len(fake.calls) != 0 || len(*calls) != 0 {
		t.Errorf("cancels %v in %v, deletes %v, ordinary revocations %v", fake.cancels, fake.cancelGens, fake.calls, *calls)
	}
	if fake.holds != 1 || fake.closed != 1 {
		t.Errorf("%d locks, closed %d times", fake.holds, fake.closed)
	}
	if _, ok := s.record(ad("a")); ok {
		t.Error("a directory record is back")
	}
}

// A pending generation stops the cancellation of a deleted endpoint's key: nothing is written.
func TestDeleteAgainWithAPendingGenerationWritesNothing(t *testing.T) {
	rawErr(t)
	for name, inForce := range map[string]uint64{"one in force": 1, "none in force": 0} {
		t.Run(name, func(t *testing.T) {
			asked := int(inForce) // with one in force the engine refuses; with none it is not asked
			s := deletedWithALostKey(t)
			s.state(inForce, 2, policyapply.StatePartial)
			fake, calls := fakeDelete(t, s, true)
			fakeRevocations(t, onOneServerOnly) // fakeDelete's revoke sets another
			fake.cancelErr = &engine.CreatePendingError{Generation: 2}
			so, se, code := s.run("endpoint", "delete", "o.g.a")
			flat := strings.Join(strings.Fields(se), " ")
			if code != 1 || so != "" || !strings.Contains(flat, "generation 2 is pending") || !strings.Contains(flat, "nothing was changed") || strings.Contains(flat, "not deleted") {
				t.Fatalf("exit %d, stdout %q, stderr %q", code, so, se)
			}
			if len(fake.cancels) != asked || len(*calls) != 0 || len(fake.calls) != 0 {
				t.Errorf("engine cancellations %v, want %d; ordinary revocations %v, deletes %v", fake.cancels, asked, *calls, fake.calls)
			}
		})
	}
}

// A failed cancellation of an earlier key says what happened to that key, never that the endpoint was not deleted.
func TestDeleteAgainCancelErrors(t *testing.T) {
	rawErr(t)
	for _, c := range []struct {
		name string
		err  error
		want string
	}{
		{"some servers", &policyapply.PartialWriteError{Took: []string{"n1"}, NotTook: map[string]string{"n2": "no answer"}},
			"the key of o.g.a is not cancelled yet: 1 of 2 servers did not confirm it"},
		{"rejected", &policyapply.PartialWriteError{KeptPrevious: true, NotTook: map[string]string{"n1": "applies another record"}},
			"the key of o.g.a was not cancelled; nothing was changed"},
		{"ledger", &engine.LedgerUpdateError{Err: errors.New("x")},
			"the key of o.g.a was cancelled on every server but the policy record was not updated; the next change under the policy updates it"},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := deletedWithALostKey(t)
			s.state(1, 0, policyapply.StateApplied)
			fake, _ := fakeDelete(t, s, true)
			fakeRevocations(t, onOneServerOnly) // fakeDelete's revoke sets another
			fake.cancelErr = c.err
			so, se, code := s.run("endpoint", "delete", "o.g.a")
			flat := strings.Join(strings.Fields(se), " ")
			if code != 1 || so != "" || !strings.Contains(flat, c.want) || strings.Contains(flat, "not deleted") ||
				strings.Contains(flat, "mashctl endpoint delete o.g.a --yes") == (c.name == "ledger") { // with every server done a rerun finds nothing
				t.Fatalf("exit %d, stdout %q, stderr %q", code, so, se)
			}
			for _, l := range strings.Split(se, "\n") {
				if len(l) > 80 && strings.TrimSpace(l) != filepath.Join(s.env["MASH_KEYS_DIR"], "operator.nk") { // a path is not broken
					t.Errorf("%d columns: %q", len(l), l)
				}
			}
		})
	}
}

// Generation 2 is pending under the lock, as after an apply that stops halfway between the confirmation and the lock (the
// first read reports generation 1): neither key is revoked.
func TestDeleteUnderPolicyReadsAgainBeforeCancellingAKey(t *testing.T) {
	rawErr(t)
	s := newShowEnv(t, true)
	s.state(1, 2, policyapply.StatePartial)
	s.seed(ad("a"))
	s.writeConfig(`{"system_creds":"/x/sys.creds"}`)
	prev := retireEarlierKeys
	t.Cleanup(func() { retireEarlierKeys = prev })
	retireEarlierKeys = func(context.Context, *admin.Admin, sap.Address, *store.Retired) (map[string]time.Time, []error, error) {
		return map[string]time.Time{"UEARLIER": time.Now()}, nil, nil
	}
	fake, calls := fakeDelete(t, s, true)
	fake.pre = &engine.CreatePendingError{Generation: 2} // the engine's read under the lock
	fakeRevocations(t, onOneServerOnly)
	out, se, code := s.run("endpoint", "delete", "o.g.a", "--yes")
	want := "not applied: o.g.a: generation 2 is pending, not on every server;\n  nothing was changed\nhint: mashctl policy apply --finish\n"
	if code != 1 || out != "" || !strings.HasSuffix(se, want) {
		t.Fatalf("exit %d, stdout %q, stderr:\n%q\nwant:\n%q", code, out, se, want)
	}
	if len(fake.writes) != 0 || len(fake.cancels) != 0 || len(*calls) != 0 {
		t.Errorf("something was written: writes %v, cancels %v, revoke %v", fake.writes, fake.cancels, *calls)
	}
	if _, ok := s.record(ad("a")); !ok {
		t.Error("the record was removed")
	}
}

// deleteWithAnEarlierKey is an endpoint under the policy with a key it had before, which a server accepts again.
func deleteWithAnEarlierKey(t *testing.T) (s *showEnv, fake *fakeDeleteEngine, current, earlier string) {
	t.Helper()
	s = newShowEnv(t, true)
	s.state(3, 0, policyapply.StateApplied)
	_, current = createUnderPolicy(t, s, "ek")
	earlier, _, _ = epKey(t, t.TempDir(), "earlier")
	list := retireEarlierKeys
	retireEarlierKeys = func(context.Context, *admin.Admin, sap.Address, *store.Retired) (map[string]time.Time, []error, error) {
		return map[string]time.Time{current: {}, earlier: {}}, nil, nil
	}
	t.Cleanup(func() { retireEarlierKeys = list })
	fakeRevocations(t, lostOnly(earlier))
	fake, calls := fakeDelete(t, s, true)
	t.Cleanup(func() {
		if len(*calls) != 0 || len(fake.cancels) != 0 {
			t.Errorf("a write besides the delete's: ordinary %+v, cancellations %v", *calls, fake.cancels)
		}
	})
	return s, fake, current, earlier
}

// The earlier keys go into the delete's one push, and the issue record marks them revoked after it (#3029).
func TestDeleteUnderPolicyRevokesEarlierKeysInItsOnePush(t *testing.T) {
	s, fake, current, earlier := deleteWithAnEarlierKey(t)
	a := ad("ek")
	if err := s.adminOf().RecordIssuedChecked(context.Background(), store.Issued{PublicKey: earlier, Address: a.Flat(), Owner: testenv.Owner,
		Kind: store.IssuedEndpoint, Tags: []string{}, Purpose: store.PurposeIssue}); err != nil {
		t.Fatal(err)
	}
	out, se, code := s.run("endpoint", "delete", a.String(), "--yes")
	if code != 0 || !strings.Contains(out, "Cancelled an earlier key of "+a.String()+" again") || strings.Contains(out, "Put back") {
		t.Fatalf("exit %d, stdout %q, stderr %q", code, out, se)
	}
	if len(fake.writes) != 1 || !slices.Equal(fake.writes[0], []string{current, earlier}) {
		t.Errorf("writes %v, want one of %s and %s", fake.writes, current, earlier)
	}
	recs, _, err := s.adminOf().Issued(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	marked := false
	for _, r := range recs {
		marked = marked || r.PublicKey == earlier && r.RevokedAt != ""
	}
	if !marked {
		t.Errorf("the earlier key is not marked revoked: %+v", recs)
	}
}

// An earlier key that the issue record gives to another endpoint after the delete listed it is left out of the push.
func TestDeleteUnderPolicyLeavesAKeyGivenAwayAlone(t *testing.T) {
	s, fake, current, _ := deleteWithAnEarlierKey(t)
	list, reads := retireEarlierKeys, 0
	retireEarlierKeys = func(ctx context.Context, a *admin.Admin, addr sap.Address, m *store.Retired) (map[string]time.Time, []error, error) {
		if reads++; reads > 1 { // under the name's lock
			return map[string]time.Time{current: {}}, nil, nil
		}
		return list(ctx, a, addr, m)
	}
	out, se, code := s.run("endpoint", "delete", ad("ek").String(), "--yes")
	if code != 0 || strings.Contains(out, "again") || reads != 2 || len(fake.writes) != 1 || !slices.Equal(fake.writes[0], []string{current}) {
		t.Fatalf("exit %d, %d reads, writes %v, want one of %s; stdout %q, stderr %q", code, reads, fake.writes, current, out, se)
	}
}

// The count of cancelled keys and of revocations put back are in the text and the JSON.
func TestDeleteUnderPolicySaysWhatItPutBack(t *testing.T) {
	for n, line := range map[int]string{1: "Put back 1 lost revocation of another key.", 2: "Put back 2 lost revocations of other keys."} {
		for _, asJSON := range []bool{false, true} {
			s, fake, _, _ := deleteWithAnEarlierKey(t)
			fake.putBack = n
			args := []string{"endpoint", "delete", ad("ek").String(), "--yes"}
			if asJSON {
				args = append(args, "--json")
			}
			out, se, code := s.run(args...)
			want := []string{line + "\n"}
			if asJSON {
				want = []string{`"cancelled_again":1`, fmt.Sprintf(`"revocations_put_back":%d`, n)}
			}
			for _, w := range want {
				if code != 0 || !strings.Contains(out, w) {
					t.Errorf("exit %d, no %q in %q (stderr %q)", code, w, out, se)
				}
			}
		}
	}
}

// A refused or partial push speaks for every key it carried.
func TestDeleteUnderPolicyFailureWithAnEarlierKey(t *testing.T) {
	rawErr(t)
	a := ad("ek")
	for _, tc := range []struct {
		name string
		err  *policyapply.PartialWriteError
		want []string
	}{
		{"rejected", &policyapply.PartialWriteError{KeptPrevious: true, NotTook: map[string]string{"n1": "applies another record"}},
			[]string{a.String() + ": not deleted\n  " + recordKept + "\n"}},
		{"partial", &policyapply.PartialWriteError{Took: []string{"n1"}, NotTook: map[string]string{"n2": "no answer"}},
			[]string{"error: " + a.String() + ": its key and an earlier one may still work on 1 of 2 servers n1 deleted"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, fake, _, _ := deleteWithAnEarlierKey(t)
			fake.writeErr = tc.err
			_, se, code := s.run("endpoint", "delete", a.String(), "--yes")
			text := se
			if tc.name == "partial" {
				text = strings.Join(strings.Fields(se), " ")
			}
			for _, w := range tc.want {
				if code != 1 || !strings.Contains(text, w) || strings.Contains(se, "earlier key was cancelled") {
					t.Errorf("exit %d, want %q in:\n%s", code, w, se)
				}
			}
			// In JSON the lines are parts of the one error string, which holds no newline.
			so, _, code := s.run("endpoint", "delete", a.String(), "--yes", "--json")
			var got struct{ Error string }
			if err := json.Unmarshal([]byte(so), &got); err != nil || code != 1 || got.Error == "" || strings.Contains(got.Error, "\n") {
				t.Errorf("exit %d, %v, a newline or nothing in %q", code, err, got.Error)
			}
			for _, l := range strings.Split(se, "\n") {
				if len(l) > 80 && !strings.HasSuffix(l, "operator.nk") { // a path is not broken
					t.Errorf("%d columns: %q", len(l), l)
				}
			}
		})
	}
}

// A partial write of a long address is folded as text, and one line in JSON.
func TestPartialWriteHeadlineIsOneLineInJSON(t *testing.T) {
	addr := ad("a-rather-long-instance-name-for-an-endpoint")
	pe := &policyapply.PartialWriteError{Took: []string{"n1"}, NotTook: map[string]string{"n2": "no answer"}}
	for name, err := range map[string]error{
		"delete":  policyDeleteError(addr, pe, 1, "operator.nk", "again"),
		"reissue": policyReissueError(addr, pe, 0, 1, "operator.nk", "again"),
	} {
		var out, errb bytes.Buffer
		epReport(&out, &errb, err, true)
		var got struct{ Error string }
		if e := json.Unmarshal(out.Bytes(), &got); e != nil || got.Error == "" || strings.Contains(got.Error, "\n") {
			t.Errorf("%s: %v, a newline or nothing in %q", name, e, got.Error)
		}
		epReport(&out, &errb, err, false)
		for _, l := range strings.Split(errb.String(), "\n") {
			if len(l) > 80 {
				t.Errorf("%s: %d columns: %q", name, len(l), l)
			}
		}
	}
}

// The cancellation for a deleted endpoint says what it put back.
func TestDeleteAgainUnderPolicySaysWhatItPutBack(t *testing.T) {
	s := deletedWithALostKey(t)
	s.state(1, 0, policyapply.StateApplied)
	fake, _ := fakeDelete(t, s, true)
	fakeRevocations(t, onOneServerOnly) // fakeDelete's revoke sets another
	fake.putBack = 2
	so, se, code := s.run("endpoint", "delete", "o.g.a")
	if code != 0 || !strings.Contains(so, "Put back 2 lost revocations of other keys.\n") {
		t.Fatalf("exit %d, stdout %q, stderr %q", code, so, se)
	}
}

// An endpoint in force whose scoped key is lost: the stop names the file to restore and the command to run again.
func TestPolicyDeleteErrorNamesTheKeyStore(t *testing.T) {
	rerr := policyDeleteError(ad("ref"), &engine.CreateKeyError{Sender: "o.g.ref", Missing: true}, 0, "operator.nk", "mashctl endpoint delete o.g.ref")
	rawErr(t)
	var out, errb strings.Builder
	if code := epReport(&out, &errb, rerr, false); code != 1 {
		t.Fatalf("exit %d", code)
	}
	for _, want := range []string{"not applied: o.g.ref: its scoped key is not in the key store;\n  nothing was changed\n",
		"\n  endpoints/o.g.ref.nk\n", "\n  mashctl endpoint delete o.g.ref --yes"} {
		if !strings.Contains(errb.String(), want) {
			t.Errorf("no %q in:\n%s", want, errb.String())
		}
	}
}

// A delete of an address that only the policy record names says so and names the create that finishes it.
func TestDeleteUnderPolicyOfAHalfCreatedEndpoint(t *testing.T) {
	name := strings.Fields(showEndpoints)[0]
	said := func(s *showEnv) string {
		t.Helper()
		out, se, code := s.run("endpoint", "delete", name, "--yes")
		if code != 1 || out != "" {
			t.Fatalf("exit %d, stdout %q, stderr %q", code, out, se)
		}
		got := strings.Join(strings.Fields(se), " ")
		for _, w := range []string{"the policy record names it", "hint: mashctl endpoint create " + name} {
			if !strings.Contains(got, w) {
				t.Errorf("%q not in %q", w, got)
			}
		}
		return got
	}
	key := func(s *showEnv) string {
		t.Helper()
		kp, err := s.keys().EndpointKey(name, true)
		if err != nil {
			t.Fatal(err)
		}
		defer kp.Wipe()
		pub, err := kp.PublicKey()
		if err != nil {
			t.Fatal(err)
		}
		return pub
	}

	s := newShowEnv(t, true)
	s.state(3, 0, policyapply.StateApplied)
	if got := said(s); !strings.Contains(got, "from your backup") {
		t.Errorf("no key: %q", got)
	}
	key(s) // not the one the record names
	if got := said(s); !strings.Contains(got, "from your backup") {
		t.Errorf("another key: %q", got)
	}

	s = newShowEnv(t, true)
	pub := key(s)
	s.inForceEdit = func(ac *jwt.AccountClaims) {
		sc := jwt.NewUserScope()
		sc.Key, sc.Role = pub, name
		ac.SigningKeys.AddScopedSigner(sc)
	}
	s.state(3, 0, policyapply.StateApplied)
	if got := said(s); strings.Contains(got, "backup") {
		t.Errorf("the recorded key: %q", got)
	}
}
