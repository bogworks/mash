package policyapply

import (
	"context"
	"errors"
	"fmt"
	"maps"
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

// ErrPendingGeneration is returned by Run when a generation is pending and the submission is not that same content.
// A pending generation is one whose JWT was pushed but did not pass the gate and was not rolled back, so it may still
// be visible on servers. The operator resolves it by resubmitting the same list set: Run pushes and gates again and,
// when applied, commits it and clears the pending record. Rolling back is Converge's work, which clears the record when
// every server is back on the previous generation; this change offers no other way out.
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

// PreviousClaims is what SignPrevious is given about the generation in force.
type PreviousClaims struct {
	// JWT is the previous signed account JWT in force: the one the ledger stored when that generation was committed.
	JWT string
	// RevokeAt, when a key has an entry, is the time its revocation is stamped at when that is later than now;
	// otherwise (no entry, or an earlier time) the revocation is stamped now. A reconcile plan sets it, because a
	// connected credential issued in the future must be revoked at or after its issue time.
	RevokeAt map[string]time.Time
}

// Signer signs account JWTs. Signing is the caller's: Run never holds a key.
type Signer interface {
	// Sign builds the target account JWT for rec from c (its own copy).
	Sign(rec listset.Record, c *listset.Compiled) (accountJWT string, err error)
	// SignPrevious re-signs the previous generation's account JWT (prev, the one in force) with every key in revoked
	// also revoked, with the same keys. It must not read the servers.
	SignPrevious(prev PreviousClaims, revoked []string) (accountJWT string, err error)
}

// PushChecker is an optional interface of a Signer. Run calls CheckBeforePush(ctx, tok) once, immediately before the
// first push of the target tok that Sign built, and pushes nothing if it fails: the compare before push (the Signer
// reads the account JWT the servers hold again and refuses when it is not the one tok was built from). Converge's
// re-push of an already pushed target and the rollback push do not call it. A Signer that does not implement it is
// pushed as before.
type PushChecker interface {
	CheckBeforePush(ctx context.Context, tok string) error
}

// OtherKeys are the signing keys, other than the signing owner's, of the account JWT a token was built from. They are
// the fields of Candidate (Kept, Foreign, Plain) that the generation read needs to recognise that token.
type OtherKeys struct {
	// Kept is the scoped signing keys of other owners (group -> public key).
	Kept map[string]string
	// Foreign is another tool's scoped signing keys (public key -> ScopeKey).
	Foreign map[string]string
	// Plain is the plain (unscoped) signing keys.
	Plain []string
}

// SignerKeys is an optional interface of a Signer: the signing keys, other than this owner's, of the account JWT tok
// was built from. Run calls it with the token Sign returned and uses the lists for every one of RunInput.KeptSigners,
// ForeignSigners and PlainSigners that the caller left nil, so the lists describe exactly the JWT that was signed.
type SignerKeys interface {
	KeysOf(tok string) (OtherKeys, error)
}

// SignerFuncs adapts two functions to a Signer. A nil function fails with an error when called.
type SignerFuncs struct {
	SignFn         func(rec listset.Record, c *listset.Compiled) (string, error)
	SignPreviousFn func(prev PreviousClaims, revoked []string) (string, error)
}

// Sign implements Signer.
func (s SignerFuncs) Sign(rec listset.Record, c *listset.Compiled) (string, error) {
	if s.SignFn == nil {
		return "", errors.New("SignerFuncs: no SignFn")
	}
	return s.SignFn(rec, c)
}

// SignPrevious implements Signer.
func (s SignerFuncs) SignPrevious(prev PreviousClaims, revoked []string) (string, error) {
	if s.SignPreviousFn == nil {
		return "", errors.New("SignerFuncs: no SignPreviousFn")
	}
	return s.SignPreviousFn(prev, revoked)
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
	// Pending returns the pending generation: pushed, not applied, not rolled back. ok is false when none.
	Pending() (rec listset.Record, ok bool, err error)
	// SetPending records rec as pending, replacing any other.
	SetPending(rec listset.Record) error
	// ClearPending removes the pending record.
	ClearPending() error
	// ClearPendingIf removes the pending record only when it is still rec with the JWT jwt stored for it (the pair a
	// run wrote with SetPendingJWT), and does nothing, returning nil, when another record or JWT is pending or none.
	// A ledger that holds a lease refuses it without the lease (ErrLeaseLost), like a status write.
	ClearPendingIf(rec listset.Record, jwt string) error
}

// InForceDetail is what a DetailLedger keeps next to the record in force: the signed account JWT that was pushed for
// it and the list set it was accepted from. A zero value means none is stored.
type InForceDetail struct {
	// JWT is the signed account JWT pushed for the generation in force.
	JWT string
	// ListSet is the list set of the generation in force; nil when not stored.
	ListSet *listset.ListSet
}

// DetailLedger is a Ledger that also keeps the signed JWT and the list set of the generation in force. Run uses it,
// when the ledger is one, to commit them with the record and to read the JWT in force for a rollback (it is what
// PreviousClaims carries); Apply reads the list set to compile the previous generation. A ledger that is not one
// cannot roll back: Run reports a rollback failure, as for nothing in force. MemLedger and KVLedger are.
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

// CommitSizeChecker is a Ledger that can tell, before anything is pushed, whether the value its commit would write
// fits its limit. Run uses it, when the ledger is one, so that a commit that could never be recorded is refused with
// an error wrapping ErrValueTooLarge before the target is on the servers. KVLedger is one.
type CommitSizeChecker interface {
	// CheckCommitSize returns an error when committing rec with jwt as the JWT in force and ls as its list set would
	// write a value over the ledger's limit. It writes nothing.
	CheckCommitSize(rec listset.Record, jwt string, ls listset.ListSet) error
}

// RollbackLedger is a DetailLedger that can record a confirmed rollback: every server is back on the previous
// generation, holding the rollback JWT. Run uses it, when the ledger is one, instead of ClearPending after a
// rollback. MemLedger and KVLedger are.
type RollbackLedger interface {
	DetailLedger
	// CommitRollback stores jwt as the JWT in force, leaving the record in force and its list set unchanged, and
	// clears the pending record, in one write where the store allows.
	CommitRollback(jwt string) error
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
		l.pendJWT = ""
	}
	l.pending, l.hasPend = rec, true
	return nil
}

// SetPendingJWT implements PendingJWTLedger.
func (l *MemLedger) SetPendingJWT(rec listset.Record, jwt string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.pending, l.hasPend, l.pendJWT = rec, true, jwt
	return nil
}

// PendingJWT implements PendingJWTLedger.
func (l *MemLedger) PendingJWT() (string, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.pendJWT, nil
}

// CommitRollback implements RollbackLedger.
func (l *MemLedger) CommitRollback(jwt string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.detail.JWT = jwt
	l.pending, l.hasPend, l.pendJWT = listset.Record{}, false, ""
	return nil
}

// ClearPending implements Ledger.
func (l *MemLedger) ClearPending() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.pending, l.hasPend, l.pendJWT = listset.Record{}, false, ""
	return nil
}

// ClearPendingIf implements Ledger.
func (l *MemLedger) ClearPendingIf(rec listset.Record, jwt string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.hasPend && l.pending == rec && l.pendJWT == jwt {
		l.pending, l.hasPend, l.pendJWT = listset.Record{}, false, ""
	}
	return nil
}

// Converge gates the target and, when servers do not all hold it, finishes the push: it pushes targetJWT again. If
// the push fails or some server still lacks the target it pushes the previous generation so every server is back on
// one generation, and gates again. It never rolls back when every server already holds the target but a check fails:
// that is one generation, reported partial with the failures.
//
// signPrevious builds the rollback JWT. It is called only when a rollback is needed, with in.Expect.RevokedKeys (every
// key the change revokes, sorted and unique), and must return the previous generation's account JWT with every one of
// them revoked: a revocation is never lowered or removed. Before anything is pushed Converge decodes the result and
// checks that it carries the previous generation and every key in the list. If it does not, or signPrevious fails, the
// rollback is not pushed and a rollback failure is added (fail closed: the servers stay as they are, partial, nothing
// in force). The returned Status is the final gate result; it is applied only if the target is.
func Converge(ctx context.Context, in GateInput, targetJWT string, signPrevious func(revoked []string) (accountJWT string, err error)) (Status, error) {
	st, _, err := converge(ctx, in, targetJWT, signPrevious, map[string]bool{})
	return st, err
}

// converge is Converge that also returns the rollback JWT it pushed ("" when none was pushed), and records in acked
// each server that acknowledged a push of the target with OK.
func converge(ctx context.Context, in GateInput, targetJWT string, signPrevious func(revoked []string) (accountJWT string, err error), acked map[string]bool) (Status, string, error) {
	st, err := Gate(ctx, in)
	if err != nil || st.State == StateApplied || onTarget(st, in.Record.Generation) {
		return st, "", err
	}
	if ferr := CheckBeforeWrite(ctx, FencePush); ferr != nil {
		return withFence(st, ferr), "", ferr
	}
	if pushed(ctx, in, targetJWT, acked) {
		if st, err = Gate(ctx, in); err != nil || st.State == StateApplied || onTarget(st, in.Record.Generation) {
			return st, "", err
		}
	}
	failRollback := func(detail string) (Status, string, error) {
		st.Failing = append(st.Failing, Failure{Check: CheckRollback, Detail: detail})
		sortFailures(st.Failing)
		return st, "", nil
	}
	if signPrevious == nil || in.Previous == nil {
		return failRollback("servers hold different generations and there is no previous generation to push back")
	}
	// The target JWT may carry revocations beyond the run's list (the keys AfterPush revoked): the rollback keeps those too.
	keep := in.Expect.RevokedKeys
	if tc, terr := jwt.DecodeAccountClaims(targetJWT); terr == nil {
		keep = slices.Concat(keep, slices.Collect(maps.Keys(tc.Revocations)))
	}
	revoked := slices.Compact(slices.Sorted(slices.Values(keep)))
	prevTok, err := signPrevious(slices.Clone(revoked))
	if err != nil {
		return failRollback(fmt.Sprintf("servers hold different generations and the previous generation could not be signed: %v", err))
	}
	if len(prevTok) > policy.AccountJWTLimit {
		return failRollback(fmt.Sprintf("rollback JWT is %d bytes, over the limit of %d, not pushed", len(prevTok), policy.AccountJWTLimit))
	}
	claims, derr := jwt.DecodeAccountClaims(prevTok)
	if derr != nil {
		return failRollback(fmt.Sprintf("rollback JWT does not decode, not pushed: %v", derr))
	}
	if g, ok := generationOfClaims(claims, []Candidate{{Generation: in.Previous.Generation, Compiled: in.Previous.Compiled, Kept: in.Previous.Kept, Foreign: in.Previous.Foreign, Plain: in.Previous.Plain, RequiredPlain: in.Previous.RequiredPlain}}); !ok || g != in.Previous.Generation {
		return failRollback(fmt.Sprintf("rollback JWT does not carry generation %d, not pushed", in.Previous.Generation))
	}
	var missing []string
	for _, k := range revoked {
		if _, has := claims.Revocations[k]; !has {
			missing = append(missing, k)
		}
	}
	if len(missing) > 0 {
		return failRollback("rollback JWT would un-revoke keys, not pushed; missing revocations: " + strings.Join(missing, ", "))
	}
	// A revocation is never lowered: no key may be revoked at an earlier time than in the target JWT or in the JWT in force.
	if err := keepsRevocations(targetJWT, true, prevTok); err != nil {
		return failRollback("rollback JWT would lower a revocation of the target, not pushed: " + err.Error())
	}
	if in.PreviousJWT != "" {
		if err := keepsRevocations(in.PreviousJWT, true, prevTok); err != nil {
			return failRollback("rollback JWT would lower a revocation in force, not pushed: " + err.Error())
		}
	}
	// A server holding the rollback carries the previous generation plus extra revocations; GenerationOf needs the
	// candidate's own revocations to be a subset, so in.Previous still matches it. A failed push back shows in the gate below: servers keep the generations they hold.
	if ferr := CheckBeforeWrite(ctx, FenceRollback); ferr != nil {
		return withFence(st, ferr), "", ferr
	}
	pushed(ctx, in, prevTok, nil)
	gst, gerr := Gate(ctx, in)
	return gst, prevTok, gerr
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

// backOn says every server holds generation gen (the previous one): the push is rolled back everywhere.
func backOn(st Status, gen uint64) bool { return onTarget(st, gen) }

// pushed sends tok to every server and reports whether the push was acknowledged by all of them without error. Each
// server that answered OK is recorded in acked, when it is not nil.
func pushed(ctx context.Context, in GateInput, tok string, acked map[string]bool) bool {
	set, err := in.Cluster.Servers(ctx)
	if err != nil {
		return false
	}
	return pushTo(ctx, in.Cluster, set, tok, acked)
}

// pushTo sends tok to exactly the servers of set, which the caller has already discovered, and reports as pushed does.
func pushTo(ctx context.Context, cl Cluster, set apply.ServerSet, tok string, acked map[string]bool) bool {
	acks, err := cl.Push(ctx, tok, slices.Clone(set.Names))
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
		if acked != nil {
			acked[a.Server] = true
		}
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
	FenceRevoke    = "revoke"
	FenceProvision = "provision"
	FenceCommit    = "commit"
	FenceRollback  = "rollback"
)

// RunInput is one submission.
type RunInput struct {
	Cluster   Cluster
	Prober    Prober
	Witnesses Witnesses
	Ledger    Ledger
	Account   string
	Inventory int

	// ListSet and Received are the submission and the exact bytes it was decoded from.
	ListSet  listset.ListSet
	Received []byte
	// Previous is the Compiled of the generation in force (nil when none); PreviousRevoked are the keys it revokes.
	Previous        *listset.Compiled
	PreviousRevoked []string
	// Signer signs the target (Sign) and the rollback (SignPrevious). Required. Run calls SignPrevious only when a
	// rollback is needed, with the previous JWT in force from the ledger (see DetailLedger) and the union of
	// RevokedKeys and the keys AfterPush revoked (sorted, unique). Converge refuses to push a result that lacks the
	// previous generation or any of those keys. With no previous JWT stored the rollback fails closed.
	Signer Signer
	// RevokedKeys are the user public keys this change revokes.
	RevokedKeys []string
	// Signers are the expected scoped signing keys of the target, and PreviousSigners of the previous generation
	// (see Candidate.Signers). Signers is required: Run refuses a target without it.
	Signers         map[string]string
	PreviousSigners map[string]string
	// KeptSigners are the scoped signing keys of other owners (group -> public key) that stay in the account JWT of
	// the target, of the previous generation and of the rollback (see Candidate.Kept). When nil and the Signer
	// implements SignerKeys, they are filled from the account JWT the Signer built the target from; a value set here wins.
	KeptSigners map[string]string
	// ForeignSigners are another tool's scoped signing keys (public key -> ScopeKey) that the account JWT carries
	// unchanged (see Candidate.Foreign). When nil and the Signer implements SignerKeys, filled from its read.
	ForeignSigners map[string]string
	// PlainSigners are mash's own plain signing keys that may stand in the account JWT (see Candidate.Plain). When nil
	// and the Signer implements SignerKeys, filled from its read.
	PlainSigners []string
	// RequiredPlainSigners must be present and unscoped in the account JWT (see Candidate.RequiredPlain).
	RequiredPlainSigners []string
	// OldKeys are the public keys of each sender's credentials issued before this change (see GateInput.OldKeys).
	OldKeys map[string][]OldKey
	// OldKeysFn, if set, is called under the ledger lock, after the stale-base check and right before the gate is
	// built, and its result is merged over OldKeys (a sender it returns replaces that sender's entry). It reads the
	// inventory at the moment that counts: a credential recorded between a caller's early read and the lock is in it.
	OldKeysFn func(ctx context.Context) (map[string][]OldKey, error)
	// ServerLimits are the servers' size limits for listset.SizeCheck; nil means the defaults.
	ServerLimits []listset.ServerLimits
	Now          func() time.Time
	// AfterPush, if set, is called after the target is pushed and before the gate. It revokes keys (REQ-014: a
	// narrowed sender's old keys, a removed sender's keys) and reports them by sender address (the key "" is for keys
	// that belong to no sender). They are added to the gate's revoked keys, and each sender's keys are merged into
	// its old-key inventory (OldKeys), so a sender listed here needs no entry there; an address present with no keys
	// has an empty inventory. A sender in notConnected never showed a connection with its new key by the deadline: the Status lists it,
	// holds the state at partial and nothing is committed. See RotationsAfterPush.
	AfterPush func(ctx context.Context) (revoked map[string][]string, notConnected []string, finalJWT string, err error)
	// BeforeWrite, if set, is the fencing hook of a caller that holds a lock which could expire during a long run
	// (a lock on the account). It is called immediately before each protected write with its label:
	// FencePush ("push": the target account JWT push, and any re-push of it in Converge), FenceRevoke ("revoke":
	// each revocation push, made through the Revoker of RotationsAfterPush; a custom AfterPush calls
	// CheckBeforeWrite itself), FenceProvision ("provision": before Provisioner.CreateInbox and before
	// IssueCredential), FenceCommit ("commit": before the ledger commit) and FenceRollback ("rollback": before the
	// rollback push in Converge). If it returns an error the write is not made, nothing later is, and the run
	// returns an error wrapping a *FenceError (errors.Is matches the hook's error). Before the first push nothing
	// happened and the Status is empty. After the target was pushed the generation is pending, as for any other
	// post-push failure, and the Status is partial, not in force, with a CheckFence failure naming the step. The
	// status write is not gated: the ledger lease fences it. nil means no hook.
	BeforeWrite func(ctx context.Context, what string) error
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

// runLocked is the body of a run; the caller holds the ledger lease.
func runLocked(ctx context.Context, in RunInput, acc *Accepted) (Status, error) {
	if in.Signer == nil {
		return Status{}, ErrNoSigner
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

	if ps := listset.SizeCheck(compiled, in.ServerLimits); len(ps) > 0 {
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
	if err != nil {
		return Status{}, fmt.Errorf("sign generation %d: %w", rec.Generation, err)
	}
	if len(tok) > policy.AccountJWTLimit {
		return Status{}, fmt.Errorf("%w: %d bytes, limit %d", ErrAccountJWTTooLarge, len(tok), policy.AccountJWTLimit)
	}
	if listset.DigestCompiled(signCopy) != rec.Signed || listset.DigestCompiled(frozen) != rec.Signed {
		return Status{}, ErrSignedMismatch
	}
	expect, err := NewExpect(in.Previous, frozen, in.RevokedKeys)
	if err != nil {
		return Status{}, err
	}
	if sk, ok := in.Signer.(SignerKeys); ok && (in.KeptSigners == nil || in.ForeignSigners == nil || in.PlainSigners == nil) {
		// The lists of the very JWT that was signed. Each field the caller set stays as it is. Every later use of
		// them in this run (target, gate, previous, converge, final read, rollback) is after this point; Sign runs on
		// every run, a resumed or retried one included, so there is no path that signs nothing.
		other, err := sk.KeysOf(tok)
		if err != nil {
			return Status{}, fmt.Errorf("read the signing keys of generation %d: %w", rec.Generation, err)
		}
		if in.KeptSigners == nil {
			in.KeptSigners = other.Kept
		}
		if in.ForeignSigners == nil {
			in.ForeignSigners = other.Foreign
		}
		if in.PlainSigners == nil {
			in.PlainSigners = other.Plain
		}
	}
	if acc != nil {
		*acc = Accepted{Record: rec, Compiled: frozen, Expect: expect}
	}
	if g, ok := GenerationOf(tok, []Candidate{{Generation: rec.Generation, Compiled: frozen, RevokedKeys: expect.RevokedKeys, Signers: in.Signers, Kept: in.KeptSigners, Foreign: in.ForeignSigners, Plain: in.PlainSigners, RequiredPlain: in.RequiredPlainSigners}}); !ok || g != rec.Generation {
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
	keeps := func(target string) error {
		if err := keepsRevocations(prevJWT, hasDetail && base.Generation > 0, target); err != nil {
			return err
		}
		for _, sj := range serverJWTs {
			if err := keepsRevocations(sj, true, target); err != nil {
				return fmt.Errorf("%w (the revocations a server holds)", err)
			}
		}
		if pendJWT != "" {
			if err := keepsRevocations(pendJWT, true, target); err != nil {
				return fmt.Errorf("%w (the pending attempt's revocations)", err)
			}
		}
		return nil
	}
	if err := keeps(tok); err != nil {
		return Status{}, err
	}
	checkSize := func(jwt string) error {
		if cs, ok := in.Ledger.(CommitSizeChecker); ok && hasDetail {
			return cs.CheckCommitSize(rec, jwt, in.ListSet)
		}
		return nil
	}
	if err := checkSize(tok); err != nil {
		return Status{}, err // nothing was pushed
	}
	setPending := func(jwt string) error {
		if pl, ok := in.Ledger.(PendingJWTLedger); ok {
			return pl.SetPendingJWT(rec, jwt)
		}
		return in.Ledger.SetPending(rec)
	}

	oldKeysNow := in.OldKeys
	if in.OldKeysFn != nil {
		fresh, err := in.OldKeysFn(ctx)
		if err != nil {
			return Status{}, err // nothing was pushed
		}
		oldKeysNow = maps.Clone(in.OldKeys)
		if oldKeysNow == nil {
			oldKeysNow = map[string][]OldKey{}
		}
		maps.Copy(oldKeysNow, fresh)
	}
	gi := GateInput{
		Cluster: in.Cluster, Prober: in.Prober, Witnesses: in.Witnesses, Account: in.Account, Inventory: in.Inventory,
		Record: rec, Compiled: frozen, Expect: expect, Signers: in.Signers, KeptSigners: in.KeptSigners, ForeignSigners: in.ForeignSigners, PlainSigners: in.PlainSigners, RequiredPlainSigners: in.RequiredPlainSigners, TargetJWT: tok, OldKeys: oldKeysNow, Now: in.Now,
		PreviousJWT: prevJWT,
	}
	if in.Previous != nil {
		gi.Previous = &Candidate{Generation: base.Generation, Compiled: in.Previous, RevokedKeys: in.PreviousRevoked, Signers: in.PreviousSigners, Kept: in.KeptSigners, Foreign: in.ForeignSigners, Plain: in.PlainSigners, RequiredPlain: in.RequiredPlainSigners}
	}
	if in.OnStatus != nil {
		in.OnStatus(newStatus(rec, StateApplying, in.Now))
	}
	ctx = withBeforeWrite(ctx, in.BeforeWrite)
	if err := CheckBeforeWrite(ctx, FencePush); err != nil {
		return Status{}, err // nothing was pushed
	}
	// The generation is pending from before the first push, so a crash at any later point leaves it pending with at
	// least the target. A retry keeps the JWT already stored with an existing pending record.
	if !hasPend {
		if err := setPending(tok); err != nil {
			return Status{}, fmt.Errorf("record generation %d as pending before pushing it: %w", rec.Generation, err)
		}
	}
	// One rule for every exit between the pending record and the push: nothing was pushed, so a record this run wrote
	// for this push is dropped, but only after the fence is checked again and only if it is still the record this
	// run wrote (ClearPendingIf, fenced by the lease). When the fence fails, or another run's record stands, it is
	// left: a run that lost the lock must not erase what the run that holds it recorded.
	dropPending := func(err error) error {
		if hasPend {
			return err // the pending record is an earlier run's: it stays
		}
		if ferr := CheckBeforeWrite(ctx, FencePush); ferr != nil {
			if errors.Is(err, ferr) {
				return err
			}
			return errors.Join(err, ferr)
		}
		if cerr := in.Ledger.ClearPendingIf(rec, tok); cerr != nil {
			return errors.Join(err, cerr)
		}
		return err
	}
	// The server set is discovered first, so nothing slow sits between the compare and the push: a writer that changes
	// the account JWT while the servers are being found is seen by the compare, and the push goes to exactly this set.
	set, err := gi.Cluster.Servers(ctx)
	if err != nil {
		return Status{}, dropPending(fmt.Errorf("find the servers before pushing: %w", err)) // nothing was pushed
	}
	// Compare before push: a Signer that can say so re-reads what the servers hold and refuses a JWT built from
	// something else. Only here, the first push of the target; Converge's re-push and the rollback do not check.
	if pc, ok := in.Signer.(PushChecker); ok {
		if err := pc.CheckBeforePush(ctx, tok); err != nil {
			return Status{}, dropPending(err) // nothing was pushed
		}
	}
	// The discovery and the compare can take long enough for the caller's lock to expire, so the fence is checked
	// again right before the write; a failure there takes the same exit.
	if err := CheckBeforeWrite(ctx, FencePush); err != nil {
		return Status{}, dropPending(err) // nothing was pushed
	}
	acked := map[string]bool{}
	pushTo(ctx, gi.Cluster, set, tok, acked)
	var notConnected []string
	if in.AfterPush != nil {
		revoked, nc, finalJWT, aerr := in.AfterPush(ctx)
		notConnected = slices.Compact(slices.Sorted(slices.Values(nc)))
		// Whatever AfterPush revoked stays revoked, even when it also failed: it joins the gate's revoked keys, and
		// the keys of each sender are that sender's old keys, so the gate checks them too (merged into OldKeys; a
		// copy, the caller's map is not changed).
		var all []string
		oldKeys := map[string][]OldKey{}
		for addr, keys := range oldKeysNow {
			oldKeys[addr] = slices.Clone(keys)
		}
		for addr, keys := range revoked {
			all = append(all, keys...)
			if addr == "" {
				continue
			}
			for _, k := range keys {
				if !slices.ContainsFunc(oldKeys[addr], func(o OldKey) bool { return o.PublicKey == k }) {
					oldKeys[addr] = append(oldKeys[addr], OldKey{PublicKey: k})
				}
			}
			slices.SortFunc(oldKeys[addr], func(a, b OldKey) int { return strings.Compare(a.PublicKey, b.PublicKey) })
		}
		gi.OldKeys = oldKeys
		gi.Expect.RevokedKeys = slices.Compact(slices.Sorted(slices.Values(slices.Concat(gi.Expect.RevokedKeys, all))))
		if len(all) > 0 {
			// AfterPush re-signed the account JWT with its revocations: the servers no longer hold tok, so the target is read by content (templates, signers, revocations).
			gi.TargetJWT = ""
		}
		if aerr != nil {
			// The target is on the servers: pending, so only a resubmission of the same content may follow.
			// An interrupted revocation may have reached some servers: the JWT it attempted is what to keep.
			pj := tok
			if finalJWT != "" {
				if _, derr := jwt.DecodeAccountClaims(finalJWT); derr == nil {
					pj = finalJWT
				}
			}
			if perr := setPending(pj); perr != nil {
				aerr = errors.Join(aerr, perr)
			}
			var fe *FenceError
			var fst Status
			if errors.As(aerr, &fe) {
				fst = withFence(newStatus(rec, StatePartial, in.Now), aerr)
			}
			return fst, fmt.Errorf("after push of generation %d: %w", rec.Generation, aerr)
		}
		if finalJWT == "" && len(all) > 0 {
			// Committing tok would store a JWT without the revocations that were pushed, and a later generation could
			// restore those keys.
			perr := setPending(tok)
			return Status{}, errors.Join(fmt.Errorf("%w: revocations were pushed but no final account JWT was returned", ErrSignedMismatch), perr)
		}
		if finalJWT != "" && len(finalJWT) > policy.AccountJWTLimit {
			perr := setPending(tok)
			return Status{}, errors.Join(fmt.Errorf("%w: the account JWT after the revocations is %d bytes, limit %d", ErrAccountJWTTooLarge, len(finalJWT), policy.AccountJWTLimit), perr)
		}
		if finalJWT != "" {
			// The servers hold finalJWT, not tok: it is what is stored at commit, what a later rollback builds on and
			// what Converge pushes again. It must still be the target and carry every revocation.
			if g, ok := GenerationOf(finalJWT, []Candidate{{Generation: rec.Generation, Compiled: frozen, RevokedKeys: gi.Expect.RevokedKeys, Signers: in.Signers, Kept: in.KeptSigners, Foreign: in.ForeignSigners, Plain: in.PlainSigners, RequiredPlain: in.RequiredPlainSigners}}); !ok || g != rec.Generation {
				perr := setPending(tok)
				return Status{}, errors.Join(fmt.Errorf("%w: the account JWT after the revocations does not carry generation %d with every revoked key", ErrSignedMismatch, rec.Generation), perr)
			}
			if err := keeps(finalJWT); err != nil {
				perr := setPending(tok)
				return Status{}, errors.Join(err, perr)
			}
			if err := checkSize(finalJWT); err != nil {
				perr := setPending(tok)
				return Status{}, errors.Join(err, perr)
			}
			tok = finalJWT
			gi.TargetJWT = finalJWT // the servers hold exactly this token
		}
	}
	var signPrevious func(revoked []string) (string, error)
	if prevJWT != "" {
		signPrevious = func(revoked []string) (string, error) {
			return in.Signer.SignPrevious(PreviousClaims{JWT: prevJWT}, revoked)
		}
	}
	st, rollbackJWT, err := converge(ctx, gi, tok, signPrevious, acked)
	if err == nil && st.State == StateApplied {
		// Holding the target is not enough: every server must have acknowledged it.
		for _, sv := range st.Servers {
			if !acked[sv.Server] {
				st.Failing = append(st.Failing, Failure{Server: sv.Server, Check: CheckPush, Detail: "did not acknowledge the push of the target with OK"})
			}
		}
		if len(st.Failing) > 0 {
			sortFailures(st.Failing)
			st.State, st.InForce = StatePartial, false
		}
	}
	if len(notConnected) > 0 && err == nil {
		st.NotConnected = notConnected
		for _, s := range notConnected {
			st.Failing = append(st.Failing, Failure{Sender: s, Check: CheckNotConnected,
				Detail: "no connection with the new key was seen by the deadline; the old keys were revoked"})
		}
		sortFailures(st.Failing)
		st.State, st.InForce = StatePartial, false
	}
	if err != nil || st.State != StateApplied {
		// The target was pushed. Unless every server is back on the previous generation it may be visible, so it is
		// pending: only a resubmission of the same content may follow. A not-connected run is pending too, even when
		// the servers are back on the previous generation: the old keys are already revoked, so the previous
		// generation is not a place to return to.
		var perr error
		if err == nil && len(notConnected) == 0 && backOn(st, base.Generation) {
			// Generation alone does not confirm the rollback: a server that kept the previous generation because the
			// rollback push failed lacks the rollback's revocations.
			if rollbackJWT != "" {
				if lacking, why := rollbackLacking(ctx, in, rollbackJWT); len(lacking) > 0 || why != "" {
					if len(lacking) == 0 {
						st.Failing = append(st.Failing, Failure{Check: CheckRollback, Detail: why})
					}
					for _, n := range lacking {
						st.Failing = append(st.Failing, Failure{Server: n, Check: CheckRollback,
							Detail: "holds the previous generation without every revocation of the rollback JWT"})
					}
					sortFailures(st.Failing)
					st.State, st.InForce = StatePartial, false
					perr = setPending(rollbackJWT)
					if perr != nil {
						err = perr
					}
					return withFence(st, err), err
				}
			}
			// The servers may hold the rollback JWT, which can carry revocations the JWT in force lacks: it becomes the
			// JWT in force (record and list set unchanged), so the next submission is signed from it.
			if rl, ok := in.Ledger.(RollbackLedger); ok && rollbackJWT != "" {
				perr = rl.CommitRollback(rollbackJWT)
			} else {
				perr = in.Ledger.ClearPending()
			}
		} else {
			perr = setPending(tok)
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
		// The target is on the servers and not committed: pending, so a later run can finish or roll back.
		if perr := setPending(tok); perr != nil {
			ferr = errors.Join(ferr, perr)
		}
		return withFence(st, ferr), fmt.Errorf("before committing generation %d: %w", rec.Generation, ferr)
	}
	var cerr error
	if hasDetail {
		ls := in.ListSet
		cerr = dl.CompareAndCommitDetail(base.Generation, rec, InForceDetail{JWT: tok, ListSet: &ls})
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

// beforeCommitError is a failed BeforeCommit hook. pending is true only when the generation was recorded as pending.
type beforeCommitError struct {
	err     error
	pending bool
}

func (e *beforeCommitError) Error() string { return e.err.Error() }
func (e *beforeCommitError) Unwrap() error { return e.err }

// rollbackLacking reads the servers' account JWTs after a rollback and returns the servers whose JWT does not revoke
// every key rollbackJWT revokes, each at a time no earlier. why is set when the servers could not be read completely.
func rollbackLacking(ctx context.Context, in RunInput, rollbackJWT string) (lacking []string, why string) {
	set, err := in.Cluster.Servers(ctx)
	if err != nil {
		return nil, fmt.Sprintf("the server set could not be read to confirm the rollback: %v", err)
	}
	if !set.Complete(in.Inventory) {
		return nil, "the server set is incomplete, so the rollback cannot be confirmed: " + set.Why(in.Inventory)
	}
	jwts, err := in.Cluster.AccountJWTs(ctx, in.Account)
	if err != nil {
		return nil, fmt.Sprintf("the servers' account JWTs could not be read to confirm the rollback: %v", err)
	}
	for _, n := range slices.Sorted(slices.Values(set.Names)) {
		tok, ok := jwts[n]
		if !ok || tok == "" || keepsRevocations(rollbackJWT, true, tok) != nil {
			lacking = append(lacking, n)
		}
	}
	return lacking, ""
}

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

// keepsRevocations checks that target revokes every key the in-force JWT prev revokes, each at a time no earlier than
// in prev: a revocation is never lowered or removed, so a later generation cannot restore an old key. tracked says
// the ledger stores the in-force JWT and a generation is in force; an empty prev then fails closed. It returns an
// error wrapping ErrSignedMismatch naming the keys that are missing or lowered.
func keepsRevocations(prev string, tracked bool, target string) error {
	return KeepsRevocations(prev, tracked, target)
}

// KeepsRevocations is the check Run makes before it pushes: target must revoke every key the in-force JWT prev
// revokes, each at a time no earlier than in prev. tracked says a generation is in force and the ledger stores its JWT.
func KeepsRevocations(prev string, tracked bool, target string) error {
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
	var missing []string
	for k, at := range pc.Revocations {
		if got, has := tc.Revocations[k]; !has || got < at {
			missing = append(missing, k)
		}
	}
	if len(missing) > 0 {
		slices.Sort(missing)
		return fmt.Errorf("%w: the account JWT does not keep the revocations in force (missing or lowered): %s", ErrSignedMismatch, strings.Join(missing, ", "))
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

// cloneCompiled deep-copies c. A User's Permissions must be empty (Check refuses otherwise), so copying it by value
// shares nothing.
func cloneCompiled(c *listset.Compiled) *listset.Compiled {
	out := &listset.Compiled{Owner: c.Owner}
	for _, t := range c.Templates {
		p := t.Permissions
		p.Pub.Allow, p.Pub.Deny = slices.Clone(p.Pub.Allow), slices.Clone(p.Pub.Deny)
		p.Sub.Allow, p.Sub.Deny = slices.Clone(p.Sub.Allow), slices.Clone(p.Sub.Deny)
		if p.Resp != nil {
			r := *p.Resp
			p.Resp = &r
		}
		out.Templates = append(out.Templates, listset.Template{Group: t.Group, Permissions: p})
	}
	for _, u := range c.Users {
		u.Tags = slices.Clone(u.Tags)
		out.Users = append(out.Users, u)
	}
	return out
}

// FenceError is the error of a protected write that the BeforeWrite hook refused. What is the step label ("push",
// "revoke", "provision", "commit" or "rollback"); Err is the hook's error. It wraps Err, so errors.Is matches it.
type FenceError struct {
	What string
	Err  error
}

func (e *FenceError) Error() string { return "fenced before " + e.What + ": " + e.Err.Error() }
func (e *FenceError) Unwrap() error { return e.Err }

type beforeWriteKey struct{}

// withBeforeWrite returns ctx carrying fn, so the code that writes deep inside a run (Converge, the Revoker that
// RotationsAfterPush hands to Rotate) asks it first. A nil fn returns ctx.
func withBeforeWrite(ctx context.Context, fn func(ctx context.Context, what string) error) context.Context {
	if fn == nil {
		return ctx
	}
	return context.WithValue(ctx, beforeWriteKey{}, fn)
}

// CheckBeforeWrite calls the RunInput.BeforeWrite hook of the run ctx belongs to with what, and returns its refusal
// as a *FenceError; it is nil when there is no hook or the hook allows the write. A custom AfterPush calls it
// immediately before each revocation push, with "revoke" (RotationsAfterPush does).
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
