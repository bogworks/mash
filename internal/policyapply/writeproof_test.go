package policyapply

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/nats-io/jwt/v2"
	"github.com/nats-io/nkeys"

	"github.com/bogworks/mash/internal/apply"
)

// A run with no trust is refused before anything is pushed.
func TestRunRefusesZeroTrust(t *testing.T) {
	w := newWorld(t)
	l := NewMemLedgerWith(w.rec1(), InForceDetail{JWT: w.j1})
	in := w.run(l, set2(), "bytes-2")
	in.Trust = apply.Trust{}
	_, err := Run(context.Background(), in)
	if !errors.Is(err, ErrNoTrust) || len(w.cluster.pushes) != 0 {
		t.Fatalf("err = %v, pushes = %d", err, len(w.cluster.pushes))
	}
}

// A record signed by a key the trust does not list is never pushed and no generation is pending.
func TestRunChecksTheRecordBeforePush(t *testing.T) {
	w := newWorld(t)
	l := NewMemLedgerWith(w.rec1(), InForceDetail{JWT: w.j1})
	in := w.run(l, set2(), "bytes-2")
	other, _ := nkeys.CreateAccount()
	otherPub, _ := other.PublicKey()
	tr, err := apply.NewTrust(otherPub, "")
	if err != nil {
		t.Fatal(err)
	}
	in.Trust = tr
	_, err = Run(context.Background(), in)
	if err == nil || !strings.Contains(err.Error(), "local check") {
		t.Fatalf("err = %v", err)
	}
	if len(w.cluster.pushes) != 0 {
		t.Fatalf("pushes = %d", len(w.cluster.pushes))
	}
	if _, has, _ := l.Pending(); has {
		t.Fatal("a pending record was set")
	}
}

type baseSigner struct {
	SignerFuncs
	from, now       string
	nowErr          error
	lost, lostAgain *lostKeys // before the first push, and before the target is pushed again
	againErr        error
}

func (b baseSigner) SignedFrom() string                         { return b.from }
func (b baseSigner) AppliedNow(context.Context) (string, error) { return b.now, b.nowErr }
func (b baseSigner) ReadBeforePush(context.Context, string) (string, string, error) {
	return b.now, b.lost.next(), b.nowErr
}
func (b baseSigner) LostRevocation(context.Context, string) (string, error) {
	return b.lostAgain.next(), b.againErr
}

func TestRunComparesTheBaseBeforePush(t *testing.T) {
	const a, b = "AAAAAAAA1111", "BBBBBBBB2222"
	run := func(from, now string, nowErr error) (*world, *MemLedger, error) {
		w := newWorld(t)
		l := NewMemLedgerWith(w.rec1(), InForceDetail{JWT: w.j1})
		in := w.run(l, set2(), "bytes-2")
		in.Signer = baseSigner{SignerFuncs: in.Signer.(SignerFuncs), from: from, now: now, nowErr: nowErr}
		_, err := Run(context.Background(), in)
		return w, l, err
	}
	w, l, err := run(a, b, nil)
	if err == nil || !strings.Contains(err.Error(), "AAAAAAAA") || !strings.Contains(err.Error(), "BBBBBBBB") ||
		strings.Contains(err.Error(), "1111") || strings.Contains(err.Error(), "2222") || strings.Contains(err.Error(), "eyJ") {
		t.Fatalf("err = %v", err)
	}
	if len(w.cluster.pushes) != 0 {
		t.Fatal("pushed")
	}
	if _, has, _ := l.Pending(); has {
		t.Fatal("pending set")
	}
	w, _, err = run(a, "", errors.New("servers disagree"))
	if err == nil || !strings.Contains(err.Error(), "disagree") || len(w.cluster.pushes) != 0 {
		t.Fatalf("err = %v pushes = %d", err, len(w.cluster.pushes))
	}
	if _, _, err = run(a, a, nil); err != nil {
		t.Fatal(err)
	}
}

// A server that reports another record after the push makes the run partial with a proof failure that names it.
func TestRunProvesTheWrite(t *testing.T) {
	w := newWorld(t)
	l := NewMemLedgerWith(w.rec1(), InForceDetail{JWT: w.j1})
	in := w.run(l, set2(), "bytes-2")
	// s2 applies another record (the test records of one account share a jti unless their names differ)
	ac, err := jwt.DecodeAccountClaims(w.j1)
	if err != nil {
		t.Fatal(err)
	}
	ac.Name = "another"
	other, err := ac.Encode(w.k.acct)
	if err != nil {
		t.Fatal(err)
	}
	w.cluster.appliedAs = map[string]string{w.servers[1]: other}
	st, err := Run(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	if st.State != StatePartial || st.InForce {
		t.Fatalf("%+v", st)
	}
	var named bool
	for _, f := range st.Failing {
		if f.Check == CheckProof && f.Server == w.servers[1] {
			named = true
		}
		if strings.Contains(f.Detail, "eyJ") {
			t.Fatalf("a token in %q", f.Detail)
		}
	}
	if !named {
		t.Fatalf("failing = %+v", st.Failing)
	}
	if st.Proof == nil || len(st.Proof.ByApplied) != 1 || st.Proof.ByApplied[0] != w.servers[0] || len(st.Proof.ByStored) != 0 {
		t.Fatalf("proof = %+v", st.Proof)
	}
	if _, has, _ := l.Pending(); !has {
		t.Fatal("the generation is not pending")
	}
	if rec, _ := l.InForce(); rec.Generation != 1 {
		t.Fatalf("generation in force = %d", rec.Generation)
	}
}

func TestRunAppliedWhenEveryServerMatches(t *testing.T) {
	w := newWorld(t)
	l := NewMemLedgerWith(w.rec1(), InForceDetail{JWT: w.j1})
	st, err := Run(context.Background(), w.run(l, set2(), "bytes-2"))
	if err != nil || st.State != StateApplied || !st.InForce {
		t.Fatalf("%+v %v", st, err)
	}
	if _, has, _ := l.Pending(); has {
		t.Fatal("still pending")
	}
	if st.Proof == nil || len(st.Proof.ByApplied) != 2 || len(st.Proof.ByStored) != 0 {
		t.Fatalf("proof = %+v", st.Proof)
	}
}

// A server that has not loaded the account is proved by the stored record, and the status says so.
func TestRunProofNamesTheRecordPerServer(t *testing.T) {
	w := newWorld(t)
	l := NewMemLedgerWith(w.rec1(), InForceDetail{JWT: w.j1})
	w.cluster.notLoaded = map[string]bool{w.servers[1]: true}
	st, err := Run(context.Background(), w.run(l, set2(), "bytes-2"))
	if err != nil || st.State != StateApplied {
		t.Fatalf("%+v %v", st, err)
	}
	if st.Proof == nil || len(st.Proof.ByApplied) != 1 || st.Proof.ByApplied[0] != w.servers[0] ||
		len(st.Proof.ByStored) != 1 || st.Proof.ByStored[0] != w.servers[1] {
		t.Fatalf("proof = %+v", st.Proof)
	}
}

func TestStatusProofJSON(t *testing.T) {
	b, err := json.Marshal(Status{Proof: &Proof{ByApplied: []string{"b", "a"}}})
	if err != nil || !strings.Contains(string(b), `"proof":{"by_applied":["a","b"],"by_stored":[]}`) {
		t.Fatalf("%s %v", b, err)
	}
	b, err = json.Marshal(Status{})
	if err != nil || strings.Contains(string(b), "proof") {
		t.Fatalf("%s %v", b, err)
	}
}

type mixedSigner struct {
	SignerFuncs
	mixed bool
}

func (m mixedSigner) Mixed() bool { return m.mixed }

// While the servers hold the in-force and the pending generation's records, only finishing the pending generation
// writes: a new generation is refused before any push, the pending one proceeds.
func TestRunMixedBaseOnlyFinishesPending(t *testing.T) {
	w := newWorld(t)
	l := NewMemLedgerWith(w.rec1(), InForceDetail{JWT: w.j1})
	in := w.run(l, set2(), "bytes-2")
	in.Signer = mixedSigner{SignerFuncs: in.Signer.(SignerFuncs), mixed: true}
	_, err := Run(context.Background(), in)
	if err == nil || !strings.Contains(err.Error(), "different generations") || !strings.Contains(err.Error(), "pending") || len(w.cluster.pushes) != 0 {
		t.Fatalf("err = %v pushes = %d", err, len(w.cluster.pushes))
	}
	if _, has, _ := l.Pending(); has {
		t.Fatal("pending set")
	}

	// Leave generation 2 pending by an interrupted run, then finish it under a mixed base.
	w = newWorld(t)
	l = NewMemLedgerWith(w.rec1(), InForceDetail{JWT: w.j1})
	first := w.run(l, set2(), "bytes-2")
	first.BeforeWrite = func(_ context.Context, what string) error {
		if what == FenceCommit {
			return errors.New("interrupted")
		}
		return nil
	}
	if _, err := Run(context.Background(), first); err == nil {
		t.Fatal("first attempt succeeded")
	}
	if _, has, _ := l.Pending(); !has {
		t.Fatal("not pending")
	}
	pushes := len(w.cluster.pushes)
	second := w.run(l, set2(), "bytes-2")
	second.Signer = mixedSigner{SignerFuncs: second.Signer.(SignerFuncs), mixed: true}
	_, err = Run(context.Background(), second)
	if err != nil && strings.Contains(err.Error(), "different generations") {
		t.Fatalf("the pending generation was refused: %v", err)
	}
	if len(w.cluster.pushes) <= pushes {
		t.Fatal("the pending generation was not pushed")
	}
}

// A record that differs from the committed one in more than revocations has no generation, as show says of it.
func TestRejectedNamesNoGenerationForAnotherRecord(t *testing.T) {
	w := newWorld(t)
	ac, err := jwt.DecodeAccountClaims(w.j1)
	if err != nil {
		t.Fatal(err)
	}
	ac.Name = "another"
	other, err := ac.Encode(w.k.acct)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range w.servers {
		w.cluster.set(s, other)
	}
	w.cluster.reject = map[string]bool{w.servers[0]: true, w.servers[1]: true}
	in := w.run(NewMemLedgerWith(w.rec1(), InForceDetail{JWT: w.j1}), set2(), "bytes-2")
	in.Signer = baseSigner{SignerFuncs: in.Signer.(SignerFuncs), from: other, now: other}
	st, err := Run(context.Background(), in)
	if err != nil || st.Rejected == nil {
		t.Fatalf("%v, %+v", err, st)
	}
	if g := st.Rejected.KeptGeneration; g != nil {
		t.Errorf("kept generation = %d, want none", *g)
	}
}

// REQ-011: Rejected needs one proof that no server applied the push and every loaded one applies the record it was
// built from, after every server answered the push with OK.
func TestRunSaysWhenNoServerAppliedThePush(t *testing.T) {
	for _, c := range []struct {
		name  string
		setup func(w *world, s1, s2, other string)
		want  bool
	}{
		{"all keep it", func(w *world, s1, s2, _ string) { w.cluster.reject = map[string]bool{s1: true, s2: true} }, true},
		{"one has not loaded the account", func(w *world, s1, s2, _ string) {
			w.cluster.reject = map[string]bool{s1: true, s2: true}
			w.cluster.notLoaded = map[string]bool{s2: true}
		}, true},
		// A responder nobody knows holds a stored record: what it applies is not known.
		{"one has not loaded the account, and an unknown server answers", func(w *world, s1, s2, _ string) {
			w.cluster.reject = map[string]bool{s1: true, s2: true}
			w.cluster.notLoaded = map[string]bool{s2: true}
			w.cluster.stored = map[string]string{s1: w.j1, s2: w.j1, "unknown": w.j1}
		}, false},
		{"one took it", func(w *world, _, s2, _ string) { w.cluster.reject = map[string]bool{s2: true} }, false},
		{"an unlisted server says OK", func(w *world, s1, s2, _ string) {
			w.cluster.reject = map[string]bool{s1: true, s2: true}
			w.cluster.extraAck = "unlisted"
		}, false},
		{"an unlisted server refuses", func(w *world, s1, s2, _ string) {
			w.cluster.reject = map[string]bool{s1: true, s2: true}
			w.cluster.extraAck, w.cluster.extraCode = "unlisted", 500
		}, false},
		// The gate saw the old record on both; s2 applies the pushed one by the time of the proof.
		{"one applies it late", func(w *world, s1, s2, _ string) {
			w.cluster.reject = map[string]bool{s1: true, s2: true}
			w.cluster.onApplied = func(n int) {
				if n == 1 { // the first read after the gate is the proof's
					w.cluster.set(s2, w.cluster.pushes[0])
				}
			}
		}, false},
		// s2 took the push, answers no more, and another server, with the old record, stands in its place.
		{"one that took it is replaced", func(w *world, s1, s2, _ string) {
			w.cluster.reject = map[string]bool{s1: true, "s3": true}
			w.cluster.afterPush = func() {
				w.cluster.afterPush = nil
				w.cluster.replace(s2, "s3", w.j1)
			}
		}, false},
		// A pending generation: the base is its record, and AppliedNow answers it while another server holds the
		// one in force.
		{"the servers hold two records", func(w *world, s1, s2, other string) {
			w.cluster.reject = map[string]bool{s1: true, s2: true}
			w.cluster.appliedAs = map[string]string{s2: other}
		}, false},
		{"one refuses the push", func(w *world, s1, s2, _ string) {
			w.cluster.reject = map[string]bool{s1: true}
			w.cluster.failPush[s2] = true
		}, false},
		{"one never answers the push", func(w *world, s1, s2, _ string) {
			w.cluster.reject = map[string]bool{s1: true}
			w.cluster.dropN[s2] = 10
		}, false},
	} {
		w := newWorld(t)
		l := NewMemLedgerWith(w.rec1(), InForceDetail{JWT: w.j1})
		in := w.run(l, set2(), "bytes-2")
		in.Signer = baseSigner{SignerFuncs: in.Signer.(SignerFuncs), from: w.j1, now: w.j1}
		ac, err := jwt.DecodeAccountClaims(w.j1)
		if err != nil {
			t.Fatal(err)
		}
		ac.Name = "another"
		other, err := ac.Encode(w.k.acct)
		if err != nil {
			t.Fatal(err)
		}
		c.setup(w, w.servers[0], w.servers[1], other)
		st, err := Run(context.Background(), in)
		if err != nil || st.State != StatePartial {
			t.Fatalf("%s: %v, %+v", c.name, err, st)
		}
		if got := st.Rejected != nil; got != c.want {
			t.Errorf("%s: rejected = %+v", c.name, st.Rejected)
		}
		if c.want && st.Rejected != nil && (!st.Rejected.KeptPrevious || len(st.Rejected.NotTook)+len(st.Rejected.Took) != len(w.servers)) {
			t.Errorf("%s: rejected = %+v", c.name, st.Rejected)
		}
		if c.want && st.Rejected != nil && (st.Rejected.KeptGeneration == nil || *st.Rejected.KeptGeneration != 1) {
			t.Errorf("%s: kept generation = %v, want 1", c.name, st.Rejected.KeptGeneration)
		}
	}
}

// REQ-011: the generation is committed only when every server that took the push is proved, those there no more included.
func TestRunProvesEveryServerThatTookThePush(t *testing.T) {
	for _, c := range []struct {
		name      string
		setup     func(w *world, s1, s2 string)
		notProved string // "" when the generation is applied
	}{
		{"none left", func(*world, string, string) {}, ""},
		// The gate has passed (its server set is the first after the push) when another server, which holds the
		// target, takes the place of s2.
		{"one is replaced after the gate", func(w *world, _, s2 string) {
			w.cluster.onServers = func(n int) {
				if n == 2 {
					w.cluster.replace(s2, "s3", w.cluster.pushes[0])
				}
			}
		}, "s2"},
		{"an unlisted one answered and is gone", func(w *world, _, _ string) { w.cluster.extraAck = "s3" }, "s3"},
		{"an unlisted one refused and is gone", func(w *world, _, _ string) {
			w.cluster.extraAck, w.cluster.extraCode = "s3", 500
		}, "s3"},
		{"an unlisted one is there and holds the target", func(w *world, _, _ string) {
			w.cluster.extraAck = "s3"
			w.cluster.onServers = func(n int) {
				if n == 2 {
					w.cluster.names = append(w.cluster.names, "s3")
					w.cluster.set("s3", w.cluster.pushes[0])
				}
			}
		}, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := newWorld(t)
			l := NewMemLedgerWith(w.rec1(), InForceDetail{JWT: w.j1})
			c.setup(w, w.servers[0], w.servers[1])
			st, err := Run(context.Background(), w.run(l, set2(), "bytes-2"))
			if err != nil {
				t.Fatal(err)
			}
			rec, _ := l.InForce()
			_, pending, _ := l.Pending()
			if c.notProved == "" {
				if st.State != StateApplied || rec.Generation != 2 || pending {
					t.Fatalf("%+v, generation %d in force, pending %v", st, rec.Generation, pending)
				}
				return
			}
			if st.State != StatePartial || st.InForce || rec.Generation != 1 || !pending {
				t.Fatalf("%+v, generation %d in force, pending %v", st, rec.Generation, pending)
			}
			if len(st.Failing) != 1 || !hasFailure(st, c.notProved, "", CheckProof) {
				t.Errorf("failing = %+v, want the proof of %s", st.Failing, c.notProved)
			}
		})
	}
}

// Fewer servers than the operator lists answer when the proof is made: the generation is not committed.
func TestRunProofNeedsTheWholeServerSet(t *testing.T) {
	w := newWorld(t)
	l := NewMemLedgerWith(w.rec1(), InForceDetail{JWT: w.j1})
	w.cluster.onServers = func(n int) {
		if n == 2 {
			w.cluster.names = w.cluster.names[:1]
		}
	}
	st, err := Run(context.Background(), w.run(l, set2(), "bytes-2"))
	if err != nil || st.State != StatePartial || !hasFailure(st, "", "", CheckProof) {
		t.Fatalf("%v, %+v", err, st)
	}
	if rec, _ := l.InForce(); rec.Generation != 1 {
		t.Fatalf("generation %d in force", rec.Generation)
	}
}

// A push to an incomplete set, and an OK from a server outside the set, leave servers a later proof may not ask.
func TestAPushWithAnUnknownReach(t *testing.T) {
	w := newWorld(t)
	in := GateInput{Cluster: w.cluster, Inventory: len(w.servers)}
	var whole pushLog
	pushed(context.Background(), in, w.j1, &whole)
	in.Inventory++
	var short pushLog
	pushed(context.Background(), in, w.j1, &short)
	if whole.unmatched || !short.unmatched {
		t.Errorf("unmatched: complete set %v, incomplete set %v", whole.unmatched, short.unmatched)
	}
	set := apply.ServerSet{Names: []string{"a"}, Servers: []apply.ServerRef{{ID: "a", Name: "a"}}}
	ok := []apply.ServerAck{{Server: "a", ID: "a", Code: 200}}
	if !allOK(set, ok) || allOK(set, append(ok, apply.ServerAck{Server: "unlisted", ID: "unlisted", Code: 200})) {
		t.Error("allOK must hold for the listed servers alone, and not with an unlisted one answering")
	}
}

// A stored copy that gained a revocation since the record was signed stops the push of an apply, and its second push of
// the target: the push would lose that revocation (#2903).
func TestRunPushesNothingThatLosesARevocation(t *testing.T) {
	run := func(s baseSigner, drop int) (Status, *world, *MemLedger, error) {
		w := newWorld(t)
		w.cluster.dropN[w.servers[1]] = drop
		l := NewMemLedgerWith(w.rec1(), InForceDetail{JWT: w.j1})
		in := w.run(l, set2(), "bytes-2")
		s.SignerFuncs, s.from, s.now = in.Signer.(SignerFuncs), "A", "A"
		in.Signer = s
		st, err := Run(context.Background(), in)
		return st, w, l, err
	}
	_, w, l, err := run(baseSigner{lost: &lostKeys{keys: []string{"UKEY"}}}, 0)
	var le *LostRevocationError
	if _, has, _ := l.Pending(); !errors.As(err, &le) || le.Key != "UKEY" || len(w.cluster.pushes) != 0 || has {
		t.Errorf("first push: err %v, %d pushes, pending %v", err, len(w.cluster.pushes), has)
	}
	for name, c := range map[string]struct {
		s      baseSigner
		pushes int
		want   string // in the failure of the push; "": applied
	}{
		"nothing lost": {baseSigner{lostAgain: &lostKeys{}}, 2, ""},
		"lost":         {baseSigner{lostAgain: &lostKeys{keys: []string{"UKEY"}}}, 1, "UKEY"},
		"not read":     {baseSigner{againErr: errors.New("s2 is silent")}, 1, "s2 is silent"},
	} {
		st, w, _, err := run(c.s, 1)
		if err != nil || len(w.cluster.pushes) != c.pushes || (st.State == StateApplied) != (c.want == "") {
			t.Errorf("%s: err %v, %d pushes, %+v", name, err, len(w.cluster.pushes), st)
		}
		if c.want != "" && !slices.ContainsFunc(st.Failing, func(f Failure) bool {
			return f.Check == CheckPush && strings.Contains(f.Detail, c.want)
		}) {
			t.Errorf("%s: failing = %+v", name, st.Failing)
		}
	}
}

// Servers are told apart by ID: one that has the name of a listed server, and another ID, is not that server.
func TestUnlistedServersAreToldApartByID(t *testing.T) {
	set := apply.ServerSet{Names: []string{"a", "b"}, Servers: []apply.ServerRef{{ID: "A", Name: "a"}, {ID: "B", Name: "b"}}}
	acks := []apply.ServerAck{{Server: "a", ID: "A", Code: 200}, {Server: "b", ID: "B", Code: 200}}
	if un := unlistedAcks(set, acks); len(un) != 0 || !allOK(set, acks) {
		t.Errorf("listed servers only: %+v", un)
	}
	twin := apply.ServerRef{ID: "A2", Name: "a"}
	acks = append(acks, apply.ServerAck{Server: "a", ID: "A2", Code: 200})
	un := unlistedAcks(set, acks)
	if !slices.Equal(un, []apply.ServerRef{twin}) || allOK(set, acks) {
		t.Fatalf("a second server named a: %+v", un)
	}
	if got := toProve(set.Servers, set.Servers, un); !slices.Contains(got, twin) {
		t.Errorf("it is not proved: %+v", got)
	}
	// An answer without an ID can be any server's: it is not the listed server of its name, and is never proved.
	noID := apply.ServerRef{Name: "a"}
	un = unlistedAcks(set, []apply.ServerAck{{Server: "a", Code: 200}})
	if !slices.Equal(un, []apply.ServerRef{noID}) || !slices.Contains(toProve(set.Servers, set.Servers, un), noID) {
		t.Errorf("an answer without an ID: %+v", un)
	}
}
