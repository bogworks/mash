package policyapply

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/bogworks/mash/internal/apply"
	"github.com/bogworks/mash/internal/listset"
)

// ErrExpectGeneration is matched by the *ExpectGenerationError Apply returns when the request expects a generation in
// force and another one is. Nothing is pushed.
var ErrExpectGeneration = errors.New("the generation in force is not the one expected")

// ExpectGenerationError is the error behind ErrExpectGeneration.
type ExpectGenerationError struct {
	// Expected is the generation the request said it expects in force.
	Expected uint64
	// InForce is the generation in force, 0 when nothing is.
	InForce uint64
}

func (e *ExpectGenerationError) Error() string {
	return fmt.Sprintf("expected generation %d in force, but generation %d is: nothing was applied", e.Expected, e.InForce)
}

// Is reports whether target is ErrExpectGeneration.
func (e *ExpectGenerationError) Is(target error) bool { return target == ErrExpectGeneration }

// ErrGenerationMoved is matched by the *GenerationMovedError Apply returns when the generation in force changed
// between the read and the lock. Nothing is pushed.
var ErrGenerationMoved = errors.New("the generation in force moved during the run")

// GenerationMovedError is the error behind ErrGenerationMoved.
type GenerationMovedError struct {
	// InForce is the generation that is in force now.
	InForce uint64
	// Rewritten is true when the generation is the same and its list set is not: an endpoint create changed it.
	Rewritten bool
}

func (e *GenerationMovedError) Error() string {
	if e.Rewritten {
		return fmt.Sprintf("generation %d changed during this run: nothing was applied", e.InForce)
	}
	return fmt.Sprintf("generation %d was applied by another run: nothing was applied", e.InForce)
}

// Is reports whether target is ErrGenerationMoved.
func (e *GenerationMovedError) Is(target error) bool { return target == ErrGenerationMoved }

// ErrPending is matched by the error Apply returns, beside the Status, when the generation was pushed to some servers
// and not proved on all: it is pending, not in force, and applying the same list set again finishes it forward.
var ErrPending = errors.New("the generation is pending: not every server was proved to hold it")

// Refusals is the error Apply returns, beside a refused Status, when the list set is refused (validate, check, size,
// unchanged). Nothing was pushed. Use errors.As.
type Refusals struct {
	// List is every refusal, as the Status carries them.
	List []listset.Refusal
}

func (e *Refusals) Error() string {
	if len(e.List) == 0 {
		return "the list set was refused"
	}
	r := e.List[0]
	s := fmt.Sprintf("the list set was refused (%s): %s", r.Stage, r.Reason)
	if len(e.List) > 1 {
		s += fmt.Sprintf(" (and %d more)", len(e.List)-1)
	}
	return s
}

// ErrNoInForceListSet is returned by Apply when a generation is in force but the ledger holds no list set for it, so
// the previous Compiled cannot be built. That is a ledger written before list sets were stored; Apply never guesses.
var ErrNoInForceListSet = errors.New("the ledger holds no list set for the generation in force")

// ApplyRequest is one submission as its caller has decoded it.
type ApplyRequest struct {
	// ListSet is the decoded document.
	ListSet listset.ListSet
	// Received is the exact bytes of the document ListSet was decoded from (never empty).
	Received []byte
	// ExpectGeneration, when set, is the generation the caller expects in force (0 for none): any other is refused
	// with ErrExpectGeneration before anything is pushed. The list set carries no generation: the next one is the
	// generation in force plus one, and ListSet.Base is set from the ledger.
	ExpectGeneration *uint64
	// ExpectPending, when set, is the pending record the caller built for: Run refuses with ErrPendingChanged, under
	// the ledger lease and before anything is signed or pushed, unless the ledger then holds exactly that pending
	// record (none refuses too). See RunInput.ExpectPending.
	ExpectPending *listset.Record
	// DryRun computes and reports the plan (OnPlan) and stops: no lock, no push, no witnesses. The Status is
	// StateDryRun.
	DryRun bool
	// OnPlan, if set, gets the plan of the generation in force against ListSet before the lock and the push.
	OnPlan func(listset.Plan)
}

// ApplyDeps is what Apply needs besides the request. Every field but Provisioner and Now
// is required.
type ApplyDeps struct {
	// Ledger holds the record in force. To apply on top of a generation it must be a DetailLedger, so the previous
	// Compiled and the JWT in force (whose revocations are kept) can be read.
	Ledger Ledger
	// Cluster pushes and reads the account JWT on the servers.
	Cluster Cluster
	// Prober probes the servers for the gate.
	Prober Prober
	// Witnesses are the connections the gate observes through (not needed with OpenWitnesses).
	Witnesses Witnesses
	// Signer signs the target.
	Signer Signer
	// Trust is RunInput.Trust. Required.
	Trust apply.Trust
	// Account is the account's public key.
	Account string
	// Inventory is the number of senders' credentials expected (see RunInput.Inventory).
	Inventory int
	// Signers are the expected scoped signing keys of the target (sender -> public key, one per endpoint) and,
	// because the endpoints do not change between generations unless the signer set does, also PreviousSigners. A
	// caller whose signer set changed with this generation must call Run itself.
	Signers map[string]string
	// KeptSigners are the scoped signing keys of other owners (role -> public key) that the account JWT keeps
	// beside Signers (RunInput.KeptSigners). Without them a multi-owner account is never read as the target.
	KeptSigners map[string]string
	// ForeignSigners are another tool's scoped signing keys (public key -> ScopeKey) that the account JWT carries
	// unchanged (RunInput.ForeignSigners).
	ForeignSigners map[string]string
	// PlainSigners are mash's own plain signing keys that stay in the account JWT (RunInput.PlainSigners).
	PlainSigners []string
	// RequiredPlainSigners must be present and unscoped in the account JWT (Candidate.RequiredPlain).
	RequiredPlainSigners []string
	// ServerLimits are the servers' limits, for the plan and for Run's size check; nil means the defaults.
	ServerLimits []listset.ServerLimits
	// OpenWitnesses, if set, opens the witnesses for the run, after the plan is made and before the lock; it replaces
	// Witnesses. prev is nil when nothing is in force. The caller closes what it opened.
	OpenWitnesses func(ctx context.Context, prev, target *listset.Compiled, exp Expect) (Witnesses, error)
	// Provisioner, if set, provisions new addresses inside the run (RunOrdered); if nil, Run is used.
	Provisioner Provisioner
	// BeforeWrite is RunInput.BeforeWrite.
	BeforeWrite func(ctx context.Context, what string) error
	// Now is the clock for the Status; nil means time.Now.
	Now func() time.Time
	// LockAccount is RunInput.LockAccount.
	LockAccount func() error
	// Issued is RunInput.Issued; the proof of an unchanged apply reads it too.
	Issued IssuedKeys
}

// Apply is Run for a caller that has a document: it takes what the document states and reads the rest from the ledger.
//
// The next generation is the generation in force plus one: the document carries none. In order:
//
//  1. req.ExpectGeneration, when set, must be the generation in force (*ExpectGenerationError, ErrExpectGeneration).
//  2. ListSet.Base is set to the generation in force. Previous is the compiled list set of the generation in force,
//     read from the ledger (DetailLedger.InForceListSet; none when nothing is in force; ErrNoInForceListSet when
//     something is and the ledger holds no list set). The record and the list set are read as a pair: the list set
//     must compile to the record's Signed digest. If it does not, the record is read once more: the error is a
//     *GenerationMovedError when the generation in force moved since the first read (the pair is never read again
//     and rebased onto the new generation, ADR 0232), and otherwise wraps ErrPreviousMismatch (#2296).
//  3. The plan (listset.DryRun) is made and given to req.OnPlan. A refused plan returns a refused Status and a
//     *Refusals. With req.DryRun, Apply stops here with StateDryRun.
//  4. Witnesses are opened (deps.OpenWitnesses) and Run, or RunOrdered with deps.Provisioner, is called.
//
// If the generation in force changes between the read and Run's lock, nothing is pushed and the error is a
// *GenerationMovedError (ErrGenerationMoved). A list set Run refuses (validate, check or sizes) comes back as the refused
// Status and a *Refusals. A list set with the content in force is not a refusal (REQ-011): it uses no generation,
// and pushes nothing; the Status is StateUnchanged (StateDryRun with DryRun) and the in-force generation is proved again on every
// server (see proveInForce). The one thing it writes is the file with its list set, when the file's bytes are new (see keepReceived). A generation that was pushed and not applied comes back as its Status (partial) and an
// error matching ErrPending.
func Apply(ctx context.Context, req ApplyRequest, deps ApplyDeps) (Status, error) {
	var (
		prev        *listset.Compiled
		prevLS      *listset.ListSet
		revocations int
	)
	// The record and the list set are two reads, and they must be one generation: the list set must be the one the
	// record describes (its Signed digest). They are not read again on a mismatch: a read that lands on a later
	// generation would rebase the submission onto it, and a generation that moves after the first read is refused
	// (ADR 0232). On a mismatch the record is read once more, only to say which it was.
	cur, err := deps.Ledger.InForce()
	if err != nil {
		return Status{}, err
	}
	if req.ExpectGeneration != nil && *req.ExpectGeneration != cur.Generation {
		return Status{}, &ExpectGenerationError{Expected: *req.ExpectGeneration, InForce: cur.Generation}
	}
	if cur.Generation > 0 {
		dl, ok := deps.Ledger.(DetailLedger)
		if !ok {
			return Status{}, fmt.Errorf("%w: the ledger keeps none", ErrNoInForceListSet)
		}
		pls, ok, err := dl.InForceListSet()
		if err != nil {
			return Status{}, err
		}
		if !ok {
			return Status{}, fmt.Errorf("%w: generation %d", ErrNoInForceListSet, cur.Generation)
		}
		c, err := listset.Compile(pls)
		if err != nil {
			return Status{}, fmt.Errorf("compile the list set in force (generation %d): %w", cur.Generation, err)
		}
		if listset.DigestCompiled(c) != cur.Signed {
			// Moved only if the generation did: a list set that stays unlike what the record signed is not a race.
			now, err := deps.Ledger.InForce()
			if err != nil {
				return Status{}, err
			}
			if now.Generation != cur.Generation {
				return Status{}, &GenerationMovedError{InForce: now.Generation}
			}
			return Status{}, fmt.Errorf("%w: the stored list set does not digest to what generation %d signed", ErrPreviousMismatch, cur.Generation)
		}
		jwtInForce, err := dl.InForceJWT()
		if err != nil {
			return Status{}, err
		}
		prev, prevLS, revocations = c, &pls, revocationCount(jwtInForce)
	}
	ls := req.ListSet
	ls.Base = cur.Generation
	// Unchanged content is never size-checked (the run and mashctl policy plan skip it): applying it writes no JWT,
	// so no limit applies and the account JWT in force is not counted.
	var plan listset.Plan
	unchanged := false
	if prev != nil {
		if t, err := listset.Compile(ls); err == nil && listset.DigestCompiled(prev) == listset.DigestCompiled(t) {
			unchanged = true
		}
	}
	if unchanged {
		plan = listset.DryRunUnchanged(prevLS, ls)
	} else {
		plan = listset.DryRunRevoking(prevLS, ls, deps.ServerLimits, revocations)
	}
	if req.OnPlan != nil {
		req.OnPlan(plan)
	}
	if plan.Refused {
		st := newStatus(listset.Record{}, StateRefused, deps.Now)
		st.Refusals = plan.Refusals
		return st, &Refusals{List: st.Refusals}
	}
	target, err := listset.Compile(ls)
	if err != nil {
		return Status{}, fmt.Errorf("compile the list set: %w", err)
	}
	if prev != nil && listset.DigestCompiled(prev) == listset.DigestCompiled(target) {
		if req.DryRun {
			// A dry run reports itself as one (#2315): the plan was given to OnPlan, nothing is proved, no generation is used.
			st := newStatus(cur, StateDryRun, deps.Now)
			st.Content, st.Signed = "", ""
			return st, nil
		}
		// Under the ledger lease, so that no apply commits between the read and the proof: unchanged is only said
		// of the generation that is in force while the lease is held.
		unlock, err := deps.Ledger.Lock(ctx)
		if err != nil {
			return Status{}, err
		}
		defer unlock()
		now, err := deps.Ledger.InForce()
		if err != nil {
			return Status{}, err
		}
		if now.Generation != cur.Generation {
			return Status{}, &GenerationMovedError{InForce: now.Generation}
		}
		// An endpoint create replaces the list set at the same generation: the file may no longer match it.
		if now.Signed != cur.Signed {
			return Status{}, &GenerationMovedError{InForce: now.Generation, Rewritten: true}
		}
		st, err := proveInForce(ctx, req, deps, now)
		if err == nil {
			var kept listset.Record
			if kept, err = keepReceived(ctx, req, deps, now); err == nil {
				st.Content = kept.Content.String()
			}
		}
		return st, err
	}
	// A retry of the pending generation keeps the value already stored (Run writes none), so a resubmission whose
	// received bytes are larger (extra whitespace) is not refused here; a list set with other content is refused by
	// Run (ErrPendingGeneration).
	pend, hasPend, perr := deps.Ledger.Pending()
	if perr != nil {
		return Status{}, perr
	}
	retry := hasPend && pend.Generation == cur.Generation+1
	if ps, ok := deps.Ledger.(PendingSizeChecker); ok && !retry {
		if err := ps.CheckPendingSize(listset.Record{Generation: cur.Generation + 1}, "", ls, req.Received); err != nil {
			return Status{}, err
		}
	}
	if req.DryRun {
		st := newStatus(listset.Record{Generation: cur.Generation + 1}, StateDryRun, deps.Now)
		st.Content, st.Signed = "", ""
		return st, nil
	}
	// The issue record is read before anything is minted: a run that cannot read it ends here, with no witness to
	// revoke and so no write of the account. Run reads it again under the locks and judges by that read.
	if _, err := ReadOwnKeys(ctx, deps.Issued); err != nil {
		return Status{}, err
	}
	if deps.OpenWitnesses != nil {
		exp, err := NewExpect(prev, target)
		if err != nil {
			return Status{}, err
		}
		if deps.Witnesses, err = deps.OpenWitnesses(ctx, prev, target, exp); err != nil {
			return Status{}, fmt.Errorf("open witnesses: %w", err)
		}
	}
	in := RunInput{
		Cluster: deps.Cluster, Prober: deps.Prober, Witnesses: deps.Witnesses, Ledger: deps.Ledger,
		Account: deps.Account, Inventory: deps.Inventory,
		ListSet: ls, Received: req.Received, ExpectPending: req.ExpectPending,
		Previous: prev, Signer: deps.Signer, Trust: deps.Trust,
		Signers: deps.Signers, PreviousSigners: deps.Signers,
		KeptSigners: deps.KeptSigners, ForeignSigners: deps.ForeignSigners, PlainSigners: deps.PlainSigners, RequiredPlainSigners: deps.RequiredPlainSigners,
		ServerLimits: deps.ServerLimits,
		BeforeWrite:  deps.BeforeWrite, Now: deps.Now,
		LockAccount: deps.LockAccount, Issued: deps.Issued,
	}
	var st Status
	if deps.Provisioner != nil {
		var os OrderedStatus
		os, err = RunOrdered(ctx, in, deps.Provisioner)
		st = os.Status
	} else {
		st, err = Run(ctx, in)
	}
	// Run refuses, before anything is pushed, a previous or a base that is no longer the generation in force.
	if errors.Is(err, listset.ErrStaleBase) || errors.Is(err, ErrPreviousMismatch) {
		if now, ierr := deps.Ledger.InForce(); ierr == nil && now.Generation != cur.Generation {
			return st, &GenerationMovedError{InForce: now.Generation}
		}
	}
	if err != nil {
		return st, err
	}
	if st.State == StateRefused {
		return st, &Refusals{List: st.Refusals}
	}
	if st.State == StatePartial {
		if pend, ok, perr := deps.Ledger.Pending(); perr == nil && ok && pend.Generation == st.Generation {
			return st, fmt.Errorf("%w: generation %d; apply the same list set again to finish it", ErrPending, st.Generation)
		}
	}
	return st, nil
}

// keepReceived stores the file of an unchanged apply and the list set lowered from it, unless the ledger already holds
// both: the file's bytes and a list set with that digest. An endpoint create lowers the stored file, and a change can
// compile to the content in force and still matter to it: a rule for a group that has no endpoint yet. The stored list
// set is what `policy show` prints, so it must be that file's. Only these two and their digests in the record change, at
// the same generation and base, after the size check. It returns the record now held. The caller holds the ledger lock.
func keepReceived(ctx context.Context, req ApplyRequest, deps ApplyDeps, cur listset.Record) (listset.Record, error) {
	l, ok := deps.Ledger.(ReceivedLedger)
	if !ok {
		return cur, nil
	}
	held, err := l.InForceReceived()
	if err != nil && !errors.Is(err, ErrNoReceivedInForce) {
		return cur, err
	}
	old, ok, err := l.InForceListSet()
	if err != nil || !ok {
		return cur, err
	}
	ls := req.ListSet
	ls.Base = old.Base
	digest := listset.DigestListSet(ls)
	if bytes.Equal(held, req.Received) && digest == listset.DigestListSet(old) {
		return cur, nil
	}
	if pend, ok, err := l.Pending(); err != nil || (ok && pend.Generation > cur.Generation) {
		return cur, err // a pending generation brings its own file
	}
	tok, err := l.InForceJWT()
	if err != nil {
		return cur, err
	}
	next := cur
	next.Received, next.Content = sha256.Sum256(req.Received), digest
	d := InForceDetail{JWT: tok, ListSet: &ls, Received: req.Received}
	if err := l.CheckReplaceSize(next, d); err != nil {
		return cur, err
	}
	if err := l.ReplaceInForce(ctx, cur.Generation, next, d); err != nil {
		return cur, err
	}
	return next, nil
}

// proveInForce is Apply for a list set whose compiled content is the generation in force: nothing to apply. It uses no
// generation, pushes nothing and writes nothing to the ledger. Under DryRun it says so without contacting a server.
// Otherwise it proves again, as the gate does after a push (ProveWrite), that every server applies the in-force JWT;
// when one does not, the Status is partial, with the servers that were not proved, and the error names them.
func proveInForce(ctx context.Context, req ApplyRequest, deps ApplyDeps, cur listset.Record) (Status, error) {
	st := newStatus(cur, StateUnchanged, deps.Now)
	if req.DryRun {
		return st, nil
	}
	dl, ok := deps.Ledger.(DetailLedger)
	if !ok {
		return Status{}, fmt.Errorf("%w: the ledger keeps none", ErrNoInForceListSet)
	}
	tok, err := dl.InForceJWT()
	if err != nil {
		return Status{}, err
	}
	if tok == "" {
		return Status{}, fmt.Errorf("the ledger keeps no account JWT for generation %d in force", cur.Generation)
	}
	fail := func(f Failure) (Status, error) {
		st.State = StatePartial
		st.Failing = append(st.Failing, f)
		sortFailures(st.Failing)
		return st, fmt.Errorf("generation %d in force is not proved on every server: %s", cur.Generation, f.Detail)
	}
	set, err := deps.Cluster.Servers(ctx)
	if err != nil {
		return fail(Failure{Check: CheckServerSet, Detail: fmt.Sprintf("server set: %v", err)})
	}
	if !set.Complete(deps.Inventory) {
		return fail(Failure{Check: CheckServerSet, Detail: set.Why(deps.Inventory)})
	}
	wp, err := proveHeld(ctx, deps, tok, set)
	if err != nil {
		return fail(Failure{Check: CheckProof, Detail: "the in-force record could not be proved: " + err.Error()})
	}
	st.Proof = &Proof{ByApplied: slices.Clone(wp.ByApplied), ByStored: slices.Clone(wp.ByStored)}
	if !wp.All() {
		var names []string
		for srv, why := range wp.NotProved {
			st.Failing = append(st.Failing, Failure{Server: srv, Check: CheckProof, Detail: why})
			names = append(names, srv)
		}
		sort.Strings(names)
		st.State = StatePartial
		sortFailures(st.Failing)
		if len(names) == 0 {
			return st, fmt.Errorf("generation %d in force is not proved on any server", cur.Generation)
		}
		return st, fmt.Errorf("generation %d in force is not on every server: not proved on %s", cur.Generation, strings.Join(names, ", "))
	}
	return st, nil
}

// ErrNothingPending is matched by the error Finish returns when no generation is pending: there is nothing to finish.
var ErrNothingPending = errors.New("no generation is pending: nothing to finish")

// ErrPendingNotStored is matched by the error Finish returns when a generation is pending but the ledger holds no list
// set for it (it was written before they were kept): the person resubmits the file with apply.
var ErrPendingNotStored = errors.New("the pending generation's list set is not stored")

// ErrPendingChanged is matched by the error Finish (and Run, with RunInput.ExpectPending) returns when the pending
// record is not the one the caller built its deps for: another process committed, cleared or replaced it (even with the
// same content, as another submission of it) between the caller's read and the run. Finish checks it again under the
// ledger lease, where nothing can change it.
var ErrPendingChanged = errors.New("the pending generation changed while finishing")

// FinishRequest is `apply --finish`.
type FinishRequest struct {
	// Pending, when set, is the pending record the caller built its deps for; Finish refuses with ErrPendingChanged
	// if the ledger now holds another, first as a quick check and again under the ledger lease.
	Pending *listset.Record
	// DryRun plans and stops, as ApplyRequest.DryRun.
	DryRun bool
	// OnPlan, if set, gets the plan before the lock and the push.
	OnPlan func(listset.Plan)
}

// LoadPending returns the list set and the received bytes the ledger holds for the pending generation, and that
// generation's record. It returns ErrNothingPending when none is pending (a pending record that is not the generation
// after the one in force is a leftover and counts as none), and ErrPendingNotStored when the ledger keeps no list set
// for it.
func LoadPending(l Ledger) (listset.ListSet, []byte, listset.Record, error) {
	cur, err := l.InForce()
	if err != nil {
		return listset.ListSet{}, nil, listset.Record{}, err
	}
	pend, ok, err := l.Pending()
	if err != nil {
		return listset.ListSet{}, nil, listset.Record{}, err
	}
	if !ok || pend.Generation != cur.Generation+1 {
		return listset.ListSet{}, nil, listset.Record{}, ErrNothingPending
	}
	pl, ok := l.(PendingListSetLedger)
	if !ok {
		return listset.ListSet{}, nil, listset.Record{}, fmt.Errorf("%w: the ledger keeps none; resubmit the file with apply", ErrPendingNotStored)
	}
	ls, rcv, ok, err := pl.PendingListSet()
	if err != nil {
		return listset.ListSet{}, nil, listset.Record{}, err
	}
	if !ok {
		return listset.ListSet{}, nil, listset.Record{}, fmt.Errorf("%w: generation %d was made before it was kept; resubmit the file with apply", ErrPendingNotStored, pend.Generation)
	}
	return ls, rcv, pend, nil
}

// Finish finishes the pending generation without its file (REQ-011): it loads the list set and the received bytes
// stored with the pending generation and runs Apply with them. Apply builds the generation's templates onto the newest
// account record (REQ-014), pushes and proves them; the pending generation's stored JWT is only read, for its
// revocations, and is never pushed itself. The errors are Apply's, and ErrNothingPending and ErrPendingNotStored.
func Finish(ctx context.Context, req FinishRequest, deps ApplyDeps) (Status, error) {
	ls, rcv, pend, err := LoadPending(deps.Ledger)
	if err != nil {
		return Status{}, err
	}
	if req.Pending != nil && *req.Pending != pend {
		return Status{}, fmt.Errorf("%w: generation %d was pending, now generation %d", ErrPendingChanged, req.Pending.Generation, pend.Generation)
	}
	// Bound to the generation the pending one was made on: if another process commits it, or a later one, in between,
	// Apply refuses (ErrExpectGeneration) instead of applying the old list set over a newer policy.
	// And to the full pending record, compared again under the lease: a concurrent apply may replace it (same
	// content, another submission) after the check above, and committing the earlier one would lose the newer's identity.
	expect := pend
	if req.Pending != nil {
		expect = *req.Pending
	}
	prior := pend.Generation - 1
	return Apply(ctx, ApplyRequest{ListSet: ls, Received: rcv, ExpectGeneration: &prior, ExpectPending: &expect, DryRun: req.DryRun, OnPlan: req.OnPlan}, deps)
}

// proveHeld proves each server. The proof of the write (ProveWrite: the server applies the stored record, or has not
// loaded the account and holds it in its store) stands. A server that applies another record is then judged by what it
// holds now: after a real apply the gate revokes its probe and witness credentials, which pushes a newer account JWT
// (new jti and iat, more revocations). Such a server is proved when its JWT verifies from an accepted issuer and
// HoldsCommitted(held, tok): every other claim is equal and every revocation of mash's that tok has is kept. A server that
// has not
// loaded the account (it holds nothing on the JWT read) holds its record in its store, and a lookup reply cannot be
// paired with a server, so such servers are proved by the stored records only under the count rule of the proof of the
// write: exactly as many replies as judged servers and every reply passes the same judgement; they are then proved
// ByStored. A server that is not proved says why.
func proveHeld(ctx context.Context, deps ApplyDeps, tok string, set apply.ServerSet) (apply.WriteProof, error) {
	p, err := ProveWrite(ctx, deps.Cluster, deps.Account, tok, set.Servers, deps.Trust)
	if err != nil {
		return p, err
	}
	// Read also when every server applies tok itself: no apply succeeds without the issue record.
	own, err := ReadOwnKeys(ctx, deps.Issued)
	if err != nil {
		return apply.WriteProof{}, err
	}
	if len(p.NotProved) == 0 {
		return p, nil
	}
	jwts, err := deps.Cluster.AccountJWTs(ctx, deps.Account)
	if err != nil {
		return apply.WriteProof{}, fmt.Errorf("read account JWTs: %w", err)
	}
	var idle []string // not proved and no record on the JWT read: did not answer, or has not loaded the account
	for _, n := range set.Names {
		why, bad := p.NotProved[n]
		if !bad {
			continue
		}
		held := jwts[n]
		if held == "" {
			// Only a server the write proof found has not loaded the account has a stored record to judge; one that
			// did not answer, or answered with an error, stays not proved.
			if strings.HasPrefix(why, "has not loaded the account") {
				idle = append(idle, n)
			}
			continue
		}
		got, derr := apply.VerifyAccountJWT(held, deps.Account, deps.Trust)
		if derr != nil {
			p.NotProved[n] = "holds a record that does not verify: " + derr.Error()
			continue
		}
		if ok, why := HoldsCommitted(held, tok, own); !ok {
			p.NotProved[n] = "holds a record that is not the committed generation: " + why + " (jti " + apply.ShortJTI(got.ID) + ")"
			continue
		}
		delete(p.NotProved, n)
		p.ByApplied = append(p.ByApplied, n)
	}
	if len(idle) == 0 {
		return p, nil
	}
	// A lookup error leaves them as they are. More replies than judged servers is an unidentified responder (as in the
	// proof of the write): no stored record is then tied to the idle server.
	stored, lerr := deps.Cluster.LookupAll(ctx, deps.Account, apply.LookupFullWindow) // the full window: a reply never stops it early
	if lerr != nil || len(stored) != len(set.Names) {
		return p, nil
	}
	for _, r := range stored {
		if _, derr := apply.VerifyAccountJWT(r, deps.Account, deps.Trust); derr != nil {
			return p, nil
		}
		if ok, _ := HoldsCommitted(r, tok, own); !ok {
			return p, nil
		}
	}
	for _, n := range idle {
		delete(p.NotProved, n)
		p.ByStored = append(p.ByStored, n)
	}
	return p, nil
}
