package admin

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/nats-io/nats.go/jetstream"
	"github.com/nats-io/nkeys"

	"github.com/bogworks/mash/internal/config"
	"github.com/bogworks/mash/internal/sap"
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

// AccountKey is the account's identity key, which signs every entry of the directory, the issue record and the list of
// retired names. Public checks an entry and comes from the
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
		return directoryRecord{}, &DamagedError{Key: key, Err: nameError(key)}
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
	_, err := a.putSigned(ctx, store.DirectoryBucket, key, val, rev)
	return err
}

// putSigned writes val as the signed entry key of bucket in place of the revision rev, and gives the new revision.
func (a *Admin) putSigned(ctx context.Context, bucket, key string, val []byte, rev uint64) (uint64, error) {
	if a.key.Open == nil {
		return 0, errNoAccountKey
	}
	kp, err := a.key.Open()
	if err != nil {
		return 0, err
	}
	defer kp.Wipe()
	if pub, err := kp.PublicKey(); err != nil {
		return 0, err
	} else if pub != a.key.Public {
		return 0, errOtherAccount
	}
	return storedmsg.PutEntry(ctx, a.js, kp, bucket, key, val, rev)
}

// stored reads the signed entries of bucket: the issue record or the list of retired names.
func (a *Admin) stored(bucket string) storedmsg.StoredReader {
	return storedmsg.StoredReader{Conn: a.nc, Bucket: bucket, Account: a.key.Public}
}

// signedTries is how often a write is tried again when another entry came first. The lock keeps other administrators
// away from a name; what comes first then is an entry nobody signed. A writer that does not stop wins every time, so a
// removal does not depend on it before the endpoint's key is cancelled (beginRetire).
const signedTries = 20

var (
	errNoAccountKey = errors.New("mash: no account key to sign the entry with")
	errOtherAccount = errors.New("mash: the account key is of another account than the admin credentials; nothing was changed")
)

// validKey is the names a KV client accepts for a key: a key becomes part of a subject. The server stores entries under
// other names too. Such an entry is a damaged one, so that it does not hold up the others.
var validKey = regexp.MustCompile(`^[-/_=.a-zA-Z0-9]+$`)

var (
	errNoName = errors.New("not the name of an endpoint")
	// errWildcardName: a purge of such a name would take out every entry it matches, and single messages of a bucket
	// cannot be deleted. So nobody is told to remove it, and it is no fault that a check reports.
	errWildcardName = errors.New("not the name of an endpoint; it does no harm and cannot be removed by itself: leave it")
)

// nameError is why key, which validKey does not match, is no name.
func nameError(key string) error {
	if storedmsg.Wildcard(key) {
		return errWildcardName
	}
	return errNoName
}

// entryKeys lists every key that has a message in bucket, sorted; a deleted key is one of them. The KV client's own
// list leaves out a key whose newest message only looks like a delete marker.
func (a *Admin) entryKeys(ctx context.Context, bucket string) ([]string, error) {
	s, err := a.js.Stream(ctx, "KV_"+bucket)
	if err != nil {
		return nil, err
	}
	prefix := "$KV." + bucket + "."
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

// readLease is the newest value in the lease key name. The session that holds the lease wrote it, unsigned, so whatever
// stands there counts, also a message that the KV client cannot read. Without one, or when the newest message deletes the
// key, it is jetstream.ErrKeyNotFound.
func (a *Admin) readLease(ctx context.Context, name string) ([]byte, error) {
	e, err := a.stored(store.LeaseBucket).Newest(ctx, name)
	switch {
	case err != nil:
		return nil, err
	case e.Deleted:
		return nil, jetstream.ErrKeyNotFound
	case e.Err != nil:
		return e.Unproven, nil
	}
	return e.Value, nil
}

// readConcurrency bounds the requests in flight when a whole bucket is read. An endpoint can add keys, so one request
// after the other could take longer than a command has. With 256, a full issue record is read within the share that a
// delete gives it, also over a link with a round trip of 40 ms.
const readConcurrency = 256

// readEach calls read for every key, up to readConcurrency at a time, and gives the answers in the order of keys.
func readEach[T any](ctx context.Context, keys []string, read func(context.Context, string) (T, error)) ([]T, []error) {
	out, errs := make([]T, len(keys)), make([]error, len(keys))
	var wg sync.WaitGroup
	sem := make(chan struct{}, readConcurrency)
	for i, k := range keys {
		sem <- struct{}{}
		wg.Go(func() {
			defer func() { <-sem }()
			out[i], errs[i] = read(ctx, k)
		})
	}
	wg.Wait()
	return out, errs
}

// Record is the directory record of addr, and whether it has one. An entry that is no record is a *DamagedError. It reads
// that one entry, so what else the directory holds does not matter.
func (a *Admin) Record(ctx context.Context, addr sap.Address) (rec store.Record, found bool, err error) {
	if _, err := a.dir(ctx); err != nil {
		return store.Record{}, false, err
	}
	r, err := a.readRecord(ctx, addr.Flat())
	switch {
	case errors.Is(err, jetstream.ErrKeyNotFound):
		return store.Record{}, false, nil
	case err != nil && !errors.Is(err, ErrDamaged):
		return store.Record{}, false, wordUnavailable(fmt.Errorf("directory %s: %w", addr.Flat(), err))
	case err != nil:
		return store.Record{}, false, err
	}
	return r.Record, true, nil
}
