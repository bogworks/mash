package admin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/bogworks/mash/internal/sap"
	"github.com/bogworks/mash/internal/store"
	"github.com/bogworks/mash/internal/storedmsg"
)

// AuditConsumer is the drain state of an inbox stream's durable consumer (store.Consumer).
type AuditConsumer struct {
	Pending    uint64 // messages not yet delivered
	AckPending int    // delivered and not yet acknowledged

	DeliverPolicy  string   // all, last, new, by_start_sequence, by_start_time or last_per_subject
	StartSeq       uint64   // the configured start sequence (0 unless by_start_sequence)
	StartTime      string   // the configured start time, RFC 3339 UTC (empty unless by_start_time)
	FilterSubjects []string // the configured filter subject(s), sorted; empty when unfiltered
	AckFloor       uint64   // the stream sequence at or below which every message is acknowledged
	Delivered      uint64   // the highest stream sequence delivered

	DeliveredConsumer uint64     // the consumer sequence of the last delivery
	AckFloorConsumer  uint64     // the consumer sequence of the ack floor
	DeliveredLast     *time.Time // when the last delivery was made; nil when the server reports none
	AckFloorLast      *time.Time // when the ack floor last moved; nil when the server reports none
	NumRedelivered    int        // messages redelivered and not yet acknowledged
	Created           time.Time  // when the consumer was created; zero when the server reports none
}

// AuditStream is what the server shows of one inbox stream.
type AuditStream struct {
	Name      string // the stream name, inbox-<key>
	Msgs      uint64
	FirstSeq  uint64
	LastSeq   uint64
	Bytes     uint64    // bytes the stream stores
	MaxBytes  int64     // the stream's configured byte cap; 0 or less when it reports none
	Created   time.Time // when the stream was created; zero when the server reports none
	LastTime  time.Time // when the stream last stored a message; zero for a stream that never held one
	Subjects  []string  // as configured; for a suspended stream the parked subject
	Suspended bool
	Deliver   *AuditConsumer // nil when the stream has no deliver consumer
}

// AuditBadRecord is a directory key whose entry is no record.
type AuditBadRecord struct {
	Key   string
	Error string
	Err   error // Error's error: why the entry is no record
}

// NoneUsable is the one line that says why the directory has entries and none is usable, "" when one is or it is empty.
// server is the server's version.
func (s AuditSnapshot) NoneUsable(server string) string {
	errs := make([]error, len(s.BadRecords))
	for i, b := range s.BadRecords {
		errs[i] = b.Err
	}
	return noneUsable(len(s.Records), errs, server)
}

// AuditLease is one lease key. Tombstone is the fence a deprovision leaves until it expires.
type AuditLease struct {
	Key       string
	Tombstone bool
}

// AuditSnapshot is mash's side of the population as the server holds it, each list sorted. It is read only.
type AuditSnapshot struct {
	Records    []store.Record // sorted by directory key
	BadRecords []AuditBadRecord
	Streams    []AuditStream // every inbox-* stream, sorted by name
	Leases     []AuditLease  // every lease key except the admin locks, sorted by key
	Retired    AuditRetired  // the retired-name bucket

	IssuedBytes    uint64 // bytes the issue record's stream stores; 0 when there is none
	IssuedMaxBytes int64  // its configured cap; 0 when it reports none

	LeaseRollup bool   // the lease bucket exists and its stream still allows rollup writes (it has not been hardened)
	LeaseError  string // the lease bucket exists and its stream configuration could not be read; empty otherwise
}

// NoneUsable is AuditSnapshot.NoneUsable for what List returned: the number of its records, and its bad records.
func NoneUsable(records int, bad []BadRecord, server string) string {
	errs := make([]error, len(bad))
	for i, b := range bad {
		errs[i] = b.Err
	}
	return noneUsable(records, errs, server)
}

func noneUsable(records int, errs []error, server string) string {
	if records > 0 {
		return ""
	}
	errs = slices.DeleteFunc(errs, func(err error) bool { return errors.Is(err, errWildcardName) })
	return storedmsg.NoneUsable(errs, server)
}

// AuditRetiredMarker is one key of the retired-name bucket: the marker, or why its value could not be read.
type AuditRetiredMarker struct {
	Key    string
	Marker store.Retired
	Error  string // set when the value does not parse; Marker is then empty
	// Unsigned: the administrator did not sign it, so Marker is empty. The name is blocked all the same.
	Unsigned bool
}

// AuditRetired is the retired-name bucket as the server holds it. Present is false when there is no bucket (no
// retirement ever happened, or the deployment predates it); the audit never creates it.
type AuditRetired struct {
	Present     bool
	Markers     []AuditRetiredMarker // sorted by key
	Bytes       uint64               // bytes the bucket's stream stores
	MaxBytes    int64                // the bucket's configured cap; 0 when it reports none
	ConfigError string               // store.VerifyRetiredStatus's refusal, empty when the bucket is as mash makes it
}

// Audit reads the directory, the inbox streams and the lease keys and changes nothing. A value that does not parse
// is reported in BadRecords, not as an error, so one damaged record does not hide the rest. A key or stream that
// disappears while it is read is skipped.
func (a *Admin) Audit(ctx context.Context) (AuditSnapshot, error) {
	var snap AuditSnapshot
	if _, err := a.dir(ctx); err != nil {
		return snap, err
	}
	keys, err := a.entryKeys(ctx, store.DirectoryBucket)
	if err != nil {
		return snap, fmt.Errorf("mash: directory: %w", err)
	}
	read, errs := readEach(ctx, keys, a.readRecord)
	for i, k := range keys {
		r, err := read[i], errs[i]
		if errors.Is(err, jetstream.ErrKeyNotFound) {
			continue
		}
		var damaged *DamagedError
		if errors.As(err, &damaged) {
			snap.BadRecords = append(snap.BadRecords, AuditBadRecord{Key: k, Error: damaged.Err.Error(), Err: damaged.Err})
			continue
		}
		if err != nil {
			return snap, fmt.Errorf("mash: directory %s: %w", k, err)
		}
		snap.Records = append(snap.Records, r.Record)
	}

	if snap.Retired, err = a.auditRetired(ctx); err != nil {
		return snap, err
	}
	switch s, err := a.js.Stream(ctx, store.IssuedStreamName); {
	case err == nil:
		i := s.CachedInfo()
		snap.IssuedBytes, snap.IssuedMaxBytes = i.State.Bytes, max(i.Config.MaxBytes, 0)
	case !errors.Is(err, jetstream.ErrStreamNotFound):
		return snap, fmt.Errorf("mash: stream %s: %w", store.IssuedStreamName, err)
	}

	names := a.js.StreamNames(ctx)
	var streams []string
	for n := range names.Name() {
		if strings.HasPrefix(n, sap.InboxStream("")) {
			streams = append(streams, n)
		}
	}
	if err := names.Err(); err != nil {
		return snap, fmt.Errorf("mash: list streams: %w", err)
	}
	slices.Sort(streams)
	for _, n := range streams {
		s, err := a.js.Stream(ctx, n)
		if errors.Is(err, jetstream.ErrStreamNotFound) {
			continue
		}
		if err != nil {
			return snap, fmt.Errorf("mash: stream %s: %w", n, err)
		}
		info, err := s.Info(ctx)
		if err != nil {
			return snap, fmt.Errorf("mash: stream %s: %w", n, err)
		}
		st := AuditStream{Name: n, Msgs: info.State.Msgs, FirstSeq: info.State.FirstSeq, LastSeq: info.State.LastSeq, Bytes: info.State.Bytes, MaxBytes: info.Config.MaxBytes, LastTime: info.State.LastTime, Created: info.Created,
			Subjects: slices.Clone(info.Config.Subjects)}
		slices.Sort(st.Subjects)
		_, st.Suspended = suspendedSubjects(strings.TrimPrefix(n, sap.InboxStream("")), info.Config)
		c, err := s.Consumer(ctx, store.Consumer)
		switch {
		case errors.Is(err, jetstream.ErrConsumerNotFound):
		case err != nil:
			return snap, fmt.Errorf("mash: stream %s consumer: %w", n, err)
		default:
			ci, err := c.Info(ctx)
			if err != nil {
				return snap, fmt.Errorf("mash: stream %s consumer: %w", n, err)
			}
			cc := ci.Config
			ac := &AuditConsumer{Pending: ci.NumPending, AckPending: ci.NumAckPending, DeliverPolicy: deliverPolicyName(cc.DeliverPolicy),
				StartSeq: cc.OptStartSeq, AckFloor: ci.AckFloor.Stream, Delivered: ci.Delivered.Stream,
				DeliveredConsumer: ci.Delivered.Consumer, AckFloorConsumer: ci.AckFloor.Consumer,
				DeliveredLast: ci.Delivered.Last, AckFloorLast: ci.AckFloor.Last, NumRedelivered: ci.NumRedelivered, Created: ci.Created}
			if cc.OptStartTime != nil {
				ac.StartTime = cc.OptStartTime.UTC().Format(time.RFC3339)
			}
			if cc.FilterSubject != "" {
				ac.FilterSubjects = append(ac.FilterSubjects, cc.FilterSubject)
			}
			ac.FilterSubjects = append(ac.FilterSubjects, cc.FilterSubjects...)
			slices.Sort(ac.FilterSubjects)
			st.Deliver = ac
		}
		snap.Streams = append(snap.Streams, st)
	}

	_, err = a.js.KeyValue(ctx, store.LeaseBucket)
	if errors.Is(err, jetstream.ErrBucketNotFound) {
		return snap, nil
	}
	if err != nil {
		return snap, fmt.Errorf("mash: lease bucket: %w", err)
	}
	switch verr := store.VerifyLeaseBucket(ctx, a.js); {
	case verr == nil:
	case errors.Is(verr, store.ErrLeaseBucketRollup):
		snap.LeaseRollup = true
	default:
		snap.LeaseError = verr.Error()
	}
	lkeys, err := a.entryKeys(ctx, store.LeaseBucket)
	if err != nil {
		return snap, fmt.Errorf("mash: lease bucket: %w", err)
	}
	// Neither an administrator's lock nor a key that is no name is an endpoint's lease. Both expire.
	lkeys = slices.DeleteFunc(lkeys, func(k string) bool {
		return strings.HasPrefix(k, lockKeyPrefix) || !validKey.MatchString(k)
	})
	values, errs := readEach(ctx, lkeys, a.readLease)
	for i, k := range lkeys {
		if errors.Is(errs[i], jetstream.ErrKeyNotFound) {
			continue
		}
		if errs[i] != nil {
			return snap, fmt.Errorf("mash: lease %s: %w", k, errs[i])
		}
		var lv struct {
			Deprovisioned bool `json:"deprovisioned"`
		}
		_ = json.Unmarshal(values[i], &lv)
		snap.Leases = append(snap.Leases, AuditLease{Key: k, Tombstone: lv.Deprovisioned})
	}
	return snap, nil
}

func deliverPolicyName(p jetstream.DeliverPolicy) string {
	switch p {
	case jetstream.DeliverAllPolicy:
		return "all"
	case jetstream.DeliverLastPolicy:
		return "last"
	case jetstream.DeliverNewPolicy:
		return "new"
	case jetstream.DeliverByStartSequencePolicy:
		return "by_start_sequence"
	case jetstream.DeliverByStartTimePolicy:
		return "by_start_time"
	case jetstream.DeliverLastPerSubjectPolicy:
		return "last_per_subject"
	}
	return fmt.Sprintf("unknown(%d)", int(p))
}

// auditRetired reads the retired-name bucket and changes nothing: unlike the provisioning path it never creates a
// missing bucket. A bucket whose configuration fails store.VerifyRetiredStatus is still read; the refusal is returned
// in ConfigError so the audit reports it instead of failing.
func (a *Admin) auditRetired(ctx context.Context) (AuditRetired, error) {
	var out AuditRetired
	kv, err := a.js.KeyValue(ctx, store.RetiredBucket)
	if errors.Is(err, jetstream.ErrBucketNotFound) {
		return out, nil
	}
	if err != nil {
		return out, fmt.Errorf("mash: retired-name bucket %s: %w", store.RetiredBucket, err)
	}
	st, err := kv.Status(ctx)
	if err != nil {
		return out, fmt.Errorf("mash: retired-name bucket %s: %w", store.RetiredBucket, err)
	}
	out.Present, out.Bytes = true, st.Bytes()
	if bs, ok := st.(*jetstream.KeyValueBucketStatus); ok {
		out.MaxBytes = bs.StreamInfo().Config.MaxBytes
	}
	if err := store.VerifyRetiredStatus(st); err != nil {
		out.ConfigError = err.Error()
	}
	keys, err := a.entryKeys(ctx, store.RetiredBucket)
	if err != nil {
		return out, fmt.Errorf("mash: retired-name bucket %s: %w", store.RetiredBucket, err)
	}
	read, errs := readEach(ctx, keys, func(ctx context.Context, k string) (*retireMark, error) {
		if storedmsg.Wildcard(k) { // no endpoint's name, so it blocks none
			return &retireMark{key: k, unsigned: true}, nil
		}
		pm, _, err := a.readMarker(ctx, k)
		return pm, err
	})
	for i, k := range keys {
		pm, err := read[i], errs[i]
		switch {
		case errors.Is(err, errMarkerValue):
			out.Markers = append(out.Markers, AuditRetiredMarker{Key: k, Error: err.Error()})
		case err != nil:
			return out, err
		case pm != nil:
			out.Markers = append(out.Markers, AuditRetiredMarker{Key: k, Marker: pm.m, Unsigned: pm.unsigned})
		}
	}
	return out, nil
}
