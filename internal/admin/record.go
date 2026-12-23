package admin

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/nats-io/nats.go/jetstream"
	"github.com/nats-io/nkeys"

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

// AccountKey is the account's identity key, which signs every directory entry. Public checks an entry and comes from the
// administrator's own files, never from the server. Open gives the key pair; it is called for a write only, and the
// caller wipes the pair.
type AccountKey struct {
	Public string
	Open   func() (nkeys.KeyPair, error)
}

// directoryRecord is a directory record as it was read: the record, the JSON it was parsed from and its revision.
type directoryRecord struct {
	store.Record
	value    []byte
	revision uint64
}

// readRecord reads the directory record under key: an entry signed by the account (storedmsg.ReadEntry). Everything in
// this package that uses the value of a directory entry reads it here. A missing or deleted key is
// jetstream.ErrKeyNotFound, with the revision that a new entry replaces; an entry that is no signed record is a
// *DamagedError. Any other error is a failed read.
func (a *Admin) readRecord(ctx context.Context, key string) (directoryRecord, error) {
	if !validKey.MatchString(key) {
		return directoryRecord{}, jetstream.ErrInvalidKey
	}
	m, err := storedmsg.Request(ctx, a.nc, "$JS.API.DIRECT.GET.KV_"+store.DirectoryBucket+".$KV."+store.DirectoryBucket+"."+key, nil)
	if err != nil {
		return directoryRecord{}, err
	}
	e, err := storedmsg.ReadEntry(m, store.DirectoryBucket, key, a.key.Public)
	if err != nil && !errors.Is(err, storedmsg.ErrNotEntry) {
		return directoryRecord{}, err
	}
	if err == nil && e.Deleted {
		return directoryRecord{revision: e.Revision}, jetstream.ErrKeyNotFound
	}
	var rec store.Record
	if err != nil {
		err = fmt.Errorf("directory %s: %w", key, err)
	} else {
		rec, err = store.ParseRecord(key, e.Value)
	}
	if err != nil {
		return directoryRecord{}, &DamagedError{Key: key, Revision: e.Revision, Err: err}
	}
	return directoryRecord{Record: rec, value: e.Value, revision: e.Revision}, nil
}

// putRecord writes val as the signed entry key of the directory. It is the only writer of directory entries. rev is the
// revision it replaces, as readRecord gave it; when the key moved since, the error is isRevisionConflict.
func (a *Admin) putRecord(ctx context.Context, key string, val []byte, rev uint64) error {
	if a.key.Open == nil {
		return errNoAccountKey
	}
	kp, err := a.key.Open()
	if err != nil {
		return err
	}
	defer kp.Wipe()
	if pub, err := kp.PublicKey(); err != nil {
		return err
	} else if pub != a.key.Public {
		return errOtherAccount
	}
	_, err = storedmsg.PutEntry(ctx, a.js, kp, store.DirectoryBucket, key, val, rev)
	return err
}

var (
	errNoAccountKey = errors.New("mash: no account key to sign the directory record with")
	errOtherAccount = errors.New("mash: the account key is of another account than the admin credentials; nothing was changed")
)

// validKey is the names a KV client accepts for a key: a key becomes part of a subject.
var validKey = regexp.MustCompile(`^[-/_=.a-zA-Z0-9]+$`)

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
