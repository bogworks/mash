package admin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/bogworks/mash/internal/sap"
	"github.com/bogworks/mash/internal/store"
	"github.com/bogworks/mash/internal/storedmsg"
)

// StoredRecord is a directory entry as it is stored, signed or not. Only scripts/signrecords reads entries this way: what
// an unsigned one says is a claim, to be compared with a source that the administrator trusts.
type StoredRecord struct {
	Key      string
	Revision uint64 // what a new entry replaces
	Missing  bool   // no entry, or a deleted one
	Signed   bool
	Record   store.Record
	Err      error // the value is no record of an endpoint under Key
}

// StoredRecords is the StoredRecord of every key of the directory, sorted; deleted keys are left out.
func (a *Admin) StoredRecords(ctx context.Context) ([]StoredRecord, error) {
	keys, err := a.entryKeys(ctx, store.DirectoryBucket)
	if err != nil {
		return nil, fmt.Errorf("mash: directory: %w", err)
	}
	out := make([]StoredRecord, 0, len(keys))
	read, errs := readEach(ctx, keys, a.StoredRecord)
	for i, r := range read {
		if errs[i] != nil {
			return nil, errs[i]
		}
		if !r.Missing {
			out = append(out, r)
		}
	}
	return out, nil
}

// StoredRecord reads the entry under key. An error is a failed read; an entry that is no record has Err set.
func (a *Admin) StoredRecord(ctx context.Context, key string) (StoredRecord, error) {
	r := StoredRecord{Key: key}
	if !storedmsg.Name(key) {
		r.Err = errNoName
		return r, nil
	}
	e, err := a.stored(store.DirectoryBucket).Newest(ctx, key)
	r.Revision = e.Revision
	switch {
	case errors.Is(err, jetstream.ErrKeyNotFound):
		r.Missing = true
		return r, nil
	case err != nil:
		return r, fmt.Errorf("mash: directory %s: %w", key, err)
	case e.Deleted:
		r.Missing = true
		return r, nil
	}
	val := e.Value
	if r.Signed = e.Err == nil; !r.Signed {
		val = e.Unproven
	}
	r.Record, r.Err = store.ParseRecord(key, val)
	return r, nil
}

// SignableLocked is nil when addr may get a signed entry: it has an inbox and no signed entry in the list of retired names
// holds it. An unsigned entry there does not stop it: a removal cancels the key first, and the caller checks that.
func (a *Admin) SignableLocked(ctx context.Context, l NameLock, addr sap.Address) error {
	if l.l == nil || l.l.name != addr.Flat() {
		return fmt.Errorf("mash: the lock held is not %s's", addr.Flat())
	}
	pm, _, err := a.readMarker(ctx, addr.Flat())
	if err != nil {
		return err
	}
	if pm != nil && !pm.unsigned {
		return fmt.Errorf("mash: endpoint %s is being or was removed (since %s)", addr, pm.m.RetiredAt)
	}
	if _, err := a.js.Stream(ctx, addr.InboxStream()); errors.Is(err, jetstream.ErrStreamNotFound) {
		return fmt.Errorf("mash: endpoint %s has no inbox", addr)
	} else if err != nil {
		return fmt.Errorf("mash: inbox of %s: %w", addr, err)
	}
	return nil
}

// SignRecordLocked writes rec, whose user key the caller has confirmed, as the signed entry of its address in place of
// revision rev. It refuses what SignableLocked refuses.
func (a *Admin) SignRecordLocked(ctx context.Context, l NameLock, addr sap.Address, rec store.Record, rev uint64) error {
	flat := addr.Flat()
	if err := a.SignableLocked(ctx, l, addr); err != nil {
		return err
	}
	val, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	if _, err := store.ParseRecord(flat, val); err != nil {
		return err
	}
	if err := l.l.check(ctx); err != nil {
		return err
	}
	if err := a.putRecord(ctx, flat, val, rev); isRevisionConflict(err) {
		return fmt.Errorf("mash: endpoint %s: %w", addr, ErrRecordChanged)
	} else if err != nil {
		return fmt.Errorf("mash: directory record: %w", err)
	}
	return nil
}
