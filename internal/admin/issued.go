package admin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"time"

	"github.com/nats-io/nats.go/jetstream"
	"github.com/nats-io/nkeys"

	"github.com/bogworks/mash/internal/store"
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

// ErrKeyRevoked, ErrKeyBoundElsewhere and ErrKeyPurposeChanged are the refusals of RecordIssuedChecked.
var (
	ErrKeyRevoked        = store.ErrKeyRevoked
	ErrKeyBoundElsewhere = store.ErrKeyBoundElsewhere
	ErrKeyPurposeChanged = store.ErrKeyPurposeChanged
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
	return a.recordIssued(ctx, r, false)
}

// RecordIssuedChecked is RecordIssued with the issuing conditions made part of every compare-and-set attempt:
// when the record the write would follow has revoked_at set it fails with store.ErrKeyRevoked, and when that record is
// bound to another address it fails with store.ErrKeyBoundElsewhere, and when the write would move the key between the
// sender class (issue, rotation) and the probe class it fails with store.ErrKeyPurposeChanged; in each case nothing is written. The conditions
// are tested against the revision the write is made at, so a MarkRevoked or a second issuer's write that lands between
// a caller's earlier lookup and this write is seen, not overwritten. A caller hands a credential out only after this
// returns nil.
func (a *Admin) RecordIssuedChecked(ctx context.Context, r store.Issued) error {
	return a.recordIssued(ctx, r, true)
}

func (a *Admin) recordIssued(ctx context.Context, r store.Issued, checked bool) error {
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
	kv, err := a.issuedKV(ctx)
	if err != nil {
		return err
	}
	return a.casIssued(ctx, kv, r.PublicKey, func(cur *store.Issued) (store.Issued, bool, error) {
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
	kv, err := a.js.KeyValue(ctx, store.IssuedBucket)
	if errors.Is(err, jetstream.ErrBucketNotFound) {
		return ErrNotRecorded
	}
	if err != nil {
		return fmt.Errorf("mash: issue record bucket: %w", err)
	}
	stamp := at.UTC().Format(time.RFC3339)
	return a.casIssued(ctx, kv, publicKey, func(cur *store.Issued) (store.Issued, bool, error) {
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

// casIssued is a read-modify-write of one record: change gets the current entry (nil when there is none) and returns
// the entry to write and whether to write it. The write is Create or Update at the revision read, retried when
// another writer got there first. The entry written carries MaxIssuedAt: the greater of its own issued_at and the
// value carried from the entry it follows (see carriedMax), computed inside the attempt so the chain holds at the
// revision the write is made at.
func (a *Admin) casIssued(ctx context.Context, kv jetstream.KeyValue, key string, change func(cur *store.Issued) (store.Issued, bool, error)) error {
	for range issuedCASTries {
		var cur *store.Issued
		var rev uint64
		e, err := kv.Get(ctx, key)
		switch {
		case errors.Is(err, jetstream.ErrKeyNotFound):
		case err != nil:
			return fmt.Errorf("mash: issue record %s: %w", key, err)
		default:
			var c store.Issued
			if err := json.Unmarshal(e.Value(), &c); err != nil {
				return fmt.Errorf("mash: issue record %s: unreadable entry", key)
			}
			cur, rev = &c, e.Revision()
		}
		next, write, err := change(cur)
		if err != nil {
			return err
		}
		if !write {
			return nil
		}
		next.MaxIssuedAt, err = a.carriedMax(ctx, kv, key, cur, next.IssuedAt)
		if err != nil {
			return err
		}
		b, err := json.Marshal(next)
		if err != nil {
			return err
		}
		if cur == nil {
			_, err = kv.Create(ctx, key, b)
		} else {
			_, err = kv.Update(ctx, key, b, rev)
		}
		if err == nil {
			return nil
		}
		if errors.Is(err, jetstream.ErrKeyExists) || isWrongLastSeq(err) {
			continue
		}
		return fmt.Errorf("mash: issue record: %w", err)
	}
	return fmt.Errorf("mash: issue record %s: changed by another writer too often; try again", key)
}

// carriedMax is the max_issued_at for an entry with issued_at issuedAt that follows cur (nil for the key's first
// entry): the greatest issued_at over the key's entries up to and including it, as RFC 3339 UTC, or "" when that cannot
// be known. A first entry carries its own time; an entry after one that has a readable max_issued_at carries the
// greater of the two. After an entry with none (written by an older mashctl, or a malformed value) the key's history
// is read: when it is complete (not at the cap unless covered, no *IncompleteHistoryError, no *MalformedIssuedAtError) its Max starts
// the chain; otherwise the chain is not started and the result is "", so that key keeps the limit of an uncovered
// history. An issuedAt that is not a time also gives "": the write is not refused for it here.
func (a *Admin) carriedMax(ctx context.Context, kv jetstream.KeyValue, key string, cur *store.Issued, issuedAt string) (string, error) {
	at, err := time.Parse(time.RFC3339, issuedAt)
	if err != nil {
		return "", nil
	}
	at = at.UTC()
	if cur != nil {
		if m, err := time.Parse(time.RFC3339, cur.MaxIssuedAt); err == nil {
			if m.After(at) {
				at = m.UTC()
			}
			return at.Format(time.RFC3339), nil
		}
		t, found, err := a.issuedHistory(ctx, kv, key)
		var bad *MalformedIssuedAtError
		var incomplete *IncompleteHistoryError
		switch {
		case errors.As(err, &bad), errors.As(err, &incomplete):
			return "", nil
		case err != nil:
			return "", err
		case !found || (t.Truncated && !t.Covered):
			return "", nil
		}
		if t.Max.After(at) {
			at = t.Max
		}
	}
	return at.Format(time.RFC3339), nil
}

// isWrongLastSeq reports whether err is the stream's refusal of a write made at a stale revision.
func isWrongLastSeq(err error) bool {
	var apiErr *jetstream.APIError
	return errors.As(err, &apiErr) && apiErr.ErrorCode == jetstream.JSErrCodeStreamWrongLastSequence
}

// Issued reads the issue record: the latest entry of each key, sorted by key; a record with no purpose reads as store.PurposeIssue. present is false when the bucket does
// not exist (nothing was ever recorded). An entry that cannot be read or decoded is an error: a check must not pass
// over a record it cannot read.
func (a *Admin) Issued(ctx context.Context) (recs []store.Issued, present bool, err error) {
	recs, present, damaged, err := a.IssuedReadable(ctx)
	if err == nil && len(damaged) > 0 {
		return nil, true, damaged[0]
	}
	return recs, present, err
}

// DamagedEntryError is an entry of the issue record that cannot be used. Key is the user key it is kept under.
type DamagedEntryError struct{ Key, Reason string }

func (e *DamagedEntryError) Error() string {
	return fmt.Sprintf("mash: issue record %s: %s", e.Key, e.Reason)
}

// IssuedReadable is Issued for a caller that can go on without a damaged entry: recs are the entries that can be read,
// and damaged says, in key order, which cannot be decoded or name another key, each a *DamagedEntryError. A failed
// read of the bucket is still an error, one that stops part of the way included.
func (a *Admin) IssuedReadable(ctx context.Context) (recs []store.Issued, present bool, damaged []error, err error) {
	kv, err := a.js.KeyValue(ctx, store.IssuedBucket)
	if errors.Is(err, jetstream.ErrBucketNotFound) {
		return nil, false, nil, nil
	}
	if err != nil {
		return nil, false, nil, fmt.Errorf("mash: issue record bucket: %w", err)
	}
	entries, err := issuedEntries(ctx, kv)
	if err != nil {
		return nil, true, nil, fmt.Errorf("mash: issue record bucket: %w", err)
	}
	recs = make([]store.Issued, 0, len(entries))
	for _, e := range entries {
		k := e.Key()
		var r store.Issued
		if err := json.Unmarshal(e.Value(), &r); err != nil {
			damaged = append(damaged, &DamagedEntryError{Key: k, Reason: "unreadable entry"})
			continue
		}
		if r.PublicKey != k {
			damaged = append(damaged, &DamagedEntryError{Key: k, Reason: "the entry names another key"})
			continue
		}
		r.Purpose = r.EffectivePurpose() // a record from before the field is an ordinary issue
		recs = append(recs, r)
	}
	return recs, true, damaged, nil
}

// issuedEntries reads the latest entry of every key of kv, sorted by key and without the deleted ones, in one stream:
// the number of requests does not grow with the number of keys. A stream or a context that ends before the last entry
// is an error, so what it returns is always the whole record.
//
// The watcher's nil mark alone does not prove that. When a delivery is lost, nats.go starts its ordered consumer again
// from that place with every old revision, and it gives the mark after as many deliveries as there were keys, old
// revisions counted. So the end is the mark together with a last delivery after which the server had nothing pending.
// That delivery can be a delete, so deletes are asked for and left out here.
func issuedEntries(ctx context.Context, kv jetstream.KeyValue) ([]jetstream.KeyValueEntry, error) {
	w, err := kv.WatchAll(ctx)
	if err != nil {
		return nil, err
	}
	defer func() {
		if ctx.Err() == nil { // the client stops the watcher itself when its context ends
			_ = w.Stop()
		}
		// The client's delivery waits for room in the channel: take what is left until the client closes it.
		go func() {
			for range w.Updates() {
			}
		}()
	}()
	latest := map[string]jetstream.KeyValueEntry{}
	var pending uint64 // what the server had left to send after the last delivery
	for marked := false; !marked || pending > 0; {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case e, open := <-w.Updates():
			switch {
			case !open && ctx.Err() != nil:
				return nil, ctx.Err()
			case !open:
				return nil, errors.New("the read stopped before the last entry")
			case e == nil:
				marked = true
			default:
				pending = e.Delta()
				if old, seen := latest[e.Key()]; !seen || e.Revision() > old.Revision() {
					latest[e.Key()] = e
				}
			}
		}
	}
	entries := make([]jetstream.KeyValueEntry, 0, len(latest))
	for _, k := range slices.Sorted(maps.Keys(latest)) {
		if e := latest[k]; e.Operation() == jetstream.KeyValuePut {
			entries = append(entries, e)
		}
	}
	return entries, nil
}

// IssuedByKey returns the latest issue record of publicKey. found is false when the key is not recorded or the bucket
// does not exist (nothing was ever recorded: jetstream.ErrBucketNotFound and ErrKeyNotFound, and only those, mean
// absent); any other failure (network, permission, cancelled context, JetStream) and an entry that cannot be read or
// decoded is an error.
func (a *Admin) IssuedByKey(ctx context.Context, publicKey string) (rec store.Issued, found bool, err error) {
	kv, err := a.js.KeyValue(ctx, store.IssuedBucket)
	if errors.Is(err, jetstream.ErrBucketNotFound) {
		return store.Issued{}, false, nil
	}
	if err != nil {
		return store.Issued{}, false, fmt.Errorf("mash: issue record bucket: %w", err)
	}
	e, err := kv.Get(ctx, publicKey)
	if errors.Is(err, jetstream.ErrKeyNotFound) {
		return store.Issued{}, false, nil
	}
	if err != nil {
		return store.Issued{}, false, fmt.Errorf("mash: issue record %s: %w", publicKey, err)
	}
	if err := json.Unmarshal(e.Value(), &rec); err != nil {
		return store.Issued{}, false, fmt.Errorf("mash: issue record %s: unreadable entry", publicKey)
	}
	if rec.PublicKey != publicKey {
		return store.Issued{}, false, fmt.Errorf("mash: issue record %s: the entry names another key", publicKey)
	}
	rec.Purpose = rec.EffectivePurpose()
	return rec, true, nil
}

// FirstIssuedByKey returns the oldest retained issue record of publicKey: how the key came to be, which a later
// record of the same key (a renewal) does not change. found is as in IssuedByKey.
func (a *Admin) FirstIssuedByKey(ctx context.Context, publicKey string) (rec store.Issued, found bool, err error) {
	kv, err := a.js.KeyValue(ctx, store.IssuedBucket)
	if errors.Is(err, jetstream.ErrBucketNotFound) {
		return store.Issued{}, false, nil
	}
	if err != nil {
		return store.Issued{}, false, fmt.Errorf("mash: issue record bucket: %w", err)
	}
	hist, err := kv.History(ctx, publicKey)
	if errors.Is(err, jetstream.ErrKeyNotFound) || err == nil && len(hist) == 0 {
		return store.Issued{}, false, nil
	}
	if err != nil {
		return store.Issued{}, false, fmt.Errorf("mash: issue record %s: %w", publicKey, err)
	}
	if err := json.Unmarshal(hist[0].Value(), &rec); err != nil {
		return store.Issued{}, false, fmt.Errorf("mash: issue record %s: unreadable entry", publicKey)
	}
	if rec.PublicKey != publicKey {
		return store.Issued{}, false, fmt.Errorf("mash: issue record %s: the entry names another key", publicKey)
	}
	rec.Purpose = rec.EffectivePurpose()
	return rec, true, nil
}

// IssuedTimes is every issue time the record keeps of one key.
type IssuedTimes struct {
	// Latest is the newest revision's issued_at; Max is the greatest issued_at over all retained revisions. They differ
	// when a re-record of the same key (a reissue that keeps the key) carries an earlier time than a revision before it,
	// as after a clock rollback.
	Latest, Max time.Time
	// Renewed is the greatest issued_at over the retained revisions tagged store.IssuedTagRenew or
	// store.IssuedTagResigned; zero when none is.
	Renewed time.Time
	// Revisions is how many revisions the bucket still holds of the key.
	Revisions int
	// Truncated is true when the history is at the bucket's cap: the oldest revisions may have been dropped, so Max
	// may not cover every credential ever recorded for the key, unless Covered.
	Truncated bool
	// Covered is true when some retained revision carries a readable max_issued_at. Max also counts every retained
	// revision's max_issued_at, and each entry's max_issued_at covers every entry before it, so by induction a dropped
	// older revision cannot hold a later time than Max: Truncated does not weaken Max for a covered history.
	Covered bool
	// Limit is the most revisions the bucket keeps of one key. A key with Revisions at Limit-1 or more has no room for
	// another revision without dropping its oldest.
	Limit int
	// NextUnprovable is true when one more revision of the key would leave its history not provably complete
	// (historyProvable), so that every later read of it would be an *IncompleteHistoryError.
	NextUnprovable bool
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

// IssuedHistoryByKey reads every retained revision of publicKey's issue record (up to the bucket's history cap,
// store.IssuedHistory) and returns the issue times they hold. found is false when the key is not recorded or the bucket
// does not exist (jetstream.ErrBucketNotFound and ErrKeyNotFound, and only those, mean absent). Any other failure, a
// revision that cannot be decoded or names another key, a revision that is not a plain write, and a revision whose
// issued_at is missing or not a time (*MalformedIssuedAtError) is an error: a check must not pass over a revision it
// cannot read. A key whose retained history cannot be shown complete from the bucket's marker (see
// store.IssuedMarkerKey) is an *IncompleteHistoryError.
func (a *Admin) IssuedHistoryByKey(ctx context.Context, publicKey string) (t IssuedTimes, found bool, err error) {
	kv, err := a.js.KeyValue(ctx, store.IssuedBucket)
	if errors.Is(err, jetstream.ErrBucketNotFound) {
		return IssuedTimes{}, false, nil
	}
	if err != nil {
		return IssuedTimes{}, false, fmt.Errorf("mash: issue record bucket: %w", err)
	}
	return a.issuedHistory(ctx, kv, publicKey)
}

// issuedHistory is IssuedHistoryByKey on an open bucket.
func (a *Admin) issuedHistory(ctx context.Context, kv jetstream.KeyValue, publicKey string) (t IssuedTimes, found bool, err error) {
	hist, err := kv.History(ctx, publicKey)
	if errors.Is(err, jetstream.ErrKeyNotFound) {
		return IssuedTimes{}, false, nil
	}
	if err != nil {
		return IssuedTimes{}, false, fmt.Errorf("mash: issue record %s: %w", publicKey, err)
	}
	if len(hist) == 0 {
		return IssuedTimes{}, false, nil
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
	marker, err := store.ParseIssuedMarker(info.Config.Metadata)
	if err != nil {
		return IssuedTimes{}, false, &IncompleteHistoryError{Key: publicKey, Retained: len(hist)}
	}
	limit := store.IssuedHistory
	if h := int(info.Config.MaxMsgsPerSubject); h > 0 && h < limit {
		limit = h // a bucket from before `mashctl init` raised it keeps fewer
	}
	seqs := make([]uint64, 0, len(hist))
	for _, e := range hist {
		seqs = append(seqs, e.Revision())
	}
	if !historyProvable(marker, seqs) {
		return IssuedTimes{}, false, &IncompleteHistoryError{Key: publicKey, Retained: len(hist)}
	}
	for i, e := range hist {
		if e.Operation() != jetstream.KeyValuePut {
			return IssuedTimes{}, false, fmt.Errorf("mash: issue record %s: revision %d is not a plain write", publicKey, e.Revision())
		}
		var rec store.Issued
		if err := json.Unmarshal(e.Value(), &rec); err != nil {
			return IssuedTimes{}, false, fmt.Errorf("mash: issue record %s: unreadable entry", publicKey)
		}
		if rec.PublicKey != publicKey {
			return IssuedTimes{}, false, fmt.Errorf("mash: issue record %s: the entry names another key", publicKey)
		}
		at, perr := time.Parse(time.RFC3339, rec.IssuedAt)
		if perr != nil {
			return IssuedTimes{}, false, &MalformedIssuedAtError{Key: publicKey, Value: rec.IssuedAt, Revision: e.Revision()}
		}
		at = at.UTC()
		if at.After(t.Max) {
			t.Max = at
		}
		if (slices.Contains(rec.Tags, store.IssuedTagRenew) || slices.Contains(rec.Tags, store.IssuedTagResigned)) && at.After(t.Renewed) {
			t.Renewed = at
		}
		if m, merr := time.Parse(time.RFC3339, rec.MaxIssuedAt); merr == nil {
			t.Covered = true
			if m = m.UTC(); m.After(t.Max) {
				t.Max = m
			}
		}
		if i == len(hist)-1 {
			t.Latest = at
		}
	}
	t.Revisions = len(hist)
	t.Truncated = len(hist) >= limit
	t.Limit = limit
	// The next revision gets a stream sequence above every one there is. A history at its limit would also drop one;
	// with no marker and a limit of store.IssuedMinHistory it is already unprovable and does not get here.
	t.NextUnprovable = !historyProvable(marker, append(seqs, math.MaxUint64))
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
