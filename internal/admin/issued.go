package admin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/nats-io/nats.go/jetstream"
	"github.com/nats-io/nkeys"

	"github.com/bogworks/mash/internal/store"
	"github.com/bogworks/mash/internal/storedmsg"
)

// issuedKV returns the issue record's bucket. A deployment from before the record has no bucket until `mash admin
// init` is run again; the minting authority creates it here, over the same admin connection that issues the user, so
// issuing never has to be refused for want of it. The bucket is made hardened (store.CreateIssuedBucket), and an
// existing one that is not as mash makes it is an error: a record that can be purged is not a record.
func (a *Admin) issuedKV(ctx context.Context) (jetstream.KeyValue, error) {
	kv, err := a.js.KeyValue(ctx, store.IssuedBucket)
	if errors.Is(err, jetstream.ErrBucketNotFound) {
		if kv, err = store.CreateIssuedBucket(ctx, a.js); err != nil {
			// Lost a race with another admin creating it: read it again.
			if kv2, err2 := a.js.KeyValue(ctx, store.IssuedBucket); err2 == nil {
				kv, err = kv2, nil
			}
		}
	}
	if err != nil {
		if down := bucketDown(store.IssuedBucket, err); down != nil {
			return nil, down
		}
		return nil, fmt.Errorf("mash: issue record bucket (run `mashctl init`): %w", err)
	}
	if err := store.VerifyIssuedBucket(ctx, a.js); err != nil {
		return nil, err
	}
	return kv, nil
}

// ErrNotRecorded is returned by MarkRevoked for a key the issue record does not hold: mash never issued it (or the
// record's bucket does not exist). A caller that revokes a key mash may not have issued treats it as no finding.
var ErrNotRecorded = errors.New("mash: issue record: key not recorded")

// ErrKeyRevoked, ErrKeyBoundElsewhere and ErrKeyPurposeChanged are the refusals of RecordIssuedChecked, and
// ErrKeyHistoryFull is one more of RecordIssuedGiven.
var (
	ErrKeyRevoked        = store.ErrKeyRevoked
	ErrKeyBoundElsewhere = store.ErrKeyBoundElsewhere
	ErrKeyPurposeChanged = store.ErrKeyPurposeChanged
	ErrKeyHistoryFull    = store.ErrKeyHistoryFull
)

// issuedCASTries is how many times a read-modify-write of one record retries after losing a race.
const issuedCASTries = 8

// RecordIssued appends r to the issue record: one write under the user's public key. A second issue of the same key
// adds a revision (the bucket keeps store.IssuedHistory of them); nothing is ever removed. It fills IssuedAt (now,
// UTC) when empty, Owner from the Admin's owner when empty and Purpose (store.PurposeIssue) when empty; an unknown
// purpose is refused. The write is a compare-and-set: it keeps a revoked_at that a concurrent or earlier MarkRevoked
// set. Callers record before they hand the creds out, so a user that can connect is always in the record; an error
// means the user must not be issued.
func (a *Admin) RecordIssued(ctx context.Context, r store.Issued) error {
	return a.recordIssued(ctx, r, false, false)
}

// RecordIssuedChecked is RecordIssued with the issuing conditions made part of every compare-and-set attempt:
// when the record the write would follow has revoked_at set it fails with store.ErrKeyRevoked, and when that record is
// bound to another address it fails with store.ErrKeyBoundElsewhere, and when the write would move the key between the
// sender class (issue, rotation) and the probe class it fails with store.ErrKeyPurposeChanged; in each case nothing is written. The conditions
// are tested against the revision the write is made at, so a MarkRevoked or a second issuer's write that lands between
// a caller's earlier lookup and this write is seen, not overwritten. A caller hands a credential out only after this
// returns nil.
func (a *Admin) RecordIssuedChecked(ctx context.Context, r store.Issued) error {
	return a.recordIssued(ctx, r, true, false)
}

// RecordIssuedGiven is RecordIssuedChecked for a public key that somebody supplied and that the endpoint does not have
// yet. It also fails, with store.ErrKeyHistoryFull, when unsigned entries may hide what the record said of the key.
func (a *Admin) RecordIssuedGiven(ctx context.Context, r store.Issued) error {
	return a.recordIssued(ctx, r, true, true)
}

// IssuedHistoryFull reports whether RecordIssuedGiven refuses publicKey with store.ErrKeyHistoryFull.
func (a *Admin) IssuedHistoryFull(ctx context.Context, publicKey string) (bool, error) {
	rec, _, _, kept, err := a.signedIssued(ctx, publicKey)
	if err != nil || rec != nil {
		return false, err
	}
	return a.issuedFull(ctx, kept)
}

// keptEntries is what the issue record keeps of one key: the stream sequences of its entries, and whether another one
// came while they were read, so that older ones may have been dropped in the meantime.
type keptEntries struct {
	seqs  []uint64
	moved bool
}

// issuedFull reports whether the issue record may have dropped entries of a key of which it keeps kept.
func (a *Admin) issuedFull(ctx context.Context, kept keptEntries) (bool, error) {
	if len(kept.seqs) == 0 {
		return false, nil
	}
	c, err := a.issuedCap(ctx)
	return err == nil && c.mayHaveDropped(kept), err
}

// issuedCap is how much the issue record's bucket keeps of one key, and its marker (merr: it cannot be read).
type issuedCap struct {
	limit  int
	marker store.IssuedMarker
	merr   error
}

func capOf(c jetstream.StreamConfig) issuedCap {
	limit := store.IssuedHistory
	if h := int(c.MaxMsgsPerSubject); h > 0 && h < limit {
		limit = h // a bucket from before `mashctl init` raised it keeps fewer
	}
	marker, err := store.ParseIssuedMarker(c.Metadata)
	return issuedCap{limit, marker, err}
}

func (a *Admin) issuedCap(ctx context.Context) (issuedCap, error) {
	s, err := a.js.Stream(ctx, store.IssuedStreamName)
	if err != nil {
		return issuedCap{}, fmt.Errorf("mash: issue record bucket status: %w", err)
	}
	return capOf(s.CachedInfo().Config), nil
}

// mayHaveDropped reports whether older entries of a key may be gone when kept is left. A limit that was raised
// later says nothing of what was dropped before; the marker does.
func (c issuedCap) mayHaveDropped(kept keptEntries) bool {
	return kept.moved || len(kept.seqs) >= c.limit || c.merr != nil || !historyProvable(c.marker, kept.seqs)
}

func (a *Admin) recordIssued(ctx context.Context, r store.Issued, checked, given bool) error {
	if !nkeys.IsValidPublicUserKey(r.PublicKey) {
		return fmt.Errorf("mash: issue record: %q is not a user public key", r.PublicKey)
	}
	if r.Kind == "" {
		return errors.New("mash: issue record: no kind")
	}
	if r.Purpose == "" {
		r.Purpose = store.PurposeIssue
	}
	if !store.ValidPurpose(r.Purpose) {
		return fmt.Errorf("mash: issue record: unknown purpose %q (issue, rotation or probe)", r.Purpose)
	}
	if r.Owner == "" {
		r.Owner = a.owner
	}
	if r.IssuedAt == "" {
		r.IssuedAt = time.Now().UTC().Format(time.RFC3339)
	}
	if r.Tags == nil {
		r.Tags = []string{}
	}
	r.Tags = slices.Clone(r.Tags)
	if _, err := a.issuedKV(ctx); err != nil {
		return err
	}
	return a.casIssued(ctx, r.PublicKey, func(cur *store.Issued, kept keptEntries) (store.Issued, bool, error) {
		if given && cur == nil {
			switch full, err := a.issuedFull(ctx, kept); {
			case err != nil:
				return store.Issued{}, false, err
			case full:
				return store.Issued{}, false, store.ErrKeyHistoryFull
			}
		}
		if checked && cur != nil {
			if cur.RevokedAt != "" {
				return store.Issued{}, false, store.ErrKeyRevoked
			}
			if cur.Address != r.Address {
				return store.Issued{}, false, store.ErrKeyBoundElsewhere
			}
			if store.PurposeClassChanged(cur.Purpose, r.Purpose) {
				return store.Issued{}, false, store.ErrKeyPurposeChanged
			}
		}
		next := r
		if cur != nil && cur.RevokedAt != "" {
			next.RevokedAt = cur.RevokedAt
		}
		return next, true, nil
	})
}

// MarkRevoked sets revoked_at (RFC 3339, UTC) on the record of publicKey if it is unset: it reads the record and
// writes it back with a revision check, retrying when it loses a race, so a concurrent RecordIssued loses no field.
// It never clears or moves a revoked_at already set, so it is idempotent. A key the record does not hold returns
// ErrNotRecorded. It is called after a revocation succeeded; the revocation does not depend on it.
func (a *Admin) MarkRevoked(ctx context.Context, publicKey string, at time.Time) error {
	if !nkeys.IsValidPublicUserKey(publicKey) {
		return fmt.Errorf("mash: issue record: %q is not a user public key", publicKey)
	}
	if _, err := a.js.KeyValue(ctx, store.IssuedBucket); errors.Is(err, jetstream.ErrBucketNotFound) {
		return ErrNotRecorded
	} else if err != nil {
		return fmt.Errorf("mash: issue record bucket: %w", err)
	}
	stamp := at.UTC().Format(time.RFC3339)
	return a.casIssued(ctx, publicKey, func(cur *store.Issued, _ keptEntries) (store.Issued, bool, error) {
		if cur == nil {
			return store.Issued{}, false, ErrNotRecorded
		}
		if cur.RevokedAt != "" {
			return *cur, false, nil
		}
		next := *cur
		next.RevokedAt = stamp
		return next, true, nil
	})
}

// issuedHistoryTo is every message the issue record keeps of last's key up to last, its newest one, oldest first. moved:
// the key's newest message is another one after the read, so older ones may have been dropped before they were read. It
// is not read again: a writer that does not stop would hold that up.
func (a *Admin) issuedHistoryTo(ctx context.Context, last storedmsg.StoredEntry) (all []storedmsg.StoredEntry, moved bool, err error) {
	r := a.stored(store.IssuedBucket)
	if all, err = r.HistoryTo(ctx, last); err != nil {
		return nil, false, err
	}
	if issuedScanned != nil {
		issuedScanned(last.Key)
	}
	now, err := r.Newest(ctx, last.Key)
	if err != nil && !errors.Is(err, jetstream.ErrKeyNotFound) {
		return nil, false, err
	}
	return all, now.Revision != last.Revision, nil
}

// issuedScanned is a test seam: it is called when the entries of a key were read.
var issuedScanned func(key string)

// signedIssued reads what the issue record keeps of key and gives the newest record the administrator signed, nil when
// there is none, with its revision, and the revision of the newest message of the key, whatever that is: a write replaces
// it. The other messages are nobody's word: anyone who may ask the server for a message can have one stored there. kept is
// what there is of the key when the newest is not signed.
func (a *Admin) signedIssued(ctx context.Context, key string) (rec *store.Issued, at, newest uint64, kept keptEntries, err error) {
	r := a.stored(store.IssuedBucket)
	last, err := r.Newest(ctx, key)
	if errors.Is(err, jetstream.ErrKeyNotFound) {
		return nil, 0, 0, kept, nil
	}
	if err != nil {
		return nil, 0, 0, kept, fmt.Errorf("mash: issue record %s: %w", key, err)
	}
	newest = last.Revision
	if last.Err != nil {
		all, moved, err := a.issuedHistoryTo(ctx, last)
		if err != nil {
			return nil, 0, 0, kept, fmt.Errorf("mash: issue record %s: %w", key, err)
		}
		kept.moved = moved
		for _, e := range all {
			kept.seqs = append(kept.seqs, e.Revision)
			newest = max(newest, e.Revision)
			if e.Err == nil {
				last = e
			}
		}
	}
	if last.Err != nil || last.Deleted {
		return nil, 0, newest, kept, nil
	}
	rec = &store.Issued{}
	if err := json.Unmarshal(last.Value, rec); err != nil {
		return nil, 0, 0, kept, fmt.Errorf("mash: issue record %s: unreadable entry", key)
	}
	return rec, last.Revision, newest, kept, nil
}

// casIssued is a read-modify-write of one record: change gets the current signed entry (nil when there is none, and
// kept as signedIssued gives it) and returns the entry to write and whether to write it. The write replaces the newest message read, and is tried again when
// another writer got there first.
func (a *Admin) casIssued(ctx context.Context, key string, change func(cur *store.Issued, kept keptEntries) (store.Issued, bool, error)) error {
	for try, lost := 0, 0; try < signedTries && lost < issuedCASTries; try++ {
		cur, at, rev, kept, err := a.signedIssued(ctx, key)
		if err != nil {
			return err
		}
		next, write, err := change(cur, kept)
		if err != nil {
			return err
		}
		if !write {
			return nil
		}
		b, err := json.Marshal(next)
		if err != nil {
			return err
		}
		if _, err = a.putSigned(ctx, store.IssuedBucket, key, b, rev); err == nil {
			return nil
		}
		if !isWrongLastSeq(err) {
			return fmt.Errorf("mash: issue record: %w", err)
		}
		if at == rev { // over an entry nobody signed only the number of tries counts
			lost++
		}
	}
	return fmt.Errorf("mash: issue record %s: changed by another writer too often; try again", key)
}

// isWrongLastSeq reports whether err is the stream's refusal of a write made at a stale revision.
func isWrongLastSeq(err error) bool {
	var apiErr *jetstream.APIError
	return errors.As(err, &apiErr) && apiErr.ErrorCode == jetstream.JSErrCodeStreamWrongLastSequence
}

// Issued reads the issue record: the latest signed entry of each key, sorted by key; a record with no purpose reads as
// store.PurposeIssue. present is false when the bucket does not exist (nothing was ever recorded). A key without a signed
// entry is left out (IssuedUnsigned counts them). A signed entry that cannot be decoded is an error: a check must not
// pass over a record it cannot read.
func (a *Admin) Issued(ctx context.Context) (recs []store.Issued, present bool, err error) {
	recs, _, present, err = a.IssuedUnsigned(ctx)
	return recs, present, err
}

// IssuedUnsigned is Issued with the number of keys that have entries and none the administrator signed.
func (a *Admin) IssuedUnsigned(ctx context.Context) (recs []store.Issued, unsigned int, present bool, err error) {
	recs, keys, present, err := a.IssuedUnsignedKeys(ctx)
	return recs, len(keys), present, err
}

// UnsignedKey is a key of the issue record that has entries and none the administrator signed. Full: signed ones may
// have been pushed out, now or before the record's history limit was raised.
type UnsignedKey struct {
	Key  string
	Full bool
}

// IssuedUnsignedKeys is Issued with the keys that have entries and none the administrator signed.
func (a *Admin) IssuedUnsignedKeys(ctx context.Context) (recs []store.Issued, unsigned []UnsignedKey, present bool, err error) {
	if _, err := a.js.KeyValue(ctx, store.IssuedBucket); errors.Is(err, jetstream.ErrBucketNotFound) {
		return nil, nil, false, nil
	} else if err != nil {
		return nil, nil, false, fmt.Errorf("mash: issue record bucket: %w", err)
	}
	keys, err := a.entryKeys(ctx, store.IssuedBucket)
	if err != nil {
		return nil, nil, true, fmt.Errorf("mash: issue record bucket: %w", err)
	}
	recs = make([]store.Issued, 0, len(keys))
	type entry struct {
		rec      store.Issued
		unsigned bool
		kept     keptEntries
	}
	read, errs := readEach(ctx, keys, func(ctx context.Context, k string) (entry, error) {
		if !nkeys.IsValidPublicUserKey(k) { // the administrator records keys only
			return entry{unsigned: true}, nil
		}
		r, found, kept, err := a.signedRecord(ctx, k)
		if err != nil || found {
			return entry{rec: r}, err
		}
		return entry{unsigned: true, kept: kept}, nil
	})
	var bucket *issuedCap
	for i, r := range read {
		switch {
		case errs[i] != nil:
			return nil, nil, true, errs[i]
		case r.unsigned:
			if len(r.kept.seqs) > 0 && bucket == nil { // asked once
				c, err := a.issuedCap(ctx)
				if err != nil {
					return nil, nil, true, err
				}
				bucket = &c
			}
			unsigned = append(unsigned, UnsignedKey{keys[i], len(r.kept.seqs) > 0 && bucket.mayHaveDropped(r.kept)})
		default:
			recs = append(recs, r.rec)
		}
	}
	return recs, unsigned, true, nil
}

// signedRecord is the newest signed record of key as the readers give it, with kept as signedIssued gives it.
func (a *Admin) signedRecord(ctx context.Context, key string) (store.Issued, bool, keptEntries, error) {
	r, _, _, kept, err := a.signedIssued(ctx, key)
	if err != nil || r == nil {
		return store.Issued{}, false, kept, err
	}
	if r.PublicKey != key {
		return store.Issued{}, false, kept, fmt.Errorf("mash: issue record %s: the entry names another key", key)
	}
	r.Purpose = r.EffectivePurpose() // a record from before the field is an ordinary issue
	return *r, true, kept, nil
}

// IssuedByKey returns the latest signed issue record of publicKey. found is false when there is none or the bucket does
// not exist; any failure (network, permission, cancelled context, JetStream) and a signed entry that cannot be decoded is
// an error.
func (a *Admin) IssuedByKey(ctx context.Context, publicKey string) (rec store.Issued, found bool, err error) {
	if _, err := a.js.KeyValue(ctx, store.IssuedBucket); errors.Is(err, jetstream.ErrBucketNotFound) {
		return store.Issued{}, false, nil
	} else if err != nil {
		return store.Issued{}, false, fmt.Errorf("mash: issue record bucket: %w", err)
	}
	rec, found, _, err = a.signedRecord(ctx, publicKey)
	return rec, found, err
}

// IssuedTimes is every issue time the record keeps of one key.
type IssuedTimes struct {
	// Latest is the newest revision's issued_at; Max is the greatest issued_at over all retained revisions. They differ
	// when a re-record of the same key (a reissue that keeps the key) carries an earlier time than a revision before it,
	// as after a clock rollback.
	Latest, Max time.Time
	// Revisions is how many signed revisions the bucket still holds of the key.
	Revisions int
	// Truncated is true when the history is at the bucket's cap: the oldest revisions may have been dropped, so Max
	// may not cover every credential ever recorded for the key. Only signed revisions count.
	Truncated bool
	// PushedOut is true when revisions that the administrator did not sign may have pushed out signed ones, or
	// when such a revision names a time ahead of now and of every signed one (aheadOfSigned). It is also set when no
	// signed one is left (found is false then).
	PushedOut bool
}

// aheadOfSigned reports whether an entry of all that nobody signed names an issue time after t, which is the latest signed
// one or now. An older mashctl signed no entry, and its clock may have stood ahead when it issued a credential. Its
// ordinary entries are not after now, and a revocation covers them. The time itself is not used: anyone may have
// written it.
func aheadOfSigned(all []storedmsg.StoredEntry, t time.Time) bool {
	return slices.ContainsFunc(all, func(e storedmsg.StoredEntry) bool {
		var rec store.Issued
		if e.Err == nil || json.Unmarshal(e.Unproven, &rec) != nil {
			return false
		}
		at, err := time.Parse(time.RFC3339, rec.IssuedAt)
		return err == nil && at.After(t)
	})
}

func later(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

// MalformedIssuedAtError is returned by IssuedHistoryByKey for a revision whose issued_at is missing or not an RFC 3339
// time.
type MalformedIssuedAtError struct {
	Key, Value string
	Revision   uint64
}

func (e *MalformedIssuedAtError) Error() string {
	return fmt.Sprintf("mash: issue record %s: revision %d has a missing or malformed issued_at (%q)", e.Key, e.Revision, e.Value)
}

// IncompleteHistoryError is returned by IssuedHistoryByKey for a key whose retained history cannot be shown to be
// complete: an older revision may have been dropped from the bucket before its history limit was raised.
type IncompleteHistoryError struct {
	Key      string
	Retained int
}

func (e *IncompleteHistoryError) Error() string {
	return fmt.Sprintf("mash: issue record %s: the retained history (%d revisions) cannot be shown to be complete", e.Key, e.Retained)
}

// historyProvable reports whether the revisions retained of a key (their stream sequences) can be shown to be all it
// ever had, from the bucket's marker: "full" always; "raised:N:S" when fewer than N of them are at or below S (nothing
// could have been dropped at a limit of N); no marker when fewer than store.IssuedMinHistory are retained.
func historyProvable(m store.IssuedMarker, seqs []uint64) bool {
	switch m.Kind {
	case "full":
		return true
	case "raised":
		n := 0
		for _, q := range seqs {
			if q <= m.Seq {
				n++
			}
		}
		return n < m.N
	}
	return len(seqs) < store.IssuedMinHistory
}

// issuedStatusFault is a test seam: a non-nil error it returns replaces the bucket status read in IssuedHistoryByKey.
var issuedStatusFault func() error

// issuedMarkerFault is a test seam: a non-nil error it returns stops initIssued between the limit raise and the marker
// write.
var issuedMarkerFault func() error

// IssuedHistoryByKey reads every retained signed revision of publicKey's issue record (up to the bucket's history cap,
// store.IssuedHistory) and returns the issue times they hold. A revision the administrator did not sign is left out: it
// can neither refuse nor allow anything. found is false when the key has no signed revision (t says only PushedOut then)
// or the bucket does not exist. Any failure, a signed revision that cannot be decoded or names another key, a revision that is not a plain write, and a revision whose
// issued_at is missing or not a time (*MalformedIssuedAtError) is an error: a check must not pass over a revision it
// cannot read. A key whose retained history cannot be shown complete from the bucket's marker (see
// store.IssuedMarkerKey) is an *IncompleteHistoryError.
func (a *Admin) IssuedHistoryByKey(ctx context.Context, publicKey string) (t IssuedTimes, found bool, err error) {
	if _, err := a.js.KeyValue(ctx, store.IssuedBucket); errors.Is(err, jetstream.ErrBucketNotFound) {
		return IssuedTimes{}, false, nil
	} else if err != nil {
		return IssuedTimes{}, false, fmt.Errorf("mash: issue record bucket: %w", err)
	}
	last, err := a.stored(store.IssuedBucket).Newest(ctx, publicKey)
	if errors.Is(err, jetstream.ErrKeyNotFound) {
		return IssuedTimes{}, false, nil
	}
	var all []storedmsg.StoredEntry
	var moved bool
	if err == nil {
		all, moved, err = a.issuedHistoryTo(ctx, last)
	}
	if err != nil {
		return IssuedTimes{}, false, fmt.Errorf("mash: issue record %s: %w", publicKey, err)
	}
	var hist []storedmsg.StoredEntry
	for _, e := range all {
		if e.Err == nil {
			hist = append(hist, e)
		}
	}
	// The bucket's own history cap and marker decide whether the oldest revisions may have been dropped, so a status that
	// cannot be read is an error: assuming the current cap could pass a key whose older, future-dated record was evicted.
	stream, err := a.js.Stream(ctx, store.IssuedStreamName)
	var info *jetstream.StreamInfo
	if err == nil {
		info, err = stream.Info(ctx)
	}
	if err == nil && issuedStatusFault != nil {
		err = issuedStatusFault()
	}
	if err != nil {
		return IssuedTimes{}, false, fmt.Errorf("mash: issue record bucket status: %w", err)
	}
	bucket := capOf(info.Config)
	limit, marker := bucket.limit, bucket.marker
	if bucket.merr != nil {
		return IssuedTimes{}, false, &IncompleteHistoryError{Key: publicKey, Retained: len(hist)}
	}
	seqs := func(es []storedmsg.StoredEntry) (out []uint64) {
		for _, e := range es {
			out = append(out, e.Revision)
		}
		return out
	}
	pushedOut := len(hist) < limit && bucket.mayHaveDropped(keptEntries{seqs(all), moved})
	if len(hist) == 0 {
		return IssuedTimes{PushedOut: pushedOut || aheadOfSigned(all, a.now())}, false, nil
	}
	if !historyProvable(marker, seqs(hist)) {
		return IssuedTimes{}, false, &IncompleteHistoryError{Key: publicKey, Retained: len(hist)}
	}
	for i, e := range hist {
		if e.Deleted {
			return IssuedTimes{}, false, fmt.Errorf("mash: issue record %s: revision %d is not a plain write", publicKey, e.Revision)
		}
		var rec store.Issued
		if err := json.Unmarshal(e.Value, &rec); err != nil {
			return IssuedTimes{}, false, fmt.Errorf("mash: issue record %s: unreadable entry", publicKey)
		}
		if rec.PublicKey != publicKey {
			return IssuedTimes{}, false, fmt.Errorf("mash: issue record %s: the entry names another key", publicKey)
		}
		at, perr := time.Parse(time.RFC3339, rec.IssuedAt)
		if perr != nil {
			return IssuedTimes{}, false, &MalformedIssuedAtError{Key: publicKey, Value: rec.IssuedAt, Revision: e.Revision}
		}
		at = at.UTC()
		if at.After(t.Max) {
			t.Max = at
		}
		if i == len(hist)-1 {
			t.Latest = at
		}
	}
	t.Revisions = len(hist)
	t.Truncated = len(hist) >= limit
	t.PushedOut = pushedOut || aheadOfSigned(all, later(t.Max, a.now()))
	return t, true, nil
}

// initIssued creates the issue record's bucket, or verifies an existing one. An existing bucket is altered in one way
// only: a per-key history below store.IssuedHistory (the first version kept 8) is raised to it, a stream update that
// loses no record. Everything else about it is only verified.
func (a *Admin) initIssued(ctx context.Context) error {
	_, err := a.js.KeyValue(ctx, store.IssuedBucket)
	switch {
	case errors.Is(err, jetstream.ErrBucketNotFound):
		if _, err := store.CreateIssuedBucket(ctx, a.js); err != nil {
			return fmt.Errorf("mash: bucket %s: %w", store.IssuedBucket, err)
		}
		return nil
	case err != nil:
		return fmt.Errorf("mash: bucket %s: %w", store.IssuedBucket, err)
	}
	if err := store.VerifyIssuedBucket(ctx, a.js); err != nil {
		return err
	}
	s, err := a.js.Stream(ctx, store.IssuedStreamName)
	if err != nil {
		return fmt.Errorf("mash: bucket %s: %w", store.IssuedBucket, err)
	}
	info, err := s.Info(ctx)
	if err != nil {
		return fmt.Errorf("mash: bucket %s: %w", store.IssuedBucket, err)
	}
	if info.Config.MaxMsgsPerSubject >= store.IssuedHistory {
		return nil
	}
	oldLimit := int(info.Config.MaxMsgsPerSubject)
	sc := info.Config // a copy of the whole config: DenyDelete, DenyPurge and the rest carry over
	sc.MaxMsgsPerSubject = store.IssuedHistory
	if _, err := a.js.UpdateStream(ctx, sc); err != nil {
		return fmt.Errorf("mash: bucket %s: raising the history to %d: %w", store.IssuedBucket, store.IssuedHistory, err)
	}
	// The marker records how the history limit was before the raise and where the stream stood, read AFTER the raise:
	// a write that landed before the raise, under the old limit, is at or below that sequence, so a key with fewer
	// than that many revisions at or below it lost none. A larger S only refuses more. An existing marker (a "raised"
	// one from an earlier run, or "full") is never replaced. If the second step fails the limit stays raised and the
	// marker stays absent, which is the legacy 8-revision rule: the error is returned so init does not look clean.
	if _, has := sc.Metadata[store.IssuedMarkerKey]; has {
		return nil
	}
	if issuedMarkerFault != nil {
		if err := issuedMarkerFault(); err != nil {
			return fmt.Errorf("mash: bucket %s: history raised to %d but the marker was not written (the legacy 8-revision rule applies; run init again after removing the cause): %w", store.IssuedBucket, store.IssuedHistory, err)
		}
	}
	after, err := s.Info(ctx)
	if err != nil {
		return fmt.Errorf("mash: bucket %s: history raised to %d but the marker was not written (the legacy 8-revision rule applies): %w", store.IssuedBucket, store.IssuedHistory, err)
	}
	mc := after.Config
	if _, has := mc.Metadata[store.IssuedMarkerKey]; has {
		return nil
	}
	md := make(map[string]string, len(mc.Metadata)+1)
	for k, v := range mc.Metadata {
		md[k] = v
	}
	md[store.IssuedMarkerKey] = store.IssuedMarkerRaised(oldLimit, after.State.LastSeq)
	mc.Metadata = md
	if _, err := a.js.UpdateStream(ctx, mc); err != nil {
		return fmt.Errorf("mash: bucket %s: history raised to %d but the marker was not written (the legacy 8-revision rule applies): %w", store.IssuedBucket, store.IssuedHistory, err)
	}
	return nil
}
