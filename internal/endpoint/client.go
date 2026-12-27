package endpoint

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/bogworks/mash/internal/config"
	"github.com/bogworks/mash/internal/sap"
	"github.com/bogworks/mash/internal/sapsdk"
	"github.com/bogworks/mash/internal/store"
	"github.com/bogworks/mash/internal/storedmsg"
)

// fetchConcurrency bounds the requests a client has in flight at once when it reads many records or messages. Over a
// slow link the requests of one batch cost one round trip together, not one each.
const fetchConcurrency = 64

// PresenceQuiet is how long the presence window stays open after the last answer once at least one has come: a
// one-shot who does not wait out PresenceCap for an answer that is not coming. An endpoint that answers later than
// this shows offline until its next heartbeat.
const PresenceQuiet = 300 * time.Millisecond

// PresenceCap is the longest the presence window stays open, and the whole wait when nothing answers.
const PresenceCap = 2 * time.Second

// leasePrefetchFresh is how old a lease read at open may be when AdoptLaunchInstance uses it. A send that waits for
// its body on stdin reads the lease again afterwards, so it never signs for a serve that has since gone.
const leasePrefetchFresh = 2 * time.Second

// ClientOptions say what a one-shot client needs. Everything asked for is requested together with the identity
// check, in the first wave of round trips after connecting.
type ClientOptions struct {
	// FullDirectory reads every directory record, which is what classifying mail from any sender and who both want.
	// Without it only the endpoint's own record and Records are read, and a command that shows mail reads the records
	// of the senders it shows (loadSenders).
	FullDirectory bool
	// Records are other directory records to read with the endpoint's own (the recipient of a send).
	Records []string
	// Inbox reads the endpoint's inbox stream along with the rest, for a command that reads its inbox.
	Inbox bool
	// Lease reads the endpoint's own lease, for AdoptLaunchInstance or OwnLease.
	Lease bool
	// Presence asks who is online at once, for Refresh to wait on.
	Presence bool
	// IgnoreAuthErrorAbort keeps the connection trying after the server refused the credentials twice, for a program
	// that runs on while its credentials file is renewed. Without it the NATS client closes for good. With it the
	// connection also never signs in with another user key than the one it was opened with, which signs its mail. It
	// keeps nothing to publish while it is cut off, and its callbacks keep its state (Down, Disconnected, ConnState).
	IgnoreAuthErrorAbort bool
	// KeepTrying keeps the connection trying after the server refused the credentials twice, and changes nothing else:
	// the NATS client would otherwise close for good. The refusal is logged once, then at most once every
	// refusalLogEvery, with one line when the server accepts the sign-in again. A connection that the client still closes
	// for good is logged, and Closed reports it. `mash serve` sets it.
	KeepTrying bool
	// Log is where the endpoint reports what it does by itself; nil: nowhere. The endpoint writes to no other place.
	Log *log.Logger
	// PlainLog is for the reports that the commands print without the endpoint's name: what the NATS client reports by
	// itself, and the warning about a shared launch token. nil: Log.
	PlainLog *log.Logger
	// RoutineLog is for the reports about something that worked. nil: Log.
	RoutineLog *log.Logger
	// VerifyDiscovery turns on the S5 checks of discovery for this endpoint (REQ-016, TO-12): presence and the
	// recipient discovery of prompt accept an answer only when it accepts it, and count the ones that fail. nil: off.
	VerifyDiscovery VerifyFunc
	// BeforeAck, when set, is called just before a mail that a hook has drained is acknowledged. `mash serve` sets it
	// for its crash tests.
	BeforeAck func(seq uint64)
	// EndDiscoveryWithContext lets the caller's context end a prompt before it is published: Prompt then publishes
	// nothing once the context has ended (*PromptUnsentError), with or without VerifyDiscovery, and with
	// VerifyDiscovery DiscoverRecipient's wait for the recipient ends with the context too. Without VerifyDiscovery or
	// without this field that wait lasts up to 2 s whatever the context says.
	EndDiscoveryWithContext bool
	// NoRecords: this program keeps no files. Refuse and Drop then record nothing, and only log. Without it a missing
	// state directory is an error.
	NoRecords bool
	// Version and Commit are the build this endpoint reports, in its service registration and its lease. An empty
	// Version: both are the process's, CurrentVersion and CurrentCommit. A Version must be valid SemVer.
	Version, Commit string

	// holding: Open will take the lease next, so read the lease bucket and the key in the same wave (holdProbe).
	holding bool
}

// prefetched is what the first wave read for the command that follows. Each part is used once.
type prefetched struct {
	mu       sync.Mutex
	inbox    jetstream.Stream
	inboxErr error
	inboxSet bool
	cons     jetstream.Consumer
	consErr  error
	consSet  bool
	lease    []byte
	leaseErr error
	leaseAt  time.Time
	leaseSet bool
	probe    *presenceProbe
}

func (p *prefetched) takeInbox() (jetstream.Stream, error, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.inboxSet {
		return nil, nil, false
	}
	s, err := p.inbox, p.inboxErr
	p.inbox, p.inboxErr, p.inboxSet = nil, nil, false
	return s, err, true
}

// putInbox gives back an inbox stream takeInbox handed out, for a reader that only looked at it first.
func (p *prefetched) putInbox(s jetstream.Stream) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.inbox, p.inboxErr, p.inboxSet = s, nil, true
}

func (p *prefetched) takeConsumer() (jetstream.Consumer, error, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.consSet {
		return nil, nil, false
	}
	c, err := p.cons, p.consErr
	p.cons, p.consErr, p.consSet = nil, nil, false
	return c, err, true
}

func (p *prefetched) takeLease() ([]byte, error, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.leaseSet || time.Since(p.leaseAt) > leasePrefetchFresh {
		p.leaseSet = false
		return nil, nil, false
	}
	v, err := p.lease, p.leaseErr
	p.lease, p.leaseErr, p.leaseSet = nil, nil, false
	return v, err, true
}

// forgetLease drops the lease read at open.
func (p *prefetched) forgetLease() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.lease, p.leaseErr, p.leaseSet = nil, nil, false
}

func (e *Endpoint) takeProbe() *presenceProbe {
	e.pre.mu.Lock()
	defer e.pre.mu.Unlock()
	p := e.pre.probe
	e.pre.probe = nil
	return p
}

// parallel runs fn(0..n-1), at most limit at a time, and waits for all of them.
func parallel(n, limit int, fn func(i int)) {
	var wg sync.WaitGroup
	sem := make(chan struct{}, limit)
	for i := range n {
		sem <- struct{}{}
		wg.Add(1)
		go func() {
			defer func() { <-sem; wg.Done() }()
			fn(i)
		}()
	}
	wg.Wait()
}

// apiRequest is a request-reply to the JetStream API; a context without a deadline gets the API's default five seconds.
func (e *Endpoint) apiRequest(ctx context.Context, subj string, body []byte) (*nats.Msg, error) {
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
	}
	return e.nc.RequestWithContext(ctx, subj, body)
}

// directGetKV reads one key of a KV bucket, but not of the directory (directoryEntry), with a direct get: one request, no
// bucket bind before it. It fails like a
// KV Get does for a key that is absent (jetstream.ErrKeyNotFound) or deleted (jetstream.ErrKeyDeleted).
func (e *Endpoint) directGetKV(ctx context.Context, bucket, key string) ([]byte, error) {
	v, _, err := e.directGetKVAt(ctx, bucket, key)
	return v, err
}

// directGetKVRev is directGetKV for a caller that wants only the key's state: its error, and the revision it was read
// at (the Nats-Sequence of the entry, or of the delete marker).
func (e *Endpoint) directGetKVRev(ctx context.Context, bucket, key string) (uint64, error) {
	_, rev, err := e.directGetKVAt(ctx, bucket, key)
	return rev, err
}

func (e *Endpoint) directGetKVAt(ctx context.Context, bucket, key string) ([]byte, uint64, error) {
	m, err := storedmsg.Request(ctx, e.nc, "$JS.API.DIRECT.GET.KV_"+bucket+".$KV."+bucket+"."+key, nil)
	if err != nil {
		return nil, 0, err
	}
	data, _, rev, op, err := storedmsg.ParseKV(m)
	if errors.Is(err, storedmsg.ErrNotEntry) {
		switch st := m.Header.Get("Status"); st {
		case "":
			rev, _ = strconv.ParseUint(m.Header.Get("Nats-Sequence"), 10, 64)
			data, op, err = m.Data, m.Header.Get("KV-Operation"), nil
		case "404":
			rev, err = 0, jetstream.ErrKeyNotFound
		default:
			rev, err = 0, fmt.Errorf("direct get %s: status %s %s", key, st, m.Header.Get("Description"))
		}
	}
	if err != nil {
		return nil, rev, err
	}
	switch op {
	case "DEL", "PURGE":
		return nil, rev, jetstream.ErrKeyDeleted
	}
	return data, rev, nil
}

// directoryEntry reads the directory entry key, or the directory's newest entry when key is "": an entry signed by the
// account that the endpoint's own credentials name (storedmsg.ReadEntry). It is the only read of a directory value.
func (e *Endpoint) directoryEntry(ctx context.Context, key string) (storedmsg.Entry, error) {
	last := key
	if key == "" {
		last = ">"
	}
	m, err := storedmsg.Request(ctx, e.nc, "$JS.API.DIRECT.GET.KV_"+store.DirectoryBucket+".$KV."+store.DirectoryBucket+"."+last, nil)
	if err != nil {
		return storedmsg.Entry{}, err
	}
	return storedmsg.ReadEntry(m, store.DirectoryBucket, key, e.id.Account)
}

// readRecord reads the directory record key and says what became of it.
func (e *Endpoint) readRecord(ctx context.Context, key string) recordResult {
	v, err := e.directoryEntry(ctx, key)
	return recordOf(key, v, err)
}

// recordOf is the result of a read of key that gave v and err. An entry that is not the administrator's counts as a value
// that is no usable record: it is skipped, and is no failed read that would make every poll read the whole directory again.
func recordOf(key string, v storedmsg.Entry, err error) recordResult {
	if err == nil && v.Deleted {
		err = jetstream.ErrKeyDeleted
	}
	if err != nil {
		bad := errors.Is(err, storedmsg.ErrNotEntry)
		return recordResult{err: fmt.Errorf("directory %s: %w", key, err), rev: v.Revision, bad: bad,
			gone: bad || errors.Is(err, jetstream.ErrKeyNotFound) || errors.Is(err, jetstream.ErrKeyDeleted)}
	}
	rec, err := store.ParseRecord(key, v.Value)
	return recordResult{rec: rec, err: err, gone: err != nil, bad: err != nil, rev: v.Revision}
}

// getRecordChecked reads one directory record.
func (e *Endpoint) getRecordChecked(ctx context.Context, name string) (store.Record, error) {
	r := e.readRecord(ctx, name)
	return r.rec, r.err
}

// noneUsable reads the whole directory and is storedmsg.NoneUsable's line when it has entries and none is usable, else
// "". unsigned says it is the line for records that are not signed. It is asked only once the endpoint's own record is
// known to be unusable.
func (e *Endpoint) noneUsable(ctx context.Context) (why string, unsigned bool) {
	keys, _, _, err := e.directoryKeys(ctx)
	if err != nil {
		return "", false
	}
	var errs []error
	for _, r := range e.fetchRecords(ctx, keys) {
		switch {
		case r.bad:
			errs = append(errs, r.err)
			unsigned = unsigned || errors.Is(r.err, storedmsg.ErrUnsigned) // NoneUsable's first case
		case r.err == nil || !r.gone: // a usable record, or one that could not be read
			return "", false
		}
	}
	return storedmsg.NoneUsable(errs, e.nc.ConnectedServerVersion()), unsigned
}

// recordResult is one directory record as read: the record, or why there is none. gone is a key that is absent,
// deleted or not a usable record (as opposed to a failed read).
type recordResult struct {
	rec  store.Record
	err  error
	gone bool
	bad  bool   // the value is there but fails store.ParseRecord: skipped, with a warning naming the key
	rev  uint64 // the KV revision the record was read at (the stream sequence of its message); 0 when unknown
}

// fetchRecordHook, set only by tests, fails the read of a key before it is made.
var fetchRecordHook atomic.Pointer[func(key string) error]

// afterFetchRecordHook, set only by tests, runs after a record is read and before the caller installs it.
var afterFetchRecordHook atomic.Pointer[func(key string)]

func (e *Endpoint) fetchRecord(ctx context.Context, key string) recordResult {
	if hp := fetchRecordHook.Load(); hp != nil {
		if err := (*hp)(key); err != nil {
			return recordResult{err: fmt.Errorf("directory %s: %w", key, err),
				gone: errors.Is(err, jetstream.ErrKeyNotFound) || errors.Is(err, jetstream.ErrKeyDeleted)}
		}
	}
	r := e.readRecord(ctx, key) // rev is the delete marker's revision for a deleted key, 0 for one that is absent
	if hp := afterFetchRecordHook.Load(); hp != nil && (r.err == nil || r.bad) {
		(*hp)(key)
	}
	return r
}

// warnBad is the one rule for a directory record that fails store.ParseRecord: the record is skipped, never fatal and
// never silent. The warning names the key, once for each distinct error (a poll reads the record again and again). Call
// it with e.mu held, and unlock with unlockAndWarn, which writes the warning.
func (e *Endpoint) warnBad(key string, r recordResult) {
	if r.bad {
		if e.badSeen[key] != r.err.Error() {
			if e.badSeen == nil {
				e.badSeen = map[string]string{}
			}
			e.badSeen[key] = r.err.Error()
			e.badSay = append(e.badSay, fmt.Sprintf("warning: skipping directory record %s: %v", config.Clean(key), r.err))
		}
		return
	}
	if r.err == nil {
		delete(e.badSeen, key)
	}
}

// unlockAndWarn unlocks e.mu and then writes what warnBad noted: the log may block, and Close needs e.mu.
func (e *Endpoint) unlockAndWarn() {
	say := e.badSay
	e.badSay = nil
	e.mu.Unlock()
	for _, line := range say {
		e.log.Print(line)
	}
}

// fetchRecords reads the records for keys, many at a time.
func (e *Endpoint) fetchRecords(ctx context.Context, keys []string) map[string]recordResult {
	out := make([]recordResult, len(keys))
	parallel(len(keys), fetchConcurrency, func(i int) {
		if !storedmsg.Name(keys[i]) {
			out[i] = recordResult{err: errors.New("not a directory key"), gone: true}
			return
		}
		out[i] = e.fetchRecord(ctx, keys[i])
	})
	got := make(map[string]recordResult, len(keys))
	for i, k := range keys {
		got[k] = out[i]
	}
	return got
}

// directoryKeys lists the directory's keys with a stream info (a consumer or a multi-subject get would be denied to an
// endpoint). It also returns the stream's last sequence and creation time as that info saw them: the revisions of the
// records are sequences of that stream, and installDirectoryAt tells from these whether the stream is the one they were
// read from.
func (e *Endpoint) directoryKeys(ctx context.Context) ([]string, uint64, time.Time, error) {
	l, err := storedmsg.List(ctx, store.DirectoryBucket, e.apiRequest)
	return l.Keys, l.LastSeq, l.Created, err
}

// directoryState reads the directory stream's state with an unfiltered stream info: a few hundred bytes whatever the
// directory's size, and the same permission the key list needs.
func (e *Endpoint) directoryState(ctx context.Context) (DirState, error) {
	m, err := e.apiRequest(ctx, "$JS.API.STREAM.INFO.KV_"+store.DirectoryBucket, []byte("{}"))
	if err != nil {
		return DirState{}, fmt.Errorf("mash: reading the directory state: %w", err)
	}
	st, err := ParseDirState(m.Data)
	if err != nil {
		return DirState{}, fmt.Errorf("mash: reading the directory state: %w", err)
	}
	return st, nil
}

// init binds the directory, checks the identity and reads what the command that follows asked for, all of it in the
// first wave: the requests that do not depend on one another go out together. Reading the whole directory takes a
// second wave, for the values of the keys the first one listed.
func (e *Endpoint) init(ctx context.Context, opts ClientOptions) error {
	js, err := jetstream.New(e.nc)
	if err != nil {
		return err
	}
	e.js = js

	want := []string{e.key}
	for _, n := range opts.Records {
		n = sap.KeyOf(n) // a recipient may be written dotted, owner.group.instance
		// A key the name rule refuses is not read: lookup of it reports the rule, not the record.
		if n != e.key && validDirectoryKey(n) && e.checkKey(pointLookup, n) == nil {
			want = append(want, n)
		}
	}
	var (
		kvErr, keysErr error
		keys           []string
		keysCreated    time.Time
		got            map[string]recordResult
	)
	tasks := []func(){
		func() { e.dirKV, kvErr = js.KeyValue(ctx, store.DirectoryBucket) },
		func() { got = e.fetchRecords(ctx, want) },
	}
	if opts.FullDirectory {
		tasks = append(tasks, func() { keys, _, keysCreated, keysErr = e.directoryKeys(ctx) })
	}
	if opts.Inbox {
		tasks = append(tasks, func() {
			e.pre.inbox, e.pre.inboxErr = js.Stream(ctx, e.ident.InboxStream())
			e.pre.inboxSet = true
		}, func() { // the consumer says what has not reached the session: ReadInbox reads it with the stream
			e.pre.cons, e.pre.consErr = js.Consumer(ctx, e.ident.InboxStream(), store.Consumer)
			e.pre.consSet = true
		})
	}
	if opts.holding {
		tasks = append(tasks, func() {
			if kv, err := js.KeyValue(ctx, store.LeaseBucket); err == nil {
				e.hold.kv = kv
			}
		}, func() {
			e.hold.rev, e.hold.err = e.directGetKVRev(ctx, store.LeaseBucket, e.key)
		})
	}
	if opts.Lease {
		tasks = append(tasks, func() {
			e.pre.lease, e.pre.leaseErr = e.directGetKV(ctx, store.LeaseBucket, e.key)
			e.pre.leaseAt, e.pre.leaseSet = time.Now(), true
		})
	}
	parallel(len(tasks), len(tasks), func(i int) { tasks[i]() })

	if kvErr != nil {
		return fmt.Errorf("mash: directory: %w", kvErr)
	}
	selfRes := got[e.key]
	if selfRes.bad {
		if why, unsigned := e.noneUsable(ctx); why != "" {
			err := errors.New("mash: " + why)
			if unsigned {
				err = &sentinelError{kind: storedmsg.ErrUnsigned, err: err}
			}
			return &sentinelError{kind: ErrDirectoryUnusable, err: err}
		}
		return &sentinelError{kind: ErrRecordDamaged, err: fmt.Errorf("mash: the directory record of %s is damaged; the administrator can repair it: %w", e.Display(), selfRes.err)}
	}
	if selfRes.err != nil {
		return &sentinelError{kind: ErrNotProvisioned, err: fmt.Errorf("mash: endpoint %s is not provisioned: %w", e.Display(), selfRes.err)}
	}
	self := selfRes.rec
	if self.User != e.id.User {
		return &sentinelError{kind: ErrCredsMismatch, err: fmt.Errorf("mash: the credentials in %s (user %s) do not match endpoint %s (user %s)",
			e.cfg.Creds, e.id.User, e.Display(), self.User)}
	}
	e.self = self
	if opts.FullDirectory {
		if keysErr != nil {
			return fmt.Errorf("mash: reading the directory: %w", keysErr)
		}
		// The first wave read the endpoint's own record and the ones asked for; the rest are read now.
		var rest []string
		for _, k := range keys {
			if _, ok := got[k]; !ok {
				rest = append(rest, k)
			}
		}
		for k, r := range e.fetchRecords(ctx, rest) {
			got[k] = r
		}
		for k := range got {
			if !contains(keys, k) {
				delete(got, k) // read in the first wave, but no longer (or never) in the directory
			}
		}
		// A record that could not be read is missing from Who() until the poll reads it again.
		e.installDirectoryAt(got, nil, keysCreated)
		return nil
	}
	e.learn(got)
	return nil
}

func contains(xs []string, x string) bool {
	for _, v := range xs {
		if v == x {
			return true
		}
	}
	return false
}

// learnRounds is how often a record is read while full loads are installed during the reads.
const learnRounds = 3

// readAgain reads and installs records outside the poll. round reads keys, given the count of full loads noted before
// it, and returns the keys it did not install because of maybePurged; those are read once more, at most learnRounds
// times in all. It returns the keys still not installed. e.mu is not held while round runs.
func (e *Endpoint) readAgain(keys []string, round func(keys []string, seen uint64) []string) []string {
	for n := 0; n < learnRounds && len(keys) > 0; n++ {
		keys = round(keys, e.fullLoadCount())
	}
	return keys
}

func (e *Endpoint) fullLoadCount() uint64 {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.fullLoads
}

// maybePurged reports that a record read for name may be gone: nothing is held for name, not even a revision, and a
// full load was installed since the count seen was noted. That load may have forgotten a purged record, so the
// revision cannot tell a late answer. The caller holds e.mu.
func (e *Endpoint) maybePurged(name string, seen uint64) bool {
	_, held := e.dir[name]
	_, known := e.dirRev[name]
	return !held && !known && e.fullLoads != seen
}

// learn is learnAfter for records that no full load can have passed: the ones read while the endpoint is opened.
func (e *Endpoint) learn(got map[string]recordResult) {
	e.learnAfter(got, e.fullLoadCount())
}

// learnAfter adds the records read to the in-memory directory, without replacing what is there. seen is the count of
// full loads noted before the records were fetched. It returns the keys it did not install because of maybePurged.
func (e *Endpoint) learnAfter(got map[string]recordResult, seen uint64) (open []string) {
	e.mu.Lock()
	defer e.unlockAndWarn()
	for name, r := range got {
		e.warnBad(name, r)
		if r.err == nil {
			if r.rev != 0 && r.rev < e.dirRev[name] {
				continue // read at an older revision than the record held: it was replaced since
			}
			if e.maybePurged(name, seen) {
				open = append(open, name)
				continue
			}
			e.learnRecord(name, r)
		}
	}
	return open
}

// learnRecord installs a record that was read outside the poll. The caller holds e.mu and has judged its revision.
func (e *Endpoint) learnRecord(name string, r recordResult) {
	old, ok := e.dir[name]
	if ok && old.User != r.rec.User && e.byUser[old.User] == name {
		delete(e.byUser, old.User) // a replaced key no longer names this record
	}
	if ok && old.User != r.rec.User {
		delete(e.lastSeen, name) // an answer the old key signed is not presence for the new key
	}
	if !ok || old.User != r.rec.User {
		e.markLearnedOutside(name) // installed outside the poll: a new key, or a different one
	}
	e.dir[name] = r.rec
	e.setDirRev(name, r.rev)
	e.byUser[r.rec.User] = name
}

// ownLease is the raw value of this endpoint's own lease: the one read at open when it is fresh, else a direct get now.
func (e *Endpoint) ownLease(ctx context.Context) ([]byte, error) {
	if v, err, ok := e.pre.takeLease(); ok {
		return v, err
	}
	return e.directGetKV(ctx, store.LeaseBucket, e.key)
}

// loadSenders reads the directory records the senders of raw need before the mail is classified: a client that did
// not load the whole directory knows only its own record. A signed message names its sender, and the record that
// name has in the directory (or the lack of one) is all classify asks of it. A signed message with no name is told
// from the key alone, and for that the whole directory is read, as it always was.
func (e *Endpoint) loadSenders(ctx context.Context, raws []*jetstream.RawStreamMsg) error {
	e.mu.RLock()
	full := e.fullDir
	e.mu.RUnlock()
	if full {
		return nil
	}
	need := map[string]bool{}
	for _, raw := range raws {
		if !e.isMail(raw) {
			continue // refused, whoever it names
		}
		h, trust := sapsdk.VerifyStored(raw.Header.Values(sap.HeaderName), raw.Subject, raw.Data)
		switch trust {
		case sap.TrustForged, sap.TrustMalformed, sap.TrustAbsent, sap.TrustClaimed:
			continue // never looked up
		}
		switch {
		case h.Name == "":
			return e.loadSenderDirectory(ctx)
		case validDirectoryKey(h.Name):
			need[h.Name] = true
		}
	}
	e.mu.RLock()
	var keys []string
	for n := range need {
		if _, ok := e.dir[n]; !ok {
			keys = append(keys, n)
		}
	}
	e.mu.RUnlock()
	var failed error
	open := e.readAgain(keys, func(keys []string, seen uint64) []string {
		got := e.fetchRecords(ctx, keys)
		for _, r := range got {
			if r.err != nil && !r.gone {
				failed = r.err
				return nil
			}
		}
		return e.learnAfter(got, seen)
	})
	if failed == nil && len(open) > 0 {
		failed = errors.New("a record changed while it was read; try again")
	}
	if failed != nil {
		return fmt.Errorf("mash: reading the directory: %w", failed)
	}
	return nil
}

// loadSenderDirectory loads the whole directory for a classify that needs it. Records that could not be read were
// never an error here: the load's partial result is used, as the poll loop retries the rest.
func (e *Endpoint) loadSenderDirectory(ctx context.Context) error {
	err := e.loadDirectory(ctx)
	var pe *partialLoadError
	if errors.As(err, &pe) {
		e.log.Print(err)
		return nil
	}
	return err
}

// presenceProbe is one $SRV.INFO request and the answers to it so far.
type presenceProbe struct {
	sub   *nats.Subscription
	start time.Time
	kick  chan struct{}

	err     error // the request could not be sent
	counted int   // registrations awaitPresence counted (verified, the directory's key)

	mu   sync.Mutex
	msgs []*nats.Msg
	last time.Time
}

// startPresence asks every SAP agent for its registration. The request goes out with whatever else the caller sends
// next, and the answers are held until awaitPresence.
func (e *Endpoint) startPresence() *presenceProbe {
	p := &presenceProbe{start: time.Now(), kick: make(chan struct{}, 1)}
	inbox := secretInbox(e.nc)
	sub, err := e.nc.Subscribe(inbox, func(m *nats.Msg) {
		p.mu.Lock()
		p.msgs = append(p.msgs, m)
		p.last = time.Now()
		p.mu.Unlock()
		select {
		case p.kick <- struct{}{}:
		default:
		}
	})
	if err != nil {
		p.err = err
		return p
	}
	p.sub = sub
	if err := e.nc.PublishRequest("$SRV.INFO."+sap.ServiceName, inbox, nil); err != nil {
		p.err = err
	}
	return p
}

// awaitPresence waits for the window to close, then records the answers. The window closes PresenceQuiet after the
// last answer once there is one, or PresenceCap after the request, whichever is first. A completed probe's start time
// becomes the line below which an endpoint is not online. It returns an error when the request could not be sent or
// ctx ended first; nothing is recorded then.
func (e *Endpoint) awaitPresence(ctx context.Context, p *presenceProbe) error {
	if p.sub == nil || p.err != nil {
		if p.sub != nil {
			_ = p.sub.Unsubscribe()
		}
		return fmt.Errorf("mash: presence probe: %w", p.err)
	}
	defer func() { _ = p.sub.Unsubscribe() }()
	deadline := p.start.Add(PresenceCap)
	for {
		p.mu.Lock()
		n, last := len(p.msgs), p.last
		p.mu.Unlock()
		wait := time.Until(deadline)
		if n > 0 {
			wait = min(wait, PresenceQuiet-time.Since(last))
		}
		if wait <= 0 {
			break
		}
		t := time.NewTimer(wait)
		select {
		case <-p.kick:
		case <-t.C:
		case <-ctx.Done():
			t.Stop()
			return ctx.Err()
		}
		t.Stop()
	}
	p.mu.Lock()
	msgs := p.msgs
	p.mu.Unlock()
	for _, m := range msgs {
		p.counted += e.applyPresence(m)
	}
	e.mu.Lock()
	if p.start.After(e.probeAt) {
		e.probeAt = p.start
	}
	e.mu.Unlock()
	return nil
}

// validDirectoryKey reports whether name can be a directory key: the flat form (owner_group_instance) of an address. The
// dotted owner.group.instance is an input form only: callers turn it into the flat key first (sap.KeyOf).
func validDirectoryKey(name string) bool {
	_, err := sap.AddressFromFlat(name)
	return err == nil
}

// The ways signing in finds the endpoint wrong once the server has accepted the connection, for errors.Is: its directory
// record is gone (absent or deleted), its record is there and not usable, no record of the directory is usable, and the
// creds are another endpoint's.
var (
	ErrNotProvisioned    = errors.New("the endpoint has no directory record")
	ErrRecordDamaged     = errors.New("the endpoint's directory record is damaged")
	ErrDirectoryUnusable = errors.New("no directory record is usable")
	ErrCredsMismatch     = errors.New("the creds belong to another endpoint")
)

// sentinelError is err, which also is kind to errors.Is; its text is err's.
type sentinelError struct {
	kind error
	err  error
}

func (e *sentinelError) Error() string   { return e.err.Error() }
func (e *sentinelError) Unwrap() []error { return []error{e.kind, e.err} }
