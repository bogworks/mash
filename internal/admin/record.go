package admin

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/bogworks/mash/internal/config"
	"github.com/bogworks/mash/internal/store"
	"github.com/bogworks/mash/internal/storedmsg"
)

// ErrDamaged is matched by the error of a directory entry that is there but is no record of its endpoint.
var ErrDamaged = errors.New("the directory record is damaged")

// DamagedError is the error of such an entry: its key, its revision as the server gives it, and why it is no record.
type DamagedError struct {
	Key      string
	Revision uint64
	Err      error
}

func (e *DamagedError) Error() string {
	return fmt.Sprintf("the directory record %s is damaged: %v", config.Clean(e.Key), e.Err)
}
func (e *DamagedError) Unwrap() error        { return e.Err }
func (e *DamagedError) Is(target error) bool { return target == ErrDamaged }

// directoryRecord is a directory record as it was read: the record, the JSON it was parsed from and its revision.
type directoryRecord struct {
	store.Record
	value    []byte
	revision uint64
}

// readRecord reads the directory record under key. Everything in this package that uses the value of a directory entry
// reads it here: a direct get shows the headers the entry was stored with, which the KV client does not, and the
// revision is the server's. A missing or deleted key is jetstream.ErrKeyNotFound; an entry that is no record is a
// *DamagedError. Any other error is a failed read.
func (a *Admin) readRecord(ctx context.Context, key string) (directoryRecord, error) {
	v, rev, err := a.readEntry(ctx, key)
	if err != nil && !errors.Is(err, storedmsg.ErrNotEntry) {
		return directoryRecord{}, err
	}
	var rec store.Record
	if err != nil {
		err = fmt.Errorf("directory %s: %w", key, err)
	} else {
		rec, err = store.ParseRecord(key, v)
	}
	if err != nil {
		return directoryRecord{}, &DamagedError{Key: key, Revision: rev, Err: err}
	}
	return directoryRecord{Record: rec, value: v, revision: rev}, nil
}

// validKey is the names a KV client accepts for a key: a key becomes part of a subject.
var validKey = regexp.MustCompile(`^[-/_=.a-zA-Z0-9]+$`)

// readEntry reads the newest value of key in the directory with a direct get. A missing or deleted key is
// jetstream.ErrKeyNotFound, a message that is no entry storedmsg.ErrNotEntry with its revision.
func (a *Admin) readEntry(ctx context.Context, key string) ([]byte, uint64, error) {
	if !validKey.MatchString(key) {
		return nil, 0, jetstream.ErrInvalidKey
	}
	m, err := storedmsg.Request(ctx, a.nc, "$JS.API.DIRECT.GET.KV_"+store.DirectoryBucket+".$KV."+store.DirectoryBucket+"."+key, nil)
	if err != nil {
		return nil, 0, err
	}
	v, _, rev, op, err := storedmsg.ParseKV(m)
	if err != nil {
		return nil, rev, err
	}
	if op == "DEL" || op == "PURGE" {
		return nil, rev, jetstream.ErrKeyNotFound
	}
	return v, rev, nil
}

// entryKeys lists every key that has a message in the directory, sorted; a deleted key is one of them. The KV client's own
// list leaves out a key whose newest message only looks like a delete marker.
func (a *Admin) entryKeys(ctx context.Context) ([]string, error) {
	s, err := a.js.Stream(ctx, "KV_"+store.DirectoryBucket)
	if err != nil {
		return nil, err
	}
	prefix := "$KV." + store.DirectoryBucket + "."
	info, err := s.Info(ctx, jetstream.WithSubjectFilter(prefix+">"))
	if err != nil {
		return nil, err
	}
	keys := make([]string, 0, len(info.State.Subjects))
	for subj := range info.State.Subjects {
		keys = append(keys, strings.TrimPrefix(subj, prefix))
	}
	slices.Sort(keys)
	return keys, nil
}
