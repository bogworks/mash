package policyapply

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/nats-io/jwt/v2"

	"github.com/bogworks/mash/internal/apply"
	"github.com/bogworks/mash/internal/listset"
	"github.com/bogworks/mash/internal/policy"
)

// ErrSignedMismatch is returned by Run when what was signed is not what Accept compiled: the Compiled changed, or the
// JWT does not carry it. Nothing is pushed.
var ErrSignedMismatch = errors.New("what was signed is not the compiled output that was accepted")

// ErrRevocationsLost is the ErrSignedMismatch of a JWT that lacks or lowers revocations of mash's, and no more: a
// reissue or a delete puts them back.
var ErrRevocationsLost = fmt.Errorf("%w: the account JWT does not keep the revocations in force (missing or lowered)", ErrSignedMismatch)

// ErrPendingGeneration is returned by Run when a generation is pending and the submission is not that same content.
// A pending generation is one whose JWT was pushed but did not pass the gate, so it may still
// be visible on servers. The operator resolves it by resubmitting the same list set: Run pushes and gates again and,
// when applied, commits it and clears the pending record. Recovery only finishes forward: no write re-pushes an
// older account record, so the pending record is never cleared by pushing the previous generation back.
var ErrPendingGeneration = errors.New("a generation is pending: resubmit the same list set")

// ErrAccountJWTTooLarge is returned by Run when the signed account JWT exceeds policy.AccountJWTLimit. Nothing is
// pushed.
var ErrAccountJWTTooLarge = errors.New("the signed account JWT is over the size limit")

// ErrPreviousMismatch is returned by Run when RunInput.Previous is not the compiled output of the generation in force:
// the ledger's record names another generation or digest, or Previous is nil while one is in force, or set while none
// is. The gate and the ordering derive what must be refused from Previous, so Run refuses before any sign or push.
var ErrPreviousMismatch = errors.New("the previous compiled output is not the generation in force")

// ErrNoSigner is returned by Run when RunInput.Signer is nil. Nothing is pushed.
var ErrNoSigner = errors.New("no signer")

// ErrNoTrust is returned by Run when RunInput.Trust names no accepted issuer. Nothing is pushed.
var ErrNoTrust = errors.New("no trust: the keys the account record may be signed by are not known")

// BaseReader is a Signer that builds the target from the account record the servers apply, and can read that record's
// ID again. Run compares the two right before the first push and pushes nothing when they differ (contract r8 REQ-014).
type BaseReader interface {
	// SignedFrom is the signed token of the applied record the last Sign built from ("" when none). It is the whole
	// token and never the jti: the jti is made from the general claims only, so two account records signed in the same
	// second share it whatever their signing keys and revocations are. A token is never printed (recordID).
	SignedFrom() string
	// AppliedNow is the token of the applied record the servers report now. An error (the servers disagree, one does
	// not answer) stops the run before any push.
	AppliedNow(ctx context.Context) (string, error)
	// ReadBeforePush is AppliedNow and LostRevocation in one read: it reads the applied record and every stored copy at
	// the same time.
	ReadBeforePush(ctx context.Context, tok string) (now, lost string, err error)
	// LostRevocation reads every copy of the account record and names a user key that one of them revokes and tok does
	// not, or revokes earlier; "" when there is none. A push of tok replaces those copies, so it would lose that
	// revocation (ADR 0283). A copy that could not be read is an error.
	LostRevocation(ctx context.Context, tok string) (string, error)
}

// LostRevocationError is the refusal of a push that would lose the revocation of Key, a user public key. Nothing was
// pushed.
type LostRevocationError struct{ Key string }

func (e *LostRevocationError) Error() string {
	return "a server's copy of the account record revokes user key " + e.Key +
		", and the record to push does not: nothing was pushed; run again"
}

// MixedBase is a Signer that reports whether the base of its last Sign was a partial apply: the servers hold the
// in-force and the pending generation's records. Only finishing the pending generation writes then (r8 REQ-014).
type MixedBase interface {
	Mixed() bool
}

// Signer signs account JWTs. Signing is the caller's: Run never holds a key.
type Signer interface {
	// Sign builds the target account JWT for rec from c (its own copy).
	Sign(rec listset.Record, c *listset.Compiled) (accountJWT string, err error)
}

// SignerFuncs adapts a function to a Signer. A nil function fails with an error when called.
type SignerFuncs struct {
	SignFn func(rec listset.Record, c *listset.Compiled) (string, error)
}

// Sign implements Signer.
func (s SignerFuncs) Sign(rec listset.Record, c *listset.Compiled) (string, error) {
	if s.SignFn == nil {
		return "", errors.New("SignerFuncs: no SignFn")
	}
	return s.SignFn(rec, c)
}

// Ledger holds the record in force. It changes only after the gate passes.
type Ledger interface {
	// Lock takes the exclusive run lock, or fails when ctx is done first. Run holds it across reading the record in
	// force, Accept, sign, push, gate and commit, and re-reads the record in force AFTER taking it. A persistent
	// implementation MUST be a cross-process lock (a lease in the shared store): a process-local lock lets runs of
	// separate processes interleave pushes.
	Lock(ctx context.Context) (unlock func(), err error)
	InForce() (listset.Record, error)
	// CompareAndCommit replaces the record in force with rec if the generation in force is base, atomically, and
	// otherwise fails with an error matching listset.ErrStaleBase.
	CompareAndCommit(base uint64, rec listset.Record) error
	// Pending returns the pending generation: pushed, not applied. ok is false when none.
	Pending() (rec listset.Record, ok bool, err error)
	// SetPending records rec as pending, replacing any other.
	SetPending(rec listset.Record) error
	// ClearPending removes the pending record.
	ClearPending() error
}

// InForceDetail is what a DetailLedger keeps next to the record in force: the signed account JWT that was pushed for
// it and the list set it was accepted from. A zero value means none is stored.
type InForceDetail struct {
	// JWT is the signed account JWT pushed for the generation in force.
	JWT string
	// ListSet is the list set of the generation in force; nil when not stored.
	ListSet *listset.ListSet
	// Received is the exact bytes of the policy file the generation in force was applied from; nil when not stored (a
	// ledger written before they were kept). Create reads it to lower the file again.
	Received []byte
}

// HasReceived reports whether the policy file bytes of the generation in force are stored.
func (d InForceDetail) HasReceived() bool { return len(d.Received) > 0 }

// ErrNoReceivedInForce is returned by InForceReceived when the ledger holds no policy file for the generation in force
// (nothing in force, or a ledger written before the file was kept). There is no migration: apply the policy file again.
var ErrNoReceivedInForce = errors.New("the ledger holds no policy file for the generation in force: apply the policy file again")

// ReceivedLedger is a DetailLedger that also keeps the policy file bytes of the generation in force and can replace the
// record in force at the same generation. MemLedger and KVLedger are.
type ReceivedLedger interface {
	DetailLedger
	// InForceReceived returns the policy file bytes of the generation in force, or an error matching
	// ErrNoReceivedInForce.
	InForceReceived() ([]byte, error)
	// ReplaceInForce is a compare-and-set of the record in force at the same generation gen: it stores rec, d.JWT,
	// d.ListSet and d.Received in place of the ones in force. The caller must hold Lock. It fails with an error matching
	// ErrReplaceGeneration when the generation in force is not gen (or rec is not generation gen) and ErrReplacePending
	// when a generation is pending.
	ReplaceInForce(ctx context.Context, gen uint64, rec listset.Record, d InForceDetail) error
	// CheckReplaceSize returns an error wrapping ErrValueTooLarge when ReplaceInForce(gen, rec, d) would write a value
	// over the ledger's limit (the status value as ReplaceInForce encodes it: the same in-force fields, the pending and
	// status already stored carried). It writes nothing and does not need the lock. A ledger with no limit returns nil.
	CheckReplaceSize(rec listset.Record, d InForceDetail) error
	// CheckLease returns an error unless the caller still holds Lock: a lock that could be lost (a lease) is checked
	// before a write that the ledger does not fence itself.
	CheckLease(ctx context.Context) error
}

// ErrReplaceGeneration is returned by ReplaceInForce when the generation in force is not the one named.
var ErrReplaceGeneration = errors.New("the generation in force is not the one to replace")

// ErrReplacePending is returned by ReplaceInForce when a generation is pending.
var ErrReplacePending = errors.New("a generation is pending; finish it first")

// DetailLedger is a Ledger that also keeps the signed JWT and the list set of the generation in force. Run uses it,
// when the ledger is one, to commit them with the record and to keep the JWT in force, whose revocations every
// later generation keeps; Apply reads the list set to compile the previous generation. MemLedger and KVLedger are.
type DetailLedger interface {
	Ledger
	// CompareAndCommitDetail is CompareAndCommit that stores d with rec.
	CompareAndCommitDetail(base uint64, rec listset.Record, d InForceDetail) error
	// InForceJWT returns the signed JWT of the generation in force; empty when none is stored.
	InForceJWT() (string, error)
	// InForceListSet returns the list set of the generation in force; ok is false when none is stored.
	InForceListSet() (ls listset.ListSet, ok bool, err error)
}

// PendingJWTLedger is a Ledger that also keeps the last account JWT pushed for the pending generation. Run uses it,
// when the ledger is one, so that a retry of the pending content keeps every revocation the earlier attempt pushed (a
// revocation is never lowered or removed). MemLedger and KVLedger are.
type PendingJWTLedger interface {
	Ledger
	// SetPendingJWT is SetPending that also stores jwt, the last account JWT pushed for rec.
	SetPendingJWT(rec listset.Record, jwt string) error
	// PendingJWT returns the account JWT stored with the pending record; empty when none is stored.
	PendingJWT() (string, error)
}

// PendingListSetLedger is a PendingJWTLedger that also keeps the pending generation's list set and the exact bytes it
// was decoded from, so `apply --finish` can finish the generation without its file (REQ-011). MemLedger and KVLedger
// are. A pending generation written before they were kept has none (ok is false).
type PendingListSetLedger interface {
	PendingJWTLedger
	// SetPendingDetail is SetPendingJWT that also stores ls and received.
	SetPendingDetail(rec listset.Record, jwt string, ls listset.ListSet, received []byte) error
	// PendingListSet returns the list set and received bytes stored with the pending record; ok is false when none.
	PendingListSet() (ls listset.ListSet, received []byte, ok bool, err error)
}

// CommitSizeChecker is a Ledger that can tell, before anything is pushed, whether the value its commit would write
// fits its limit. Run uses it, when the ledger is one, so that a commit that could never be recorded is refused with
// an error wrapping ErrValueTooLarge before the target is on the servers. KVLedger is one.
type CommitSizeChecker interface {
	// CheckCommitSize returns an error when committing rec with jwt as the JWT in force, ls as its list set and received as its policy file would
	// write a value over the ledger's limit. It writes nothing.
	CheckCommitSize(rec listset.Record, jwt string, ls listset.ListSet, received []byte) error
}

// PendingSizeChecker is a Ledger that can tell whether the pending value that SetPendingDetail would write (the
// record, the list set and the received bytes, plus the JWT) fits its limit. Apply calls it at the plan stage, with an
// empty JWT, so that a file whose received bytes alone make the pending value too large is refused, by a dry run too,
// before the lock and any push. KVLedger is one.
type PendingSizeChecker interface {
	// CheckPendingSize returns an error wrapping ErrValueTooLarge when SetPendingDetail(rec, jwt, ls, received)
	// would. With an empty JWT it is a lower bound: it counts the record, the list set and the received bytes, and
	// SetPendingDetail still checks the full value. It writes nothing.
	CheckPendingSize(rec listset.Record, jwt string, ls listset.ListSet, received []byte) error
}

// MemLedger is an in-memory Ledger, safe for concurrent use. It is process-local: see the package comment.
type MemLedger struct {
	mu      sync.Mutex // guards rec, pending, hasPend
	run     chan struct{}
	rec     listset.Record
	detail  InForceDetail
	pending listset.Record
	hasPend bool
	pendJWT string
	pendLS  *listset.ListSet
	pendRcv []byte
}

// NewMemLedger returns a MemLedger with rec in force; the zero Record means nothing is in force.
func NewMemLedger(rec listset.Record) *MemLedger {
	return &MemLedger{rec: rec, run: make(chan struct{}, 1)}
}

// NewMemLedgerWith returns a MemLedger with rec in force and d, the signed JWT and list set of that generation.
func NewMemLedgerWith(rec listset.Record, d InForceDetail) *MemLedger {
	l := NewMemLedger(rec)
	l.detail = d
	return l
}

// InForce returns the record in force.
func (l *MemLedger) InForce() (listset.Record, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.rec, nil
}

// CompareAndCommit implements Ledger.
func (l *MemLedger) CompareAndCommit(base uint64, rec listset.Record) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.rec.Generation != base {
		return &listset.StaleBaseError{Stated: base, InForce: l.rec.Generation}
	}
	l.rec, l.detail = rec, InForceDetail{}
	return nil
}

// CompareAndCommitDetail implements DetailLedger.
func (l *MemLedger) CompareAndCommitDetail(base uint64, rec listset.Record, d InForceDetail) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.rec.Generation != base {
		return &listset.StaleBaseError{Stated: base, InForce: l.rec.Generation}
	}
	l.rec, l.detail = rec, d
	return nil
}

// InForceReceived implements ReceivedLedger.
func (l *MemLedger) InForceReceived() ([]byte, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.detail.HasReceived() {
		return nil, ErrNoReceivedInForce
	}
	return slices.Clone(l.detail.Received), nil
}

// ReplaceInForce implements ReceivedLedger. The caller must hold Lock; MemLedger does not check.
func (l *MemLedger) ReplaceInForce(ctx context.Context, gen uint64, rec listset.Record, d InForceDetail) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if rec.Generation != gen || l.rec.Generation != gen {
		return fmt.Errorf("%w: generation %d in force, %d named, record is %d", ErrReplaceGeneration, l.rec.Generation, gen, rec.Generation)
	}
	if l.hasPend && l.pending.Generation > gen {
		return fmt.Errorf("%w: generation %d", ErrReplacePending, l.pending.Generation)
	}
	d.Received = slices.Clone(d.Received)
	l.rec, l.detail = rec, d
	return nil
}

// CheckLease implements ReceivedLedger. MemLedger's lock cannot be lost.
func (l *MemLedger) CheckLease(context.Context) error { return nil }

// CheckReplaceSize implements ReceivedLedger. MemLedger has no size limit.
func (l *MemLedger) CheckReplaceSize(listset.Record, InForceDetail) error { return nil }

// InForceJWT implements DetailLedger.
func (l *MemLedger) InForceJWT() (string, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.detail.JWT, nil
}

// InForceListSet implements DetailLedger.
func (l *MemLedger) InForceListSet() (listset.ListSet, bool, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.detail.ListSet == nil {
		return listset.ListSet{}, false, nil
	}
	return *l.detail.ListSet, true, nil
}

// Lock implements Ledger. It is exclusive within this process only.
func (l *MemLedger) Lock(ctx context.Context) (unlock func(), err error) {
	select {
	case l.run <- struct{}{}:
		return func() { <-l.run }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// Pending implements Ledger.
func (l *MemLedger) Pending() (listset.Record, bool, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.pending, l.hasPend, nil
}

// SetPending implements Ledger.
func (l *MemLedger) SetPending(rec listset.Record) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.pending != rec {
		l.pendJWT, l.pendLS, l.pendRcv = "", nil, nil
	}
	l.pending, l.hasPend = rec, true
	return nil
}

// SetPendingJWT implements PendingJWTLedger.
func (l *MemLedger) SetPendingJWT(rec listset.Record, jwt string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.pending, l.hasPend, l.pendJWT, l.pendLS, l.pendRcv = rec, true, jwt, nil, nil
	return nil
}

// SetPendingDetail implements PendingListSetLedger.
func (l *MemLedger) SetPendingDetail(rec listset.Record, jwt string, ls listset.ListSet, received []byte) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.pending, l.hasPend, l.pendJWT = rec, true, jwt
	l.pendLS, l.pendRcv = &ls, slices.Clone(received)
	return nil
}

// PendingListSet implements PendingListSetLedger.
func (l *MemLedger) PendingListSet() (listset.ListSet, []byte, bool, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.hasPend || l.pendLS == nil {
		return listset.ListSet{}, nil, false, nil
	}
	return *l.pendLS, slices.Clone(l.pendRcv), true, nil
}

// PendingJWT implements PendingJWTLedger.
func (l *MemLedger) PendingJWT() (string, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.pendJWT, nil
}

// ClearPending implements Ledger.
func (l *MemLedger) ClearPending() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.pending, l.hasPend, l.pendJWT, l.pendLS, l.pendRcv = listset.Record{}, false, "", nil, nil
	return nil
}

// converge gates the target and, when servers do not all hold it, finishes the push forward: it pushes targetJWT
// again and gates again. It never pushes an older account record: no write re-pushes a previous generation, so a
// server that still does not hold the target stays as it is and the status is partial. It notes its push
// in log. br, when not nil, is asked before the push whether a copy has gained a revocation that the target lacks: the
// target is then not pushed again.
func converge(ctx context.Context, in GateInput, targetJWT string, log *pushLog, br BaseReader) (Status, error) {
	st, err := Gate(ctx, in)
	if err != nil || st.State == StateApplied || onTarget(st, in.Record.Generation) {
		return st, err
	}
	if br != nil {
		lost, lerr := br.LostRevocation(ctx, targetJWT)
		if lerr == nil && lost != "" {
			// Not a LostRevocationError: the first push was made.
			lerr = fmt.Errorf("a server's copy of the account record revokes user key %s, and the target does not", lost)
		}
		if lerr != nil {
			st.Failing = append(st.Failing, Failure{Check: CheckPush, Detail: "the target was not pushed again: " + lerr.Error()})
			sortFailures(st.Failing)
			return st, nil
		}
	}
	if ferr := CheckBeforeWrite(ctx, FencePush); ferr != nil {
		return withFence(st, ferr), ferr
	}
	pushed(ctx, in, targetJWT, log)
	return Gate(ctx, in)
}

// onTarget says every server holds the target, so there is nothing to converge.
func onTarget(st Status, gen uint64) bool {
	for _, s := range st.Servers {
		if s.Generation == nil || *s.Generation != gen {
			return false
		}
	}
	return len(st.Servers) > 0
}

// pushLog is what the pushes of a run did.
type pushLog struct {
	to []apply.ServerRef // every server a push went to
	// acked is true for each server name that answered a push with OK, and false for one a push went to that never did.
	acked map[string]bool
	// unlisted is the servers that answered a push, OK or not, and were not in the set it went to (unlistedAcks).
	unlisted []apply.ServerRef
	// unmatched is true when a push may have reached a server that is not among to, so a later proof may not ask it:
	// a server outside the set the push went to answered, or that set was incomplete.
	unmatched bool
}

// pushed sends tok to every server, notes it in log, and reports whether the push was acknowledged by all of them
// without error.
func pushed(ctx context.Context, in GateInput, tok string, log *pushLog) bool {
	set, err := in.Cluster.Servers(ctx)
	if err != nil {
		return false
	}
	log.to = append(log.to, set.Servers...)
	if !set.Complete(in.Inventory) {
		log.unmatched = true
	}
	acks, err := in.Cluster.Push(ctx, tok, slices.Clone(set.Names))
	if un := unlistedAcks(set, acks); len(un) > 0 { // also those that came before an error
		log.unlisted = append(log.unlisted, un...)
		log.unmatched = true
	}
	if err != nil {
		return false
	}
	got := map[string]bool{}
	ok := true
	for _, a := range acks {
		if !a.OK() {
			ok = false
			continue
		}
		got[a.Server] = true
	}
	if log.acked == nil {
		log.acked = map[string]bool{}
	}
	for n := range got {
		log.acked[n] = true
	}
	for _, n := range set.Names {
		log.acked[n] = log.acked[n] || got[n]
	}
	if !ok {
		return false
	}
	for _, n := range set.Names {
		if !got[n] {
			return false
		}
	}
	return true
}

// The labels RunInput.BeforeWrite is called with.
const (
	FencePush      = "push"
	FenceProvision = "provision"
	FenceCommit    = "commit"
)

// RunInput is one submission.
type RunInput struct {
	// Issued is the issue record, which says which revocations are mash's (OwnKeys). Nil requires every one.
	Issued    IssuedKeys
	Cluster   Cluster
	Prober    Prober
	Witnesses Witnesses
	// OpenWitnesses, if set, opens the witnesses, which then replace Witnesses. It is called under the locks, after
	// every check of the target that needs nothing pushed and right before the push: a run refused by one of them
	// minted nothing, so it has nothing to revoke. prev is nil when nothing is in force. The caller closes what it
	// opened. An error stops the run with nothing pushed.
	OpenWitnesses func(ctx context.Context, prev, target *listset.Compiled, exp Expect) (Witnesses, error)
	Ledger        Ledger
	Account       string
	Inventory     int

	// ListSet and Received are the submission and the exact bytes it was decoded from.
	ListSet  listset.ListSet
	Received []byte
	// ExpectPending, when set, is the pending record the caller built this run for: runLocked refuses with
	// ErrPendingChanged unless the pending record it reads under the ledger lease equals it (a left-over pending
	// record counts as none, and none refuses too). It is checked before the pending content check and before anything
	// is signed or pushed. Nil leaves the pending record unchecked.
	ExpectPending *listset.Record
	// Previous is the Compiled of the generation in force (nil when none).
	Previous *listset.Compiled
	// Trust is the set of issuers an account record may be signed by (the operator key and the signing keys it
	// lists). Required: a run without one is refused (ErrNoTrust) before anything is pushed. The record to push is
	// checked against it before it is used (apply.CheckBeforePush), and the write is proved against it (ProveWrite).
	Trust apply.Trust
	// Signer signs the target (Sign). Required. Nothing signs a previous generation: no write re-pushes an older record.
	Signer Signer
	// Signers are the expected scoped signing keys of the target (sender -> public key, one per endpoint), and
	// PreviousSigners of the previous generation (see Candidate.Signers). Signers is required: Run refuses a target without it.
	Signers         map[string]string
	PreviousSigners map[string]string
	// KeptSigners are the scoped signing keys of other owners (role -> public key) that stay in the account JWT of
	// the target, and of the previous generation (see Candidate.Kept).
	KeptSigners map[string]string
	// ForeignSigners are another tool's scoped signing keys (public key -> ScopeKey) that the account JWT carries
	// unchanged (see Candidate.Foreign).
	ForeignSigners map[string]string
	// PlainSigners are mash's own plain signing keys that may stand in the account JWT (see Candidate.Plain).
	PlainSigners []string
	// RequiredPlainSigners must be present and unscoped in the account JWT (see Candidate.RequiredPlain).
	RequiredPlainSigners []string
	// ServerLimits are the servers' size limits for listset.SizeCheck; nil means the defaults.
	ServerLimits []listset.ServerLimits
	Now          func() time.Time
	// BeforeWrite, if set, is the fencing hook of a caller that holds a lock which could expire during a long run
	// (a lock on the account). It is called immediately before each protected write with its label:
	// FencePush ("push": the target account JWT push, and any re-push of it in the forward finish), FenceProvision ("provision": before Provisioner.CreateInbox and before
	// IssueCredential), FenceCommit ("commit": before the ledger commit). If it returns an error the write is not made, nothing later is, and the run
	// returns an error wrapping a *FenceError (errors.Is matches the hook's error). Before the first push nothing
	// happened and the Status is empty. After the target was pushed the generation is pending, as for any other
	// post-push failure, and the Status is partial, not in force, with a CheckFence failure naming the step. The
	// status write is not gated: the ledger lease fences it. nil means no hook.
	BeforeWrite func(ctx context.Context, what string) error
	// LockAccount, if set, takes the lock that the other writers of the account JWT hold (the key directory lock). It is
	// called under the ledger lock, before the account is read; lock order is the ledger lock, then this one. The
	// caller releases it, after its own last write of the account. An error stops the run with nothing pushed.
	LockAccount func() error
	// OnStatus, if set, receives the applying status before the push.
	OnStatus func(Status)
	// BeforeCommit, if set, runs after the gate reports applied (and so with no sender not connected) and before the generation is committed, still under
	// the ledger's lock. It gets what Run accepted and froze. If it fails, nothing is committed and the generation is
	// pending (a resubmission of the same content runs it again), and Run returns the error. RunOrdered uses it to
	// provision new addresses.
	BeforeCommit func(ctx context.Context, acc Accepted, st Status) error
}

// Accepted is what Run accepted and froze for one submission: the record, the Compiled that was signed and gated, and
// the Expect derived from it. It is derived inside Run from the submission; a caller never supplies it. Compiled is
// shared with Run and must be treated as read-only.
type Accepted struct {
	Record   listset.Record
	Compiled *listset.Compiled
	Expect   Expect
}

// Run accepts, signs, pushes, converges and gates a list set, and commits the generation only if it is applied.
//
// Run holds the ledger's lock throughout and reads the record in force after taking it. If the target was pushed and
// the final state is not applied, the target is recorded as pending unless every server is back on the previous
// generation. While one is pending Run refuses any submission with other content with ErrPendingGeneration, before
// signing or pushing; resubmitting the same content pushes and gates again and, when applied, commits and clears it.
// A signed JWT over policy.AccountJWTLimit is refused with ErrAccountJWTTooLarge before any push. A Previous that is not the
// generation in force is refused with ErrPreviousMismatch before signing. A target without
// Signers is refused as a partial Status with a generation failure.
//
// Before it commits, Run requires that every server of the complete server set acknowledged a push of the target with
// OK (a push failure with detail otherwise), because a server may hold content equal to the target without having
// received it. A list set whose user JWTs exceed a server's limits (listset.SizeCheck over ServerLimits) is refused
// with stage "size" before anything is signed or pushed.
//
// A list set whose content equals the content in force is refused with stage "unchanged" and uses no generation.
//
// A list set that fails validation comes back as a refused Status and a nil error. A stale base, a signing error or a
// mismatch between the signed JWT and the accepted output (ErrSignedMismatch, before any push) come back as errors.
// When the final state is not applied nothing is committed and the Status says partial with the failures. If
// RunInput.BeforeCommit fails after the gate applied, nothing is committed, the generation is pending, and its error
// is returned, and the Status is partial, not in force, with a CheckProvision failure. The Compiled
// is deep-copied before Sign; Sign gets its own copy, and both the copy and the frozen original must still digest to
// Record.Signed, and the JWT must decode to the target generation, before anything is pushed.
func Run(ctx context.Context, in RunInput) (Status, error) { return run(ctx, in, nil, nil) }

// run is Run; when acc is not nil it is filled with what was accepted once the Expect is derived, before any push.
// When the ledger is a StatusWriter, the Status of the run is written to it at the end (see writeStatus), while the
// run still holds the ledger lease, so a later run's status is never overwritten by an earlier run's. When adjust is
// not nil it is given the outcome under the lease, before the status is written, and returns the Status to write and
// return.
func run(ctx context.Context, in RunInput, acc *Accepted, adjust func(Status, error) Status) (Status, error) {
	unlock, err := in.Ledger.Lock(ctx)
	if err != nil {
		return Status{}, err
	}
	defer unlock()
	if in.LockAccount != nil {
		if err := in.LockAccount(); err != nil {
			return Status{}, err
		}
	}
	st, err := runLocked(ctx, in, acc)
	if adjust != nil {
		st = adjust(st, err)
	}
	return st, writeStatus(ctx, in.Ledger, st, err)
}

// statusWriteError is a failed write of the status; RunOrdered never suppresses it.
type statusWriteError struct{ err error }

func (e *statusWriteError) Error() string { return "write status: " + e.err.Error() }
func (e *statusWriteError) Unwrap() error { return e.err }

// writeStatus writes st to l if l is a StatusWriter and st is a status of this run: applied, partial or refused. A run
// that failed before it had a status (the zero Status), and an applied status that came with an error (the commit or a
// provisioning step failed, so it is not what is in force), write nothing. It returns err, joined with the error of
// the write if that failed.
func writeStatus(ctx context.Context, l Ledger, st Status, err error) error {
	sw, ok := l.(StatusWriter)
	if !ok || st.State == "" || (err != nil && st.State == StateApplied) {
		return err
	}
	if werr := sw.WriteStatus(ctx, st); werr != nil {
		return errors.Join(err, &statusWriteError{werr})
	}
	return err
}

// SignerKeys is optionally implemented by a Signer that can read the signing keys the account JWT keeps beside the
// target's own: other owners' scoped keys (Kept, for the generation being applied), mash's plain keys (Plain) and
// another tool's scoped keys (Foreign). Run fills the RunInput lists the caller left nil from it.
type SignerKeys interface {
	Kept(ctx context.Context, generation uint64) (map[string]string, error)
	Plain(ctx context.Context) ([]string, error)
	Foreign(ctx context.Context) (map[string]string, error)
}

// fillSigners returns in with KeptSigners, PlainSigners and ForeignSigners read from in.Signer (when it implements
// SignerKeys) for each the caller left nil. A list the caller set, even empty and non-nil, is kept. in is a copy, so
// the caller's RunInput is not modified. A read error is returned wrapped; nothing has been pushed yet.
func fillSigners(ctx context.Context, in RunInput, generation uint64) (RunInput, error) {
	sk, ok := in.Signer.(SignerKeys)
	if !ok {
		return in, nil
	}
	var err error
	if in.KeptSigners == nil {
		if in.KeptSigners, err = sk.Kept(ctx, generation); err != nil {
			return in, fmt.Errorf("read the kept signing keys for generation %d: %w", generation, err)
		}
	}
	if in.PlainSigners == nil {
		if in.PlainSigners, err = sk.Plain(ctx); err != nil {
			return in, fmt.Errorf("read the plain signing keys: %w", err)
		}
	}
	if in.ForeignSigners == nil {
		if in.ForeignSigners, err = sk.Foreign(ctx); err != nil {
			return in, fmt.Errorf("read the foreign signing keys: %w", err)
		}
	}
	return in, nil
}

// runLocked is the body of a run; the caller holds the ledger lease.
func runLocked(ctx context.Context, in RunInput, acc *Accepted) (Status, error) {
	if in.Signer == nil {
		return Status{}, ErrNoSigner
	}
	if len(in.Trust.Issuers()) == 0 {
		return Status{}, ErrNoTrust
	}
	base, err := in.Ledger.InForce()
	if err != nil {
		return Status{}, err
	}
	if base.Generation == 0 {
		if in.Previous != nil {
			return Status{}, fmt.Errorf("%w: nothing is in force but a previous was given", ErrPreviousMismatch)
		}
	} else if in.Previous == nil {
		return Status{}, fmt.Errorf("%w: generation %d is in force and no previous was given", ErrPreviousMismatch, base.Generation)
	} else if d := listset.DigestCompiled(in.Previous); d != base.Signed {
		return Status{}, fmt.Errorf("%w: the previous does not digest to what generation %d signed", ErrPreviousMismatch, base.Generation)
	}
	dl, hasDetail := in.Ledger.(DetailLedger)
	var prevJWT string
	if hasDetail && base.Generation > 0 {
		if prevJWT, err = dl.InForceJWT(); err != nil {
			return Status{}, err
		}
	}
	rec, compiled, err := listset.Accept(base, in.ListSet, in.Received)
	if err != nil {
		var ve *listset.ValidationError
		var ce *listset.CheckError
		var ue *listset.UnchangedError
		st := newStatus(listset.Record{}, StateRefused, in.Now)
		switch {
		case errors.As(err, &ue):
			st.Refusals = []listset.Refusal{{Stage: StageUnchanged, Reason: fmt.Sprintf("same content as generation %d in force; nothing to apply", ue.InForce)}}
		case errors.As(err, &ve):
			st.Refusals = refusals("validate", ve.Problems)
		case errors.As(err, &ce):
			st.Refusals = refusals("check", ce.Problems)
		default:
			return Status{}, err
		}
		return st, nil
	}

	if in, err = fillSigners(ctx, in, rec.Generation); err != nil {
		return Status{}, err
	}

	if ps := listset.SizeCheck(compiled, baseRevocations(ctx, in.Signer, prevJWT), in.ServerLimits); len(ps) > 0 {
		st := newStatus(listset.Record{}, StateRefused, in.Now)
		st.Refusals = refusals("size", ps)
		return st, nil
	}

	pend, hasPend, err := in.Ledger.Pending()
	if err != nil {
		return Status{}, err
	}
	if hasPend && pend.Generation != base.Generation+1 { // left over from a generation that has since been committed
		if err := in.Ledger.ClearPending(); err != nil {
			return Status{}, err
		}
		hasPend = false
	}
	if in.ExpectPending != nil {
		want := *in.ExpectPending
		switch {
		case !hasPend:
			return Status{}, fmt.Errorf("%w: generation %d was pending, now none is", ErrPendingChanged, want.Generation)
		case pend != want && pend.Generation == want.Generation:
			return Status{}, fmt.Errorf("%w: generation %d was pending, now another submission of it", ErrPendingChanged, want.Generation)
		case pend != want:
			return Status{}, fmt.Errorf("%w: generation %d was pending, now generation %d", ErrPendingChanged, want.Generation, pend.Generation)
		}
	}
	if hasPend && pend.Content != rec.Content {
		return Status{}, fmt.Errorf("%w: generation %d is pending, not this content", ErrPendingGeneration, pend.Generation)
	}
	if in.Signers == nil {
		st := newStatus(rec, StatePartial, in.Now)
		st.Failing = []Failure{{Check: CheckGeneration, Detail: NoSignersDetail}}
		return st, nil
	}

	frozen := cloneCompiled(compiled)
	signCopy := cloneCompiled(frozen)
	tok, err := in.Signer.Sign(rec, signCopy)
	var over *listset.OverCapError
	if errors.As(err, &over) {
		return Status{}, fmt.Errorf("%w: %d bytes, limit %d", ErrAccountJWTTooLarge, over.Bytes, policy.AccountJWTLimit)
	}
	if err != nil {
		return Status{}, fmt.Errorf("sign generation %d: %w", rec.Generation, err)
	}
	if mb, ok := in.Signer.(MixedBase); ok && mb.Mixed() && !(hasPend && rec.Generation == pend.Generation) {
		return Status{}, fmt.Errorf("the servers hold different generations (the one in force and the pending one): only finishing the pending generation writes, so generation %d is not pushed: nothing was pushed", rec.Generation)
	}
	if len(tok) > policy.AccountJWTLimit {
		return Status{}, fmt.Errorf("%w: %d bytes, limit %d", ErrAccountJWTTooLarge, len(tok), policy.AccountJWTLimit)
	}
	// The size check above counted an earlier read of the record: the signed token is what the servers must take.
	if ps := listset.CheckSignedAccountWrite(frozen.Owner, tok, len(frozen.Endpoints), revocationCount(tok), in.ServerLimits); len(ps) > 0 {
		st := newStatus(listset.Record{}, StateRefused, in.Now)
		st.Refusals = refusals("size", ps)
		return st, nil
	}
	if listset.DigestCompiled(signCopy) != rec.Signed || listset.DigestCompiled(frozen) != rec.Signed {
		return Status{}, ErrSignedMismatch
	}
	expect, err := NewExpect(in.Previous, frozen)
	if err != nil {
		return Status{}, err
	}
	if acc != nil {
		*acc = Accepted{Record: rec, Compiled: frozen, Expect: expect}
	}
	if g, ok := GenerationOf(tok, []Candidate{{Generation: rec.Generation, Compiled: frozen, Signers: in.Signers, Kept: in.KeptSigners, Foreign: in.ForeignSigners, Plain: in.PlainSigners, RequiredPlain: in.RequiredPlainSigners}}); !ok || g != rec.Generation {
		return Status{}, fmt.Errorf("%w: the account JWT does not carry generation %d", ErrSignedMismatch, rec.Generation)
	}
	// A retry of the pending content keeps every revocation the earlier attempt pushed, as well as those in force.
	var pendJWT string
	if pl, ok := in.Ledger.(PendingJWTLedger); ok && hasPend {
		if pendJWT, err = pl.PendingJWT(); err != nil {
			return Status{}, err
		}
	}
	// An earlier run may have pushed or revoked and died before its pending record was written (an interrupted
	// revocation that reached some servers): the JWTs the servers hold are the ground truth, so every revocation on any
	// server is kept too, on every run. Read once, before the fence and the first push. A failed read or an incomplete
	// server set refuses the run before anything is pushed.
	serverJWTs, err := serverRevocationJWTs(ctx, in)
	if err != nil {
		return Status{}, err
	}
	// Read under the account lock, like the servers' records, so that no revocation of mash's is made in between.
	own, err := ReadOwnKeys(ctx, in.Issued)
	if err != nil {
		return Status{}, err // nothing was pushed
	}
	keeps := func(target string) error {
		if err := KeepsRevocations(prevJWT, hasDetail && base.Generation > 0, target, own); err != nil {
			return err
		}
		for _, sj := range serverJWTs {
			if err := KeepsRevocations(sj, true, target, own); err != nil {
				return fmt.Errorf("%w (the revocations a server holds)", err)
			}
		}
		if pendJWT != "" {
			if err := KeepsRevocations(pendJWT, true, target, own); err != nil {
				return fmt.Errorf("%w (the pending attempt's revocations)", err)
			}
		}
		tc, err := jwt.DecodeAccountClaims(target)
		if err != nil {
			return fmt.Errorf("%w: the account JWT does not decode: %w", ErrSignedMismatch, err)
		}
		if lost := own.Unrevoked(tc); len(lost) > 0 {
			return fmt.Errorf("%w: %s", ErrRevocationsLost, strings.Join(lost, ", "))
		}
		return nil
	}
	if err := keeps(tok); err != nil {
		return Status{}, err
	}
	checkSize := func(jwt string) error {
		if cs, ok := in.Ledger.(CommitSizeChecker); ok && hasDetail {
			return cs.CheckCommitSize(rec, jwt, in.ListSet, in.Received)
		}
		return nil
	}
	if err := checkSize(tok); err != nil {
		return Status{}, err // nothing was pushed
	}
	if err := apply.CheckBeforePush(tok, in.Account, in.Trust); err != nil {
		return Status{}, err // nothing was pushed
	}
	if in.OpenWitnesses != nil {
		if in.Witnesses, err = in.OpenWitnesses(ctx, in.Previous, frozen, expect); err != nil {
			return Status{}, fmt.Errorf("open witnesses: %w", err)
		}
	}
	setPending := func(jwt string) error {
		if pl, ok := in.Ledger.(PendingListSetLedger); ok {
			if hasPend {
				// A retry keeps the stored list set and received bytes: only the JWT is updated, so the retry's
				// (possibly larger) received bytes cannot fail the size check after the servers were pushed.
				if sls, srcv, sok, err := pl.PendingListSet(); err != nil {
					return err
				} else if sok {
					return pl.SetPendingDetail(pend, jwt, sls, srcv)
				}
			}
			return pl.SetPendingDetail(rec, jwt, in.ListSet, in.Received)
		}
		if pl, ok := in.Ledger.(PendingJWTLedger); ok {
			return pl.SetPendingJWT(rec, jwt)
		}
		return in.Ledger.SetPending(rec)
	}

	gi := GateInput{
		Cluster: in.Cluster, Prober: in.Prober, Witnesses: in.Witnesses, Account: in.Account, Inventory: in.Inventory,
		Record: rec, Compiled: frozen, Expect: expect, Signers: in.Signers, KeptSigners: in.KeptSigners, ForeignSigners: in.ForeignSigners, PlainSigners: in.PlainSigners, RequiredPlainSigners: in.RequiredPlainSigners, TargetJWT: tok, Now: in.Now,
	}
	if in.Previous != nil {
		gi.Previous = &Candidate{Generation: base.Generation, Compiled: in.Previous, Signers: in.PreviousSigners, Kept: in.KeptSigners, Foreign: in.ForeignSigners, Plain: in.PlainSigners, RequiredPlain: in.RequiredPlainSigners}
	}
	if in.OnStatus != nil {
		in.OnStatus(newStatus(rec, StateApplying, in.Now))
	}
	ctx = withBeforeWrite(ctx, in.BeforeWrite)
	if err := CheckBeforeWrite(ctx, FencePush); err != nil {
		return Status{}, err // nothing was pushed
	}
	var from string // the applied record the target was built from
	br, hasBase := in.Signer.(BaseReader)
	if hasBase {
		from = br.SignedFrom()
		now, lost, err := br.ReadBeforePush(ctx, tok)
		if err != nil {
			return Status{}, fmt.Errorf("read the account record again before the push: %w (nothing was pushed)", err)
		}
		if now != from {
			ids := RecordIDs(from, now)
			return Status{}, fmt.Errorf("the account record changed after the plan was made (built from %s, the servers apply %s now): nothing was pushed; run again",
				ids[0], ids[1])
		}
		if lost != "" {
			return Status{}, &LostRevocationError{Key: lost}
		}
	}
	// The generation is pending from before the first push, so a crash at any later point leaves it pending with at
	// least the target. A retry keeps the JWT already stored with an existing pending record.
	if !hasPend {
		if err := setPending(tok); err != nil {
			return Status{}, fmt.Errorf("record generation %d as pending before pushing it: %w", rec.Generation, err)
		}
	}
	var log pushLog
	pushed(ctx, gi, tok, &log)
	st, err := converge(ctx, gi, tok, &log, br)
	if err == nil && st.State == StateApplied {
		// Holding the target is not enough: every server must have acknowledged it.
		for _, sv := range st.Servers {
			if !log.acked[sv.Server] {
				st.Failing = append(st.Failing, Failure{Server: sv.Server, Check: CheckPush, Detail: "did not acknowledge the push of the target with OK"})
			}
		}
		if len(st.Failing) > 0 {
			sortFailures(st.Failing)
			st.State, st.InForce = StatePartial, false
		}
	}
	if err == nil && st.State == StateApplied {
		// Every server acknowledged and the gate passed. The push reply proves nothing: ask each server which
		// account record it applies (REQ-011), those that took a push and are gone since included.
		set, serr := in.Cluster.Servers(ctx)
		if serr == nil && !set.Complete(in.Inventory) {
			serr = errors.New(set.Why(in.Inventory))
		}
		var wp WriteProof
		if serr == nil {
			wp, serr = ProveWrite(ctx, in.Cluster, in.Account, tok, toProve(log.to, set.Servers, log.unlisted), in.Trust)
		}
		if serr == nil {
			st.Proof = &Proof{ByApplied: slices.Clone(wp.ByApplied), ByStored: slices.Clone(wp.ByStored)}
		}
		if serr != nil {
			st.Failing = append(st.Failing, Failure{Check: CheckProof, Detail: "the write could not be proved: " + serr.Error()})
		} else if !wp.All() {
			for srv, why := range wp.NotProved {
				st.Failing = append(st.Failing, Failure{Server: srv, Check: CheckProof, Detail: why})
			}
			if len(wp.NotProved) == 0 {
				st.Failing = append(st.Failing, Failure{Check: CheckProof, Detail: "no server was proved to apply the record"})
			}
		}
		if serr != nil || !wp.All() {
			sortFailures(st.Failing)
			st.State, st.InForce = StatePartial, false
		}
	}
	if err != nil || st.State != StateApplied {
		// The target was pushed. Unless every server is back on the previous generation it may be visible, so it is
		// pending: only a resubmission of the same content may follow.
		perr := setPending(tok)
		if err == nil && hasBase && allAcked(log.acked) && !log.unmatched {
			if st.Rejected = rejected(ctx, in, tok, from, log.to); st.Rejected != nil {
				// The committed generation as show judges it (HoldsCommitted), the pending one by its exact record.
				if pendJWT != "" && from == pendJWT {
					g := pend.Generation
					st.Rejected.KeptGeneration = &g
				} else if ok, _ := HoldsCommitted(from, prevJWT, own); ok && base.Generation > 0 {
					g := base.Generation
					st.Rejected.KeptGeneration = &g
				}
			}
		}
		if err == nil {
			err = perr
		}
		return withFence(st, err), err
	}
	if in.BeforeCommit != nil {
		if err := in.BeforeCommit(ctx, Accepted{Record: rec, Compiled: frozen, Expect: expect}, st); err != nil {
			// The target is on the servers and not committed: pending, so only the same content may follow, and it
			// is not in force.
			st.State, st.InForce = StatePartial, false
			st.Failing = append(slices.Clone(st.Failing), Failure{Check: CheckProvision, Detail: err.Error()})
			sortFailures(st.Failing)
			bc := &beforeCommitError{err: err}
			if perr := setPending(tok); perr != nil {
				bc.err = errors.Join(err, perr)
			} else {
				bc.pending = true
			}
			return withFence(st, err), fmt.Errorf("before committing generation %d: %w", rec.Generation, bc)
		}
	}
	if ferr := CheckBeforeWrite(ctx, FenceCommit); ferr != nil {
		// The target is on the servers and not committed: pending, so a later run finishes it forward.
		if perr := setPending(tok); perr != nil {
			ferr = errors.Join(ferr, perr)
		}
		return withFence(st, ferr), fmt.Errorf("before committing generation %d: %w", rec.Generation, ferr)
	}
	var cerr error
	if hasDetail {
		ls := in.ListSet
		cerr = dl.CompareAndCommitDetail(base.Generation, rec, InForceDetail{JWT: tok, ListSet: &ls, Received: in.Received})
	} else {
		cerr = in.Ledger.CompareAndCommit(base.Generation, rec)
	}
	if err := cerr; err != nil {
		return st, fmt.Errorf("commit generation %d: %w", rec.Generation, err)
	}
	if err := in.Ledger.ClearPending(); err != nil {
		return st, fmt.Errorf("clear pending after committing generation %d: %w", rec.Generation, err)
	}
	return st, nil
}

// allAcked reports whether every server a push went to answered OK (see pushed).
func allAcked(acked map[string]bool) bool {
	for _, ok := range acked {
		if !ok {
			return false
		}
	}
	return len(acked) > 0
}

// rejected is the per-server result of a push that no server applied (apply.KeptPrevious, from one proof); nil when that
// proof does not show it or cannot be had. It judges the servers the push went to and those there are now: one that
// took the push and is gone since does not answer, and is not made up for by another in its place.
func rejected(ctx context.Context, in RunInput, tok, from string, to []apply.ServerRef) *PartialWriteError {
	set, err := in.Cluster.Servers(ctx)
	if err != nil || !set.Complete(in.Inventory) {
		return nil
	}
	wp, err := ProveWrite(ctx, in.Cluster, in.Account, tok, toProve(to, set.Servers, nil), in.Trust)
	if err != nil || !apply.KeptPrevious(wp, from) {
		return nil
	}
	pe := partialOf(wp)
	pe.KeptPrevious = true
	return pe
}

// beforeCommitError is a failed BeforeCommit hook. pending is true only when the generation was recorded as pending.
type beforeCommitError struct {
	err     error
	pending bool
}

func (e *beforeCommitError) Error() string { return e.err.Error() }
func (e *beforeCommitError) Unwrap() error { return e.err }

// ServerRevocationJWTs is serverRevocationJWTs for a caller that is not Run (the first-list-set reconcile): the
// non-empty account JWTs of every server, failing closed.
func ServerRevocationJWTs(ctx context.Context, c Cluster, account string, inventory int) ([]string, error) {
	return serverRevocationJWTs(ctx, RunInput{Cluster: c, Account: account, Inventory: inventory})
}

// serverRevocationJWTs reads the account JWT of every server and returns the non-empty ones, so a retry can keep
// every revocation any server holds. It fails closed: an error reading the server set or the JWTs, an incomplete
// server set, a server missing from the answer or a JWT that does not decode is an error wrapping ErrSignedMismatch.
func serverRevocationJWTs(ctx context.Context, in RunInput) ([]string, error) {
	set, err := in.Cluster.Servers(ctx)
	if err != nil {
		return nil, fmt.Errorf("%w: read the server set before pushing: %w", ErrSignedMismatch, err)
	}
	if !set.Complete(in.Inventory) {
		return nil, fmt.Errorf("%w: the server set is incomplete, so the revocations on the servers cannot be read: %s", ErrSignedMismatch, set.Why(in.Inventory))
	}
	jwts, err := in.Cluster.AccountJWTs(ctx, in.Account)
	if err != nil {
		return nil, fmt.Errorf("%w: read the servers' account JWTs before pushing: %w", ErrSignedMismatch, err)
	}
	var out []string
	for _, n := range slices.Sorted(slices.Values(set.Names)) {
		tok, ok := jwts[n]
		if !ok {
			return nil, fmt.Errorf("%w: no account JWT was read from server %s", ErrSignedMismatch, n)
		}
		if tok == "" {
			continue
		}
		if _, derr := jwt.DecodeAccountClaims(tok); derr != nil {
			return nil, fmt.Errorf("%w: the account JWT of server %s does not decode: %w", ErrSignedMismatch, n, derr)
		}
		out = append(out, tok)
	}
	return out, nil
}

// KeepsRevocations is the check Run makes before it pushes: target must revoke every key of own (mash's keys; nil:
// every key) that the account JWT prev revokes, each at a time no earlier than in prev, so a later generation cannot
// restore an old key. tracked says a generation is in force and the ledger stores its JWT; an empty prev then fails
// closed. It returns an error wrapping ErrSignedMismatch naming the keys that are missing or lowered.
func KeepsRevocations(prev string, tracked bool, target string, own OwnKeys) error {
	if !tracked {
		return nil
	}
	if prev == "" {
		return fmt.Errorf("%w: the ledger stores no account JWT for the generation in force, so its revocations cannot be kept", ErrSignedMismatch)
	}
	pc, err := jwt.DecodeAccountClaims(prev)
	if err != nil {
		return fmt.Errorf("%w: the stored account JWT does not decode: %w", ErrSignedMismatch, err)
	}
	tc, err := jwt.DecodeAccountClaims(target)
	if err != nil {
		return fmt.Errorf("%w: the account JWT does not decode: %w", ErrSignedMismatch, err)
	}
	missing := own.Lost(tc, pc)
	if len(missing) > 0 {
		return fmt.Errorf("%w: %s", ErrRevocationsLost, strings.Join(missing, ", "))
	}
	return nil
}

// StageUnchanged is the refusal stage of a list set whose content is the content in force (ADR 0119).
const StageUnchanged = "unchanged"

func refusals(stage string, ps []listset.Problem) []listset.Refusal {
	out := make([]listset.Refusal, 0, len(ps))
	for _, p := range ps {
		out = append(out, listset.Refusal{Stage: stage, Entry: p.Entry, Reason: p.Reason})
	}
	return out
}

// cloneCompiled deep-copies c.
func cloneCompiled(c *listset.Compiled) *listset.Compiled {
	out := &listset.Compiled{Owner: c.Owner}
	for _, t := range c.Endpoints {
		p := t.Permissions
		p.Pub.Allow, p.Pub.Deny = slices.Clone(p.Pub.Allow), slices.Clone(p.Pub.Deny)
		p.Sub.Allow, p.Sub.Deny = slices.Clone(p.Sub.Allow), slices.Clone(p.Sub.Deny)
		if p.Resp != nil {
			r := *p.Resp
			p.Resp = &r
		}
		out.Endpoints = append(out.Endpoints, listset.EndpointTemplate{Sender: t.Sender, Name: t.Name, Permissions: p})
	}
	return out
}

// FenceError is the error of a protected write that the BeforeWrite hook refused. What is the step label ("push",
// "provision", or "commit"); Err is the hook's error. It wraps Err, so errors.Is matches it.
type FenceError struct {
	What string
	Err  error
}

func (e *FenceError) Error() string { return "fenced before " + e.What + ": " + e.Err.Error() }
func (e *FenceError) Unwrap() error { return e.Err }

type beforeWriteKey struct{}

// withBeforeWrite returns ctx carrying fn, so the code that writes deep inside a run (the forward finish) asks it first. A nil fn returns ctx.
func withBeforeWrite(ctx context.Context, fn func(ctx context.Context, what string) error) context.Context {
	if fn == nil {
		return ctx
	}
	return context.WithValue(ctx, beforeWriteKey{}, fn)
}

// CheckBeforeWrite calls the RunInput.BeforeWrite hook of the run ctx belongs to with what, and returns its refusal
// as a *FenceError; it is nil when there is no hook or the hook allows the write.
func CheckBeforeWrite(ctx context.Context, what string) error {
	fn, _ := ctx.Value(beforeWriteKey{}).(func(context.Context, string) error)
	if fn == nil {
		return nil
	}
	if err := fn(ctx, what); err != nil {
		var fe *FenceError
		if errors.As(err, &fe) {
			return err
		}
		return &FenceError{What: what, Err: err}
	}
	return nil
}

// withFence returns st with a CheckFence failure for err, when err is a refusal of the hook and st does not name one
// yet; the state is then partial and not in force. Any other err leaves st as it is.
func withFence(st Status, err error) Status {
	var fe *FenceError
	if !errors.As(err, &fe) {
		return st
	}
	for _, f := range st.Failing {
		if f.Check == CheckFence {
			return st
		}
	}
	st.Failing = append(slices.Clone(st.Failing), Failure{Check: CheckFence, Detail: "refused before " + fe.What + ": " + fe.Err.Error()})
	sortFailures(st.Failing)
	st.State, st.InForce = StatePartial, false
	return st
}

// revocationCount is the number of revocation entries in the account JWT tok; 0 when it is empty or does not decode.
// The target keeps them all, so they count against the size the target must fit.
func revocationCount(tok string) int {
	if tok == "" {
		return 0
	}
	c, err := jwt.DecodeAccountClaims(tok)
	if err != nil {
		return 0
	}
	return len(c.Revocations)
}

// baseRevocations is the number of revocations the target will carry: those of the record the servers apply now, from
// which a BaseReader builds it. Another tenant may have changed its own since the commit (#2739). Where that record
// cannot be read (the signer reads none, the servers do not agree) it is that of committed, the JWT in force.
func baseRevocations(ctx context.Context, s Signer, committed string) int {
	if br, ok := s.(BaseReader); ok {
		if now, err := br.AppliedNow(ctx); err == nil && now != "" {
			return revocationCount(now)
		}
	}
	return revocationCount(committed)
}
