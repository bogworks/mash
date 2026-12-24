package policyapply

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/nats-io/jwt/v2"
	"github.com/nats-io/nkeys"

	"github.com/bogworks/mash/internal/apply"
	"github.com/bogworks/mash/internal/listset"
	"github.com/bogworks/mash/internal/store"
)

type ownRecord struct {
	recs   []store.Issued
	absent bool // the bucket does not exist
	err    error
}

func (f ownRecord) Issued(context.Context) ([]store.Issued, bool, error) {
	if f.absent {
		return nil, false, nil
	}
	return f.recs, true, f.err
}

// revocationWorld is generation 1 committed with a revocation of mash's key and one of another tenant's key, each
// dated 1000, and apply deps whose signer builds on held, the revocations of the record the servers hold.
type revocationWorld struct {
	w             *world
	l             *MemLedger
	mine, theirs  string
	since         string // a key of mash's in the issue record, not revoked at the commit
	issued        *ownRecord
	held          map[string]int64
	committedJWT  string
	deps          ApplyDeps
	pushesAtStart int
}

func newRevocationWorld(t *testing.T) *revocationWorld {
	t.Helper()
	w := newWorld(t)
	r := &revocationWorld{w: w, mine: freshUserPub(t), theirs: freshUserPub(t), since: freshUserPub(t)}
	r.committedJWT = w.k.buildAt(t, w.c1, map[string]int64{r.mine: 1000, r.theirs: 1000})
	set := set1()
	r.l = NewMemLedgerWith(w.rec1(), InForceDetail{JWT: r.committedJWT, ListSet: &set})
	r.issued = &ownRecord{recs: []store.Issued{
		{PublicKey: r.mine, RevokedAt: "1970-01-01T00:16:40Z"}, {PublicKey: r.since},
	}}
	r.held = map[string]int64{r.mine: 1000, r.theirs: 1000}
	in := w.run(r.l, set2(), "bytes-2")
	in.Signer = SignerFuncs{SignFn: func(_ listset.Record, c *listset.Compiled) (string, error) {
		return w.k.buildAt(t, c, r.held), nil
	}}
	r.deps = ApplyDeps{
		Ledger: r.l, Cluster: w.cluster, Prober: w.prober, Witnesses: w.wit, Signer: in.Signer,
		Account: w.k.acctPub, Trust: w.k.trust(t), Signers: w.k.signers, Now: fixedNow, Issued: r.issued,
	}
	return r
}

// serve puts the record with the held revocations on every server.
func (r *revocationWorld) serve() {
	tok := r.w.k.buildAt(r.w.t, r.w.c1, r.held)
	for _, s := range r.w.servers {
		r.w.cluster.set(s, tok)
	}
	r.pushesAtStart = len(r.w.cluster.pushes)
}

// wantRefused checks that err refuses the write naming key, and that nothing was pushed.
func (r *revocationWorld) wantRefused(err error, key string) {
	r.w.t.Helper()
	if !errors.Is(err, ErrSignedMismatch) || !strings.Contains(err.Error(), key) {
		r.w.t.Fatalf("err = %v, want ErrSignedMismatch naming %s", err, key)
	}
	if len(r.w.cluster.pushes) != r.pushesAtStart {
		r.w.t.Error("pushed")
	}
}

// pushedKeeps checks that no record pushed by the run revokes the other tenant's key.
func (r *revocationWorld) pushedKeeps() {
	r.w.t.Helper()
	if len(r.w.cluster.pushes) == r.pushesAtStart {
		r.w.t.Fatal("nothing was pushed")
	}
	for _, p := range r.w.cluster.pushes[r.pushesAtStart:] {
		c, err := jwt.DecodeAccountClaims(p)
		if err != nil {
			r.w.t.Fatal(err)
		}
		if _, has := c.Revocations[r.theirs]; has {
			r.w.t.Error("the other tenant's revocation was put back")
		}
		if c.Revocations[r.mine] != 1000 {
			r.w.t.Error("mash's revocation was not kept")
		}
	}
}

// mash is one tenant of the NATS account: another tenant removing its own revocation, on every server, does not stop an
// apply, and the apply does not put it back. mash's own revocations must still be there.
func TestApplyChecksOnlyItsOwnRevocations(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(r *revocationWorld)
		lost func(r *revocationWorld) string // the key the refusal names; nil when the apply goes through
	}{
		{name: "another tenant removes its own", edit: func(r *revocationWorld) { delete(r.held, r.theirs) }},
		{name: "mash's of a post-quantum key, listed by its ID, is there", edit: func(r *revocationWorld) {
			kp, err := nkeys.CreatePairWithAlg(nkeys.PrefixByteUser, nkeys.AlgMLDSA44)
			if err != nil {
				r.w.t.Fatal(err)
			}
			pub, err := kp.PublicKey()
			if err != nil {
				r.w.t.Fatal(err)
			}
			r.issued.recs = append(r.issued.recs, store.Issued{PublicKey: pub, RevokedAt: "1970-01-01T00:16:40Z"})
			r.held[apply.RevocationKey(pub)] = 1000
			delete(r.held, r.theirs) // as pushedKeeps wants it
		}},
		{name: "mash's is gone", edit: func(r *revocationWorld) { delete(r.held, r.mine) },
			lost: func(r *revocationWorld) string { return r.mine }},
		{name: "mash's is dated earlier", edit: func(r *revocationWorld) { r.held[r.mine] = 999 },
			lost: func(r *revocationWorld) string { return r.mine }},
		{name: "mash's made since the commit is gone",
			edit: func(r *revocationWorld) { r.issued.recs[1].RevokedAt = "1970-01-01T00:33:20Z" },
			lost: func(r *revocationWorld) string { return r.since }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRevocationWorld(t)
			tc.edit(r)
			r.serve()
			st, err := Apply(context.Background(), applyReq(), r.deps)
			if tc.lost != nil {
				r.wantRefused(err, tc.lost(r))
				return
			}
			if err != nil || st.State != StateApplied {
				t.Fatalf("state %q, err = %v", st.State, err)
			}
			r.pushedKeeps()
		})
	}
}

// An issue record that cannot be read refuses the apply: mash cannot tell which revocations are its own.
func TestApplyWantsTheIssueRecord(t *testing.T) {
	r := newRevocationWorld(t)
	r.serve()
	r.issued.err = errors.New("no answer")
	_, err := Apply(context.Background(), applyReq(), r.deps)
	if err == nil || !strings.Contains(err.Error(), "read the issue record") || len(r.w.cluster.pushes) != r.pushesAtStart {
		t.Fatalf("err = %v", err)
	}
}

// An issue record that does not exist refuses the apply too: it would name no revocation as mash's.
func TestApplyRefusesAnAbsentIssueRecord(t *testing.T) {
	r := newRevocationWorld(t)
	delete(r.held, r.mine)
	r.serve()
	r.issued.absent = true
	_, err := Apply(context.Background(), applyReq(), r.deps)
	if err == nil || !strings.Contains(err.Error(), "does not exist") || len(r.w.cluster.pushes) != r.pushesAtStart {
		t.Fatalf("err = %v", err)
	}
}

// A revocation of mash's that one server holds and the target lacks refuses the apply: an interrupted revocation, on
// one server and not yet noted in the issue record. The fake signer builds on held whatever the servers hold, so the
// run reaches its own check of their records. The signer mashctl uses refuses servers that differ before that, whoever's
// revocation they differ by (policyserve, TestRunRefusesServersThatDifferByAnotherTenantsRevocation).
func TestApplyServerHoldsARevocationOfMashs(t *testing.T) {
	r := newRevocationWorld(t)
	delete(r.held, r.theirs)
	r.serve()
	r.w.cluster.set("s1", r.w.k.buildAt(t, r.w.c1, map[string]int64{r.mine: 1000, r.since: 1000}))
	_, err := Apply(context.Background(), applyReq(), r.deps)
	r.wantRefused(err, r.since)
}

// The proof of an unchanged apply reads the issue record also when every server holds exactly the committed JWT.
func TestUnchangedExactMatchWantsTheIssueRecord(t *testing.T) {
	for name, tc := range map[string]struct {
		edit func(r *ownRecord)
		want string
	}{
		"cannot be read": {func(r *ownRecord) { r.err = errors.New("no answer") }, "no answer"},
		"does not exist": {func(r *ownRecord) { r.absent = true }, "does not exist"},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRevocationWorld(t)
			for _, s := range r.w.servers {
				r.w.cluster.set(s, r.committedJWT)
			}
			req := ApplyRequest{ListSet: set1(), Received: []byte("bytes-1")}
			if st, err := Apply(context.Background(), req, r.deps); err != nil || st.State != StateUnchanged {
				t.Fatalf("with the record: state %q, err = %v", st.State, err)
			}
			tc.edit(r.issued)
			st, err := Apply(context.Background(), req, r.deps)
			if err == nil || st.State == StateUnchanged || !strings.Contains(err.Error(), "read the issue record") || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("state %q, err = %v", st.State, err)
			}
		})
	}
}

// apply --finish judges the revocations of the pending attempt by the same rule.
func TestFinishChecksOnlyItsOwnRevocations(t *testing.T) {
	for name, mine := range map[string]bool{"theirs": false, "mash's": true} {
		t.Run(name, func(t *testing.T) {
			r := newRevocationWorld(t)
			rec2, _, err := listset.Accept(r.w.rec1(), set2(), []byte("bytes-2"))
			if err != nil {
				t.Fatal(err)
			}
			pend := map[string]int64{r.mine: 1000, r.theirs: 1000}
			if mine {
				pend[r.since] = 1000
			}
			if err := r.l.SetPendingDetail(rec2, r.w.k.buildAt(t, r.w.c2, pend), set2(), []byte("bytes-2")); err != nil {
				t.Fatal(err)
			}
			delete(r.held, r.theirs)
			r.serve()
			st, err := Finish(context.Background(), FinishRequest{}, r.deps)
			if mine {
				r.wantRefused(err, r.since)
				return
			}
			if err != nil || st.State != StateApplied {
				t.Fatalf("state %q, err = %v", st.State, err)
			}
			r.pushedKeeps()
		})
	}
}

// Applying the policy in force again proves a server that lacks only another tenant's revocation, and not one that
// lacks mash's.
func TestUnchangedReproofChecksOnlyItsOwnRevocations(t *testing.T) {
	for name, mine := range map[string]bool{"theirs": false, "mash's": true} {
		t.Run(name, func(t *testing.T) {
			r := newRevocationWorld(t)
			if mine {
				delete(r.held, r.mine)
			} else {
				delete(r.held, r.theirs)
			}
			r.serve()
			st, err := Apply(context.Background(), ApplyRequest{ListSet: set1(), Received: []byte("bytes-1")}, r.deps)
			if mine {
				if err == nil || st.State != StatePartial {
					t.Fatalf("state %q, err = %v", st.State, err)
				}
			} else if err != nil || st.State != StateUnchanged {
				t.Fatalf("state %q, err = %v", st.State, err)
			}
			if len(r.w.cluster.pushes) != r.pushesAtStart {
				t.Error("pushed")
			}
		})
	}
}

// The size counts the revocations of the record the servers hold, from which the write is built, not those of the
// committed one: another tenant may have removed some since, or added some. Where that record cannot be read, the
// committed one counts.
func TestSizeCountsTheRevocationsTheServersHold(t *testing.T) {
	const more = 200
	for _, tc := range []struct {
		name            string
		committed, held int // other tenants' revocations
		nowErr          error
		stale           bool // the read for the count is older than the one the record is signed from
		refused         bool
	}{
		{name: "removed since the commit", committed: more},
		{name: "added since the commit", held: more, refused: true},
		{name: "added between the count and the signing", held: more, stale: true, refused: true},
		{name: "the servers do not agree", committed: more, nowErr: errors.New("the servers disagree"), refused: true},
	} {
		for _, how := range []string{"apply", "dry run", "run"} {
			t.Run(tc.name+" "+how, func(t *testing.T) {
				r := newRevocationWorld(t)
				revs := func(n int) map[string]int64 {
					out := map[string]int64{r.mine: 1000}
					for range n {
						out[freshUserPub(t)] = 1000
					}
					return out
				}
				set := set1()
				r.l = NewMemLedgerWith(r.w.rec1(), InForceDetail{JWT: r.w.k.buildAt(t, r.w.c1, revs(tc.committed)), ListSet: &set})
				r.held = revs(tc.held)
				r.serve()
				few, err := listset.MeasureEndpoints(r.w.c2, 1, 0)
				if err != nil {
					t.Fatal(err)
				}
				many, err := listset.MeasureEndpoints(r.w.c2, 1+more, 0)
				if err != nil {
					t.Fatal(err)
				}
				limits := []listset.ServerLimits{{Server: "tight", MaxAccountJWT: (few.AccountBytes + many.AccountBytes) / 2}}
				tok := r.w.cluster.jwts["s1"]
				if tc.stale {
					if how == "dry run" {
						t.Skip("a dry run signs nothing")
					}
					tok = r.w.k.buildAt(t, r.w.c1, revs(0))
				}
				signer := baseSigner{SignerFuncs: r.deps.Signer.(SignerFuncs), from: tok, now: tok, nowErr: tc.nowErr}
				var st Status
				want := StateApplied
				if how == "run" {
					in := r.w.run(r.l, set2(), "bytes-2")
					in.Issued, in.Signer, in.ServerLimits = r.issued, signer, limits
					st, err = Run(context.Background(), in)
				} else {
					r.deps.Ledger, r.deps.Signer, r.deps.ServerLimits = r.l, signer, limits
					req := applyReq()
					if how == "dry run" {
						req.DryRun, want = true, StateDryRun
					}
					st, err = Apply(context.Background(), req, r.deps)
				}
				if tc.refused {
					if st.State != StateRefused || len(st.Refusals) == 0 || st.Refusals[0].Stage != listset.StageSize || len(r.w.cluster.pushes) != 0 {
						t.Fatalf("want a size refusal, got %+v (err %v)", st, err)
					}
					return
				}
				if err != nil || st.State != want {
					t.Fatalf("state %q, refusals %+v, err = %v", st.State, st.Refusals, err)
				}
			})
		}
	}
}
