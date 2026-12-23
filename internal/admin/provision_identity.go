package admin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/nats-io/nats.go/jetstream"
	"github.com/nats-io/nkeys"

	"github.com/bogworks/mash/internal/sap"
	"github.com/bogworks/mash/internal/store"
)

// Provision provisions the endpoint at addr (ADR 0145). The configured name rule is applied first, to all three tokens
// of addr, before the keys are validated and before anything is read or written. It creates the directory record
// keyed by addr's flat key, the inbox stream inbox-<flat> filtered on addr's exact mail subject, and the durable
// consumer. The record's agent is the harness, sap.AgentName.
//
// The flat key's lock is held for the whole call, record and stream alike, so a deprovision of the same address
// cannot interleave with it. The record is written last, so a provision that stopped part-way is finished by running
// the same call again; a finished one is refused as already provisioned. A retired address is refused (INV-002): the
// deprovision writes a durable marker into the no-TTL bucket store.RetiredBucket (key = flat key; value: store.Retired,
// its tokens, the retired user public key, the time and a state, never a seed) as pending before it revokes or
// removes anything, and makes it final once the record is purged. This call checks it under the flat key's lock; a
// pending marker blocks exactly like a final one. A deprovision deletes only the pending marker its own call wrote,
// when it refuses before the purge; there is no release path for a marker that outlives a call: releasing one would
// need a contract ruling and an audit record. The bucket must hold room for one more marker and must have no TTL, or
// provisioning is refused.
func (a *Admin) Provision(ctx context.Context, addr sap.Address, user, account, note string, meta Meta) (rec store.Record, err error) {
	if err := addr.Validate(); err != nil {
		return store.Record{}, fmt.Errorf("mash: provision: %w", err)
	}
	if a.rule != nil {
		if err := a.rule.Check(addr); err != nil {
			return store.Record{}, fmt.Errorf("mash: provision: %w", err)
		}
	}
	if !nkeys.IsValidPublicUserKey(user) {
		return store.Record{}, errors.New("mash: the user is not a user public key (U, then 55 base32 characters; the value is not shown)")
	}
	if !nkeys.IsValidPublicAccountKey(account) {
		return store.Record{}, errors.New("mash: the account is not an account public key (A, then 55 base32 characters; the value is not shown)")
	}
	if err := meta.validate(); err != nil {
		return store.Record{}, err
	}
	if _, err := a.dir(ctx); err != nil {
		return store.Record{}, err
	}
	flat := addr.Flat()
	lk, err := a.lockStream(ctx, flat)
	if err != nil {
		return store.Record{}, err
	}
	defer lk.release(ctx)
	ctx, end := lk.guard(ctx, "provision", &err)
	defer end()
	// INV-002: a retired address is never reassigned. The marker is durable (no TTL) and mash never deletes it.
	// Checked with the flat key's lock held, before anything is written; an unreadable marker refuses (fail closed).
	_, rbs, err := a.openRetired(ctx)
	if err != nil {
		return store.Record{}, err
	}
	pm, _, err := a.readMarker(ctx, flat)
	switch {
	case err != nil:
		return store.Record{}, err
	case pm == nil:
	case pm.unsigned:
		return store.Record{}, fmt.Errorf("mash: endpoint %s is retired and its address is never reassigned (INV-002); the entry that says so is not signed by the administrator", addr)
	case pm.m.IsPending():
		return store.Record{}, fmt.Errorf("mash: endpoint %s has a retirement that is pending and unfinished (since %s) and its address is never reassigned (INV-002); run deprovision for it again to finish", addr, pm.m.RetiredAt)
	default:
		return store.Record{}, fmt.Errorf("mash: endpoint %s is retired (since %s) and its address is never reassigned (INV-002)", addr, pm.m.RetiredAt)
	}
	if err := retiredRoom(rbs); err != nil {
		return store.Record{}, err
	}
	old, err := a.readRecord(ctx, flat)
	if err == nil || errors.Is(err, ErrDamaged) {
		return store.Record{}, &alreadyProvisionedError{addr}
	} else if !errors.Is(err, jetstream.ErrKeyNotFound) {
		return store.Record{}, err
	}
	lease, err := a.leaseKV(ctx)
	if err != nil {
		return store.Record{}, err
	}
	switch e, err := lease.Get(ctx, flat); {
	case err == nil:
		// Belt and braces: the durable fence is the retired marker above. A tombstone written before markers existed
		// still refuses here while it lives.
		if isTombstone(e.Value()) {
			return store.Record{}, fmt.Errorf("mash: endpoint %s was deprovisioned and its address is retired: a retired address is not reassigned", addr)
		}
	case !errors.Is(err, jetstream.ErrKeyNotFound):
		return store.Record{}, fmt.Errorf("mash: lease %s: %w", flat, err)
	}
	s, err := a.createInboxLocked(ctx, lk, addr)
	if err != nil {
		return store.Record{}, err
	}
	if _, err := s.CreateOrUpdateConsumer(ctx, store.ConsumerConfig()); err != nil {
		return store.Record{}, fmt.Errorf("mash: inbox consumer: %w", err)
	}
	rec = store.Record{
		Owner: addr.Owner, Group: addr.Group, Instance: addr.Instance, Agent: sap.AgentName,
		Account: account, User: user, MailSubject: store.MailSubjectFor(addr),
		Created: time.Now().UTC().Format(time.RFC3339), Note: note,
		Role: meta.Role, Host: meta.Host, Labels: meta.Labels, Description: meta.Description, Caps: sortedCaps(meta.Caps),
	}
	val, _ := json.Marshal(rec)
	if err := lk.check(ctx); err != nil {
		return store.Record{}, err
	}
	if err := a.putRecord(ctx, flat, val, old.revision); err != nil {
		if isRevisionConflict(err) {
			return store.Record{}, &alreadyProvisionedError{addr}
		}
		return store.Record{}, fmt.Errorf("mash: directory record: %w", err)
	}
	return rec, nil
}

// ErrAlreadyProvisioned is wrapped by the error of a Provision that found the address's directory record present.
var ErrAlreadyProvisioned = errors.New("already provisioned")

type alreadyProvisionedError struct{ addr sap.Address }

func (e *alreadyProvisionedError) Error() string {
	return fmt.Sprintf("mash: endpoint %s is already provisioned", e.addr)
}
func (e *alreadyProvisionedError) Is(target error) bool { return target == ErrAlreadyProvisioned }

// retiredMarkerReserve is the room, in bytes, that provisioning wants free in the retired-name bucket: a marker is
// written when the endpoint is deprovisioned, and a bucket without room would make that fail.
const retiredMarkerReserve = 768

// retiredKV returns the retired-name bucket, creating it if a deployment from before it existed has not been
// re-initialised (`mashctl init` creates it). It fails closed on the bucket's configuration (a TTL would expire
// markers; see store.VerifyRetiredStatus) and never changes an existing bucket.
func (a *Admin) retiredKV(ctx context.Context) (jetstream.KeyValue, error) {
	kv, _, err := a.openRetired(ctx)
	return kv, err
}

func (a *Admin) openRetired(ctx context.Context) (jetstream.KeyValue, *jetstream.KeyValueBucketStatus, error) {
	kv, err := a.js.KeyValue(ctx, store.RetiredBucket)
	if errors.Is(err, jetstream.ErrBucketNotFound) {
		if kv, err = a.js.CreateKeyValue(ctx, store.RetiredConfig()); err != nil {
			// Lost a race with another admin creating it, or no right to create: read it again.
			kv, err = a.js.KeyValue(ctx, store.RetiredBucket)
		}
	}
	if err != nil {
		if down := bucketDown(store.RetiredBucket, err); down != nil {
			return nil, nil, down
		}
		return nil, nil, fmt.Errorf("mash: retired-name bucket (run `mashctl init`): %w", err)
	}
	st, err := kv.Status(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("mash: retired-name bucket %s: %w", store.RetiredBucket, err)
	}
	if err := store.VerifyRetiredStatus(st); err != nil {
		return nil, nil, err
	}
	bs, _ := st.(*jetstream.KeyValueBucketStatus)
	return kv, bs, nil
}

// retiredRoom refuses when the retired-name bucket has no room for one more marker.
func retiredRoom(bs *jetstream.KeyValueBucketStatus) error {
	if bs == nil {
		return nil
	}
	if max := bs.StreamInfo().Config.MaxBytes; max > 0 && bs.Bytes()+retiredMarkerReserve > uint64(max) {
		return fmt.Errorf("mash: bucket %s is full (%d of %d bytes): deprovisioning could not retire a name in it, so nothing is provisioned; raise its max bytes (mash does not change it)", store.RetiredBucket, bs.Bytes(), max)
	}
	return nil
}

// retireMark is a retired marker one call holds: its key, the revision it last saw, its value, and whether this call
// created it (only a marker a call created is deleted by that call when it refuses).
type retireMark struct {
	kv    jetstream.KeyValue
	key   string
	rev   uint64
	m     store.Retired
	wrote bool
	// unsigned: the entry is not signed by the administrator. It blocks the name like any other and says nothing else;
	// m is what mash knows by itself.
	unsigned bool
	// full: the bucket had no room, so there is no marker. The endpoint's key is cancelled, and nothing is removed.
	full error
}

// pendingMarkerError is a pending marker that could not be deleted after its removal was refused. It stays, and
// blocks the name.
type pendingMarkerError struct {
	key string
	err error
}

func (p *pendingMarkerError) Error() string {
	return "mash: the pending retired marker " + p.key + " could not be removed after the refusal (" + p.err.Error() + "); it still blocks the name until the deprovision is run again"
}
func (p *pendingMarkerError) Unwrap() error { return p.err }

// ErrMarkerFinalOtherUser: the name's retired marker is final (the name is burned, INV-002) yet a live record carries
// another user key. Nothing is removed and the name stays refused.
var ErrMarkerFinalOtherUser = errors.New("its name is already retired (INV-002) by a final retired marker for another user key (left as it is)")

// ErrRetiredFull: the list of retired names has no room for a marker.
var ErrRetiredFull = errors.New("the list of retired names is full")

// errMarkerContested: entries nobody signed came first at every try.
var errMarkerContested = errors.New("changed while it was being written; try again")

// errMarkerValue: a signed marker whose value is none.
var errMarkerValue = errors.New("cannot be read")

func parseMarker(key string, v []byte) (store.Retired, error) {
	var m store.Retired
	if err := json.Unmarshal(v, &m); err != nil {
		return m, fmt.Errorf("mash: retired marker %s %w: %w", key, errMarkerValue, err)
	}
	return m, nil
}

// readMarker reads the flat key's entry in the list of retired names: nil when it has none. rev is the
// revision that a new entry replaces.
func (a *Admin) readMarker(ctx context.Context, key string) (pm *retireMark, rev uint64, err error) {
	e, err := a.stored(store.RetiredBucket).Newest(ctx, key)
	switch {
	case errors.Is(err, jetstream.ErrKeyNotFound):
		return nil, 0, nil
	case err != nil:
		return nil, 0, fmt.Errorf("mash: retired marker %s: %w", key, err)
	case e.Err != nil:
		return &retireMark{key: key, rev: e.Revision, unsigned: true}, e.Revision, nil
	case e.Deleted:
		return nil, e.Revision, nil
	}
	m, err := parseMarker(key, e.Value)
	if err != nil {
		return nil, 0, err
	}
	return &retireMark{key: key, rev: e.Revision, m: m}, e.Revision, nil
}

// putMarker writes the signed marker m over whatever the key holds, unless that is a signed marker that keep wants kept:
// then that one is given. The caller holds the flat key's lock, so what comes in between is an entry nobody signed.
func (a *Admin) putMarker(ctx context.Context, lk *streamLock, kv jetstream.KeyValue, key string, m store.Retired, keep func(*retireMark) (bool, error)) (*retireMark, error) {
	val, err := json.Marshal(m)
	if err != nil {
		return nil, err
	}
	for range signedTries {
		cur, rev, err := a.readMarker(ctx, key)
		if err != nil {
			return nil, err
		}
		if cur != nil && !cur.unsigned {
			if ok, err := keep(cur); err != nil {
				return nil, err
			} else if ok {
				cur.kv = kv
				return cur, nil
			}
		}
		if err := lk.check(ctx); err != nil {
			return nil, err
		}
		rev, err = a.putSigned(ctx, store.RetiredBucket, key, val, rev)
		if err == nil {
			return &retireMark{kv: kv, key: key, rev: rev, m: m, wrote: true}, nil
		}
		if isStreamFull(err) {
			return nil, fmt.Errorf("mash: retired marker %s: %w: %w", key, ErrRetiredFull, err)
		}
		if !isWrongLastSeq(err) {
			return nil, fmt.Errorf("mash: retired marker %s: %w", key, err)
		}
	}
	return nil, fmt.Errorf("mash: retired marker %s: %w", key, errMarkerContested)
}

// isStreamFull reports whether err is a stream's refusal of a message because its bytes are used up. The server gives
// one code to every message it could not store; only the text tells them apart.
func isStreamFull(err error) bool {
	var apiErr *jetstream.APIError
	return errors.As(err, &apiErr) && apiErr.ErrorCode == jsStoreFailed && strings.Contains(apiErr.Description, "maximum bytes exceeded")
}

// jsStoreFailed is the server's JSStreamStoreFailedF.
const jsStoreFailed jetstream.ErrorCode = 10077

// beginRetire is the first phase of retiring an address: it writes the flat key's marker as pending, before anything is
// revoked or purged, so a failing bucket fails the call before it changes anything. A full one does not when the call
// cancels the endpoint's key: any endpoint can fill the bucket, and must not keep its access by it. Then the mark says
// full, and revokeLocked stops the removal once the key is cancelled: the record stays, and with it the name stays taken,
// until the same call finds room for the marker. A signed marker already there
// is resumed: pending for the same user (or no user on either side), or final for the same user (older markers have
// no state). A live record exists whenever this is called, so a pending marker for another user key than user is
// stale: the retirement of that old user was superseded (the record was re-keyed). It is replaced. So is an entry the
// administrator did not sign: an endpoint cannot stop its own removal with one. When it writes them so fast that the
// marker does not get in, the removal goes on without: the name is blocked by what is there, and finalizeRetire signs the
// marker once the endpoint's key is cancelled. A final marker for another user key is a
// burned address with a live record: refused with ErrMarkerFinalOtherUser, nothing changed. The caller holds the flat
// key's lock.
func (a *Admin) beginRetire(ctx context.Context, lk *streamLock, id sap.Address, user string) (*retireMark, error) {
	key := id.Flat()
	kv, err := a.retiredKV(ctx)
	if err != nil {
		return nil, err
	}
	pm, err := a.putMarker(ctx, lk, kv, key, newMarker(id, user), func(cur *retireMark) (bool, error) {
		if cur.m.User == "" || user == "" || cur.m.User == user {
			return true, nil
		}
		if cur.m.IsPending() {
			return false, nil
		}
		return false, &refusedError{name: key, why: ErrMarkerFinalOtherUser,
			text: fmt.Sprintf("endpoint %s is retired (since %s) and its name is never reassigned (INV-002): the final retired marker %s is for user key %s, not the record's %s; nothing was removed", id, cur.m.RetiredAt, key, shortKey(cur.m.User), shortKey(user))}
	})
	if errors.Is(err, errMarkerContested) {
		return &retireMark{kv: kv, key: key, m: newMarker(id, user), unsigned: true}, nil
	}
	if errors.Is(err, ErrRetiredFull) && a.revoke != nil && user != "" {
		return &retireMark{kv: kv, key: key, m: newMarker(id, user), unsigned: true, full: err}, nil
	}
	if err != nil && !errors.Is(err, ErrMarkerFinalOtherUser) {
		return nil, fmt.Errorf("%w; nothing was changed", err)
	}
	return pm, err
}

// newMarker is a pending marker of id made now.
func newMarker(id sap.Address, user string) store.Retired {
	return store.Retired{Owner: id.Owner, Group: id.Group, Instance: id.Instance, User: user,
		RetiredAt: time.Now().UTC().Format(time.RFC3339), State: store.RetiredPending}
}

// loadRetire reads the flat key's existing marker without creating one: nil when it has none. One the administrator did
// not sign has only the names the caller gave, and is pending until a removal that is run again signs it.
func (a *Admin) loadRetire(ctx context.Context, id sap.Address) (*retireMark, error) {
	kv, err := a.retiredKV(ctx)
	if err != nil {
		return nil, err
	}
	pm, _, err := a.readMarker(ctx, id.Flat())
	if err != nil || pm == nil {
		return nil, err
	}
	pm.kv = kv
	if pm.unsigned {
		pm.m = newMarker(id, "")
	}
	return pm, nil
}

// finalize is the second phase: a pending marker becomes final, with a revision check, once the record is purged. A
// final marker, or no marker, is left as it is. The first retired-at is kept; user fills in an empty user. The caller
// holds key's lock.
func (a *Admin) finalizeRetire(ctx context.Context, lk *streamLock, pm *retireMark, user string) error {
	if pm == nil || !pm.m.IsPending() {
		return nil
	}
	if err := lk.check(ctx); err != nil {
		return err
	}
	m := pm.m
	m.State = store.RetiredFinal
	if m.User == "" {
		m.User = user
	}
	// The record is already purged, so the name must end up burned: whatever took the marker's place is replaced, except a
	// marker that is final already.
	done, err := a.putMarker(ctx, lk, pm.kv, pm.key, m, func(cur *retireMark) (bool, error) { return !cur.m.IsPending(), nil })
	if err != nil {
		return withCause(causeNameNotFreed, fmt.Errorf("mash: finalize retired marker %s: %w; it stays pending and blocks the name; run the same command again", pm.key, err))
	}
	*pm = *done
	return nil
}

// abortRetire runs when a removal was definitively refused before the record was purged (or the guarded purge was
// refused by the server): it deletes the pending marker, revision-guarded, and returns err. It deletes a marker this
// call wrote, or, when superseded is set, a pending marker it resumed too (the retirement did not happen). It first
// re-checks that this call still holds its name lock: a call that lost its
// lock must not delete a marker another call may now be resuming, so it leaves it pending and says so. A failure
// to delete is joined to err, never silent. A final marker is never deleted, nor one the administrator did not
// sign. Deleting after the old user was revoked is
// deliberate: a definitive refusal means the record changed, so no retirement of this name happened and the live record
// keeps its name; the revoked user stays revoked.
func (a *Admin) abortRetire(ctx context.Context, lk *streamLock, pm *retireMark, err error, superseded bool) error {
	if pm == nil || err == nil || pm.unsigned || !pm.m.IsPending() || !(pm.wrote || superseded) {
		return err
	}
	dctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), lockReleaseTimeout)
	defer cancel()
	if lerr := lk.check(dctx); lerr != nil {
		return errors.Join(err, &pendingMarkerError{key: pm.key, err: fmt.Errorf("this call no longer holds its lock, so it did not delete it: %w", lerr)})
	}
	if derr := pm.kv.Purge(dctx, pm.key, jetstream.LastRevision(pm.rev)); derr != nil && !isRevisionConflict(derr) {
		return errors.Join(err, &pendingMarkerError{key: pm.key, err: derr})
	}
	return err
}

// IsBurned reports whether addr's flat key has a retired marker, pending or final (INV-002): the address is never
// reassigned. It reads the marker without taking the name's lock; Provision checks again under it.
func (a *Admin) IsBurned(ctx context.Context, addr sap.Address) (bool, error) {
	if err := addr.Validate(); err != nil {
		return false, fmt.Errorf("mash: burned: %w", err)
	}
	pm, err := a.loadRetire(ctx, addr)
	if err != nil {
		return false, err
	}
	return pm != nil, nil
}

// RetireUnsigned is the state of a name whose entry in the list of retired names the administrator did not sign: the name
// is blocked, and nothing says that its removal was finished.
const RetireUnsigned = "unsigned"

// RetiredMarker returns addr's retired marker; found is false when it has none. An entry the administrator did not sign
// is a pending marker with no user key: nothing in it counts. It reads the marker without taking the name's lock.
func (a *Admin) RetiredMarker(ctx context.Context, addr sap.Address) (m store.Retired, found bool, err error) {
	if err := addr.Validate(); err != nil {
		return store.Retired{}, false, fmt.Errorf("mash: retired marker: %w", err)
	}
	pm, err := a.loadRetire(ctx, addr)
	if err != nil || pm == nil {
		return store.Retired{}, false, err
	}
	return pm.m, true, nil
}

// RetireState reports the state of addr's retired marker: "" when it has none, else "pending", "final" or
// RetireUnsigned. It reads the marker without taking the name's lock.
func (a *Admin) RetireState(ctx context.Context, addr sap.Address) (string, error) {
	state, _, err := a.RetireStateUser(ctx, addr)
	return state, err
}

// RetireStateUser is RetireState with the user key that a signed marker names: the one its removal cancels.
func (a *Admin) RetireStateUser(ctx context.Context, addr sap.Address) (state, user string, err error) {
	if err := addr.Validate(); err != nil {
		return "", "", fmt.Errorf("mash: retire state: %w", err)
	}
	pm, err := a.loadRetire(ctx, addr)
	switch {
	case err != nil || pm == nil:
		return "", "", err
	case pm.unsigned:
		return RetireUnsigned, "", nil
	case pm.m.IsPending():
		return store.RetiredPending, pm.m.User, nil
	}
	return store.RetiredFinal, pm.m.User, nil
}
