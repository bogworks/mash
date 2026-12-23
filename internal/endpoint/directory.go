package endpoint

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"sync/atomic"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/bogworks/mash/internal/sap"
	"github.com/bogworks/mash/internal/sapsdk"
	"github.com/bogworks/mash/internal/store"
)

// OnlineWindow is how recently an answer must have been seen to count as online when no presence probe has been
// made yet (3 x 30 s, SAP §8.2). Once a probe has run, online means answering that probe or a later one.
var OnlineWindow = 90 * time.Second

// Presence is a directory record and whether its endpoint is online.
type Presence struct {
	Record store.Record
	Online bool
	// LastSeen is the time of the last answer to a presence probe ($SRV.INFO); it is no longer the last heartbeat
	// (ADR 0066). Zero when it has not answered.
	LastSeen time.Time
}

// DirectoryPoll is how often a running endpoint re-reads the directory.
// Polling needs only stream info and direct gets: endpoints may not create
// consumers on the directory (one could exhaust or delete another's).
var DirectoryPoll = 15 * time.Second

// pollDirectory polls the directory until ctx ends: one small unfiltered stream-info request per poll, and a full
// reload only when the stream moved or DirectoryFullReload is due (ADR 0065). When it moved by one message, only
// that message is read (ADR 0210). Polls are jittered.
func (e *Endpoint) pollDirectory(ctx context.Context, every time.Duration) {
	p := NewDirPoller(nil, nil)
	t := time.NewTimer(p.FirstWait(every))
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if _, err := p.TickStep(ctx, e.directoryState, e.loadDirectory, e.loadDirectoryNewest); err != nil && ctx.Err() == nil {
				e.log.Print(err)
			}
			t.Reset(p.Wait(every))
		}
	}
}

// applyPresence records the agents a $SRV.INFO answer vouches for as seen now, when its id_sig verifies and its key
// is the directory's key for the address in the prompt subject. The address comes from the subject alone; metadata
// owner is not a filter (an SDK host registers under another token) and never names the address.
func (e *Endpoint) applyPresence(m *nats.Msg) (counted int) {
	if h := s5Hook(); h != nil {
		return e.applyPresenceS5(h, m)
	}
	var info struct {
		Metadata  map[string]string `json:"metadata"`
		Endpoints []struct {
			Name    string `json:"name"`
			Subject string `json:"subject"`
		} `json:"endpoints"`
	}
	if json.Unmarshal(m.Data, &info) != nil {
		return 0
	}
	md := info.Metadata
	for _, ep := range info.Endpoints {
		if ep.Name != "prompt" {
			continue
		}
		a, _, ok := sap.AddressFromSubject(ep.Subject)
		name := a.Flat()
		if !ok || !sapsdk.VerifyIDSig(md["user_nkey"], md["account"], md["agent"], md["owner"], ep.Subject, md["id_sig"]) {
			continue
		}
		e.mu.Lock()
		if e.byUser[md["user_nkey"]] == name {
			e.lastSeen[name] = time.Now()
			counted++
		}
		e.mu.Unlock()
	}
	return counted
}

// flatOf is a record's flat directory key, owner_group_instance.
func flatOf(r store.Record) string { return r.Owner + "_" + r.Group + "_" + r.Instance }

// Who returns the directory with presence, sorted by directory key. After a presence probe has completed an endpoint is online
// when it answered that probe or a later one; before any probe, when it was seen within OnlineWindow.
func (e *Endpoint) Who() []Presence {
	e.mu.RLock()
	defer e.mu.RUnlock()
	out := make([]Presence, 0, len(e.dir))
	for name, r := range e.dir {
		seen := e.lastSeen[name]
		online := !seen.IsZero() && time.Since(seen) < OnlineWindow
		if !e.probeAt.IsZero() {
			online = !seen.IsZero() && !seen.Before(e.probeAt)
		}
		out = append(out, Presence{Record: r, LastSeen: seen, Online: online})
	}
	sort.Slice(out, func(i, j int) bool { return flatOf(out[i].Record) < flatOf(out[j].Record) })
	return out
}

// WhoFresh refreshes presence when it is due, then returns Who(). It is for a running endpoint (the who tool in
// mash serve): it asks every agent for its registration at most once per PresenceCacheTTL, one probe at a time, and
// not again within PresenceRetryGap of a failed probe (ADR 0066). On a probe error it still returns the directory,
// whose presence is then that of the last probe that completed. A probe that no verified registration answered (not
// even this endpoint's, which may not have registered its service yet) is not kept for the cache time: it is retried after PresenceRetryGap, and
// is not an error to the caller (everyone is then offline).
func (e *Endpoint) WhoFresh(ctx context.Context) ([]Presence, error) {
	_, err := e.presence.Ensure(ctx, func(ctx context.Context) error {
		p := e.takeProbe()
		if p == nil {
			p = e.startPresence()
		}
		if err := e.awaitPresence(ctx, p); err != nil {
			return err
		}
		if p.counted == 0 {
			return errNoAnswers
		}
		return nil
	})
	if errors.Is(err, errNoAnswers) {
		err = nil
	}
	return e.Who(), err
}

var errNoAnswers = errors.New("mash: no registration answered the presence probe")

// LeaseInfo is the live host and mash version a session wrote to its lease.
type LeaseInfo struct {
	Host, Version string
	// Started is when the holding serve first took the lease; zero when the lease does not say.
	Started time.Time
}

// StartWindow is how long after it took its lease a serve may still be registering: the takeover grace it can wait
// before it registers (ADR 0211), plus one lease read interval. Status says "starting", not "offline", inside it.
func StartWindow() time.Duration { return takeoverGrace() + LeaseWatchEvery }

// Starting reports whether the serve that holds the lease took it less than StartWindow ago.
func (i LeaseInfo) Starting() bool {
	return !i.Started.IsZero() && time.Since(i.Started) < StartWindow()
}

// OwnLease reads this endpoint's own lease. It is the only lease an endpoint's permissions let it read, so other
// endpoints' live host and version are not available here. ok is false when there is no readable live lease.
func (e *Endpoint) OwnLease(ctx context.Context) (LeaseInfo, bool) {
	val, err := e.ownLease(ctx)
	if err != nil || fenced(val) {
		return LeaseInfo{}, false
	}
	var lv leaseValue
	if json.Unmarshal(val, &lv) != nil || lv.Host == "" && lv.Version == "" {
		return LeaseInfo{}, false
	}
	// #1327: a crashed serve's lease key stays live until it expires. A holder on this machine that is gone is not up. Our own pid is not exempt: a crashed holder's
	// pid can be reused by this process, and the recorded start time (holderGone) tells that lease from our own.
	if lv.Machine != "" && lv.Machine == ourMachine() && holderGone(lv.PID, lv.Start) {
		return LeaseInfo{}, false
	}
	info := LeaseInfo{Host: lv.Host, Version: lv.Version}
	if t, err := time.Parse(time.RFC3339Nano, lv.Started); err == nil {
		info.Started = t
	}
	return info, true
}

// Refresh waits for the answers to who is online, for one-shot callers (the CLI's who) that don't Run. The directory
// was read when the client opened (ClientOptions.FullDirectory), so it is not read again. The wait ends once answers
// have come and gone quiet (PresenceQuiet), or after PresenceCap when nothing answers.
func (e *Endpoint) Refresh(ctx context.Context) error {
	p := e.takeProbe()
	if p == nil {
		p = e.startPresence()
	}
	return e.awaitPresence(ctx, p)
}

// SelfRegistered reports whether this endpoint's own SAP registration answers a presence probe and verifies: the test
// who applies to every endpoint (applyPresence, or its S5 form when the hook is set), so status and who agree. It needs
// only this endpoint's own directory record, which every client reads, not the full directory. It waits as Refresh
// does: PresenceQuiet after the last answer, or PresenceCap when nothing answers. A probe error is returned with false.
func (e *Endpoint) SelfRegistered(ctx context.Context) (bool, error) {
	if err := e.Refresh(ctx); err != nil {
		return false, err
	}
	key := e.ident.Flat()
	for _, p := range e.Who() {
		if flatOf(p.Record) == key {
			return p.Online, nil
		}
	}
	return false, nil
}

// loadDirectory reads every directory record and replaces the in-memory copy: the keys come from stream info (subjects
// filter), the values by direct gets, many at a time. A key that is gone is dropped (the new state reflects it); a key
// whose read failed keeps its previous record and makes the load return an error after installing what was read, so
// the poll loop does not record the stream state and reloads at its next poll.
//
// The revision guard only stops a stale read that was in flight (a read made before a newer record was installed). A
// key the load read at a lower revision than the cached one is read again (installLoaded): the directory KV keeps one
// message per key (History 1), so that fresh read is the stream's current value, and it is installed even when its
// revision is lower than the cached one. That is what a restore from a backup or a recreate of the stream looks like.
//
// The keys marked in learnedOutside before the fetch are snapshotted with their generation, and a key is cleared
// only when the load fully succeeded (installed, no failed read) and its generation is still the snapshotted one: a
// load that returns an error or a partialLoadError leaves every marker, since the poller keeps its previous state and
// the next step must still ask for a full load. A key learned during the load stays marked, and so does a key that was
// marked again during the load (its generation moved), since the load may have read it before that install.
func (e *Endpoint) loadDirectory(ctx context.Context) error {
	e.mu.RLock()
	marked := make(map[string]uint64, len(e.learnedOutside))
	for k, g := range e.learnedOutside {
		marked[k] = g
	}
	epoch := e.dirEpoch // the stream this load starts from: installDirectoryAt drops the load when it was recreated since
	e.mu.RUnlock()
	keys, _, created, err := e.directoryKeys(ctx)
	if err != nil {
		return fmt.Errorf("mash: reading the directory: %w", err)
	}
	got := e.fetchRecords(ctx, keys)
	st, err := e.directoryState(ctx) // the confirm read: the stream's state after the records were read
	if err != nil {
		return err
	}
	failed, err := e.installLoaded(ctx, got, created, st, &epoch)
	if err != nil {
		return err
	}
	if failed > 0 {
		return &partialLoadError{failed: failed, total: len(keys)}
	}
	e.mu.Lock()
	for k, g := range marked {
		if cur, ok := e.learnedOutside[k]; ok && cur == g {
			delete(e.learnedOutside, k)
		}
	}
	e.mu.Unlock()
	return nil
}

// markLearnedOutside records that name's record was installed in dir outside the poll. Every call takes the next
// generation (learnGen) for the key, so a full load that snapshotted an earlier generation does not clear a marker
// set after its snapshot. The caller holds e.mu.
func (e *Endpoint) markLearnedOutside(name string) {
	if e.learnedOutside == nil {
		e.learnedOutside = map[string]uint64{}
	}
	e.learnGen++
	e.learnedOutside[name] = e.learnGen
}

// errDirectoryRetry: a full load was not installed, and the next load decides (the poller records no state, so it
// reloads at its next tick).
var errDirectoryRetry = errors.New("mash: directory: the stream was recreated during the load; reloading at the next poll")

// rereadKey is a key a full load read again: the fresh result, and the generation (dirGen) the cache held for the key
// when the load found it refused. installDirectoryAt installs the fresh result only while the key still has that
// generation.
type rereadKey struct {
	r    recordResult
	prev uint64 // the key's dirGen
}

// rereadHook, set only by tests, runs after the refused keys were read again and before the load is installed.
var rereadHook atomic.Pointer[func()]

// installLoaded installs a full load whose listing saw a stream created at listed, and whose confirm read, made after
// the records were fetched, returned st. A stream created at another time than the listing saw was recreated during
// the load: the records read may belong to either stream, so nothing is installed.
//
// A refused key is one the load read at a revision (above zero) below the one cached for it (read under e.mu). Each is
// read again, once, after the confirm read (after it, so the fresh value is no older than any state the load reports;
// the stream's creation time was already checked and a recreate after it is a different stream the fresh read follows).
// The fresh read is the stream's current value: it is installed even when its revision is lower than the cached one.
// A fresh read that fails is a failed read, as a failed fetch is: the cached record is kept and it counts in failed.
//
// epoch is the dirEpoch the load started from (nil: not checked). A load whose stream was found recreated since
// (the epoch moved) is not installed and returns errDirectoryRetry, as is one that finds the recreate itself and a key
// it read again installed since (installDirectoryAt).
func (e *Endpoint) installLoaded(ctx context.Context, got map[string]recordResult, listed time.Time, st DirState, epoch *uint64) (failed int, err error) {
	if !listed.IsZero() && !st.Created.IsZero() && !listed.Equal(st.Created) {
		return 0, errDirectoryRetry
	}
	prevs := map[string]uint64{}
	e.mu.RLock()
	for key, r := range got {
		if r.rev > 0 && r.rev < e.dirRev[key] {
			prevs[key] = e.dirGen[key]
		}
	}
	e.mu.RUnlock()
	var reread map[string]rereadKey
	if len(prevs) > 0 {
		names := make([]string, 0, len(prevs))
		for key := range prevs {
			names = append(names, key)
		}
		fresh := make([]recordResult, len(names))
		parallel(len(names), fetchConcurrency, func(i int) { fresh[i] = e.readFresh(ctx, names[i]) })
		reread = make(map[string]rereadKey, len(names))
		for i, key := range names {
			reread[key] = rereadKey{r: fresh[i], prev: prevs[key]}
		}
	}
	if hp := rereadHook.Load(); hp != nil {
		(*hp)()
	}
	failed, stale := e.installDirectoryAt(got, reread, st.Created, epoch)
	if stale {
		return 0, errDirectoryRetry
	}
	return failed, nil
}

// readFresh reads one key again, outside fetchRecord's test hooks. freshRead, set only by tests, replaces the read.
func (e *Endpoint) readFresh(ctx context.Context, key string) recordResult {
	if e.freshRead != nil {
		return e.freshRead(ctx, key)
	}
	v, rev, err := e.directGetKVAt(ctx, store.DirectoryBucket, key)
	if err != nil {
		return recordResult{err: fmt.Errorf("directory %s: %w", key, err), rev: rev,
			gone: errors.Is(err, jetstream.ErrKeyNotFound) || errors.Is(err, jetstream.ErrKeyDeleted)}
	}
	rec, err := store.ParseRecord(key, v)
	return recordResult{rec: rec, err: err, gone: err != nil, bad: err != nil, rev: rev}
}

// loadDirectoryNewest applies the one message the directory stream gained since the last load (ADR 0210): it reads the
// newest message with one last-by-subject direct get and installs or drops that one key. It returns an error when the
// reply is not the message seq of a directory key, and the caller then does the full reload.
//
// The newest message must also explain the change in the message count, or something else was removed and a record
// we trust may be gone. added is true when the count rose by one: the message must be a put of a key we do not hold.
// When the count stayed the same, one message was replaced: the key must be one we hold (an update or a delete of it).
// Anything else returns an error and the caller does the full reload. The check is made under e.mu, in the same
// critical section that installs the record. A key can already be in e.dir because reloadSender installed a sender's
// record outside the poll, as learn does (learnedOutside holds those keys, each with a generation, until a full load that saw that generation succeeds).
// That returns an error in both cases, and the full reload is correct: with added true, a held key is no new key; with added false, a held key that
// was learned outside the poll may be a new message, not a replacement, so the message that was removed is not known.
func (e *Endpoint) loadDirectoryNewest(ctx context.Context, seq uint64, added bool) error {
	e.mu.RLock()
	epoch := e.dirEpoch // the stream this read starts from
	e.mu.RUnlock()
	key, got, op, val, err := e.directGetNewest(ctx, store.DirectoryBucket)
	if err != nil {
		return err
	}
	if got != seq {
		return fmt.Errorf("directory: newest message is %d, want %d", got, seq)
	}
	if !recordKey(key) {
		return fmt.Errorf("directory: newest message has no usable key")
	}
	if hp := fetchRecordHook.Load(); hp != nil { // tests: a read that fails before it is made, as in fetchRecord
		if err := (*hp)(key); err != nil {
			return err
		}
	}
	var r recordResult
	switch op {
	case "DEL", "PURGE":
		r = recordResult{err: jetstream.ErrKeyDeleted, gone: true, rev: got}
	default:
		rec, perr := store.ParseRecord(key, val)
		r = recordResult{rec: rec, err: perr, gone: perr != nil, bad: perr != nil, rev: got}
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.dirEpoch != epoch {
		return errors.New("directory: the stream was recreated during the read") // the reply may be the old stream's: the full reload decides
	}
	old, had := e.dir[key]
	if added {
		if had || op == "DEL" || op == "PURGE" {
			return fmt.Errorf("directory: a new message does not add a new key")
		}
	} else if !had {
		return fmt.Errorf("directory: a replaced message is not a key we hold")
	} else if _, outside := e.learnedOutside[key]; outside {
		return fmt.Errorf("directory: a replaced message is a key learned outside the poll")
	}
	if had && r.rev < e.dirRev[key] {
		return nil // the record held was read at a newer revision than this message
	}
	e.warnBad(key, r)
	if had && e.byUser[old.User] == key {
		delete(e.byUser, old.User)
	}
	if r.err != nil {
		delete(e.dir, key)
		delete(e.lastSeen, key) // a dropped key keeps no presence for whoever is added under it later
		if r.gone && r.rev > 0 {
			e.setDirRev(key, r.rev) // the marker's revision: a read of the old record made before it is refused
		} else {
			delete(e.dirRev, key)
			e.bumpGen(key)
		}
		return nil
	}
	if had && old.User != r.rec.User {
		delete(e.lastSeen, key) // an answer the old key signed is not presence for the new key
	}
	if e.dir == nil {
		e.dir = map[string]store.Record{}
	}
	if e.byUser == nil {
		e.byUser = map[string]string{}
	}
	e.dir[key] = r.rec
	e.setDirRev(key, r.rev)
	e.byUser[r.rec.User] = key
	return nil
}

// setDirRev records the revision a cached record was read at, and takes the key's next generation. Call it with e.mu
// held.
func (e *Endpoint) setDirRev(key string, rev uint64) {
	if e.dirRev == nil {
		e.dirRev = map[string]uint64{}
	}
	e.dirRev[key] = rev
	e.bumpGen(key)
}

// bumpGen gives key the next mutation generation (dirMut counts every install of any key and never goes back, not
// even when the stream is recreated), so a reused revision cannot hide an install. Call it with e.mu held.
func (e *Endpoint) bumpGen(key string) {
	if e.dirGen == nil {
		e.dirGen = map[string]uint64{}
	}
	e.dirMut++
	e.dirGen[key] = e.dirMut
}

// partialLoadError: some records could not be read (transiently) in a directory load that otherwise worked.
type partialLoadError struct{ failed, total int }

func (p *partialLoadError) Error() string {
	return fmt.Sprintf("mash: directory: %d of %d records could not be read; retrying at the next poll", p.failed, p.total)
}

// installDirectory is installDirectoryAt for a snapshot whose creation time is not known and that read nothing again.
func (e *Endpoint) installDirectory(got map[string]recordResult) (failed int) {
	failed, _ = e.installDirectoryAt(got, nil, time.Time{}, nil)
	return failed
}

// installDirectoryAt replaces the in-memory directory with the records read. A key that is gone (absent, deleted, not a
// usable record) is left out; a key whose read failed keeps its previous record, if any. It returns how many reads failed.
//
// A snapshot never takes back a newer record that a stale read in flight would overwrite: a key cached at a higher
// revision than the one read (or than the delete marker read for it) keeps its cached record. A key that is gone with a
// known revision (a delete marker, or a value that is not a usable record) keeps that revision with no record, and a
// put read at a lower revision than it is treated as gone too; such revisions are rebuilt from each snapshot, for the
// keys it lists.
//
// The revisions are sequences of the directory stream, and a stream that is restored from a backup or deleted and made
// again numbers its records from a lower sequence. A key the load would refuse for that reason was read again
// (reread: the fresh result and the generation the key had when it was found refused, prev). The fresh result is
// the stream's current value (History 1) and is installed even at a lower revision, but only while dirGen[key] still
// equals prev, checked here under e.mu: when it changed, a concurrent read installed something since (at any revision,
// a reused one included), and that stays, with its revision. When this load also finds the stream recreated, it cannot
// tell which stream that install is from: nothing is installed or changed and stale is true.
// A fresh read that failed keeps the cached record and counts in failed.
//
// created is the creation time of the stream as a state read made after the records were fetched saw it (zero: not
// known). A creation time that differs from the one the revisions were read from means the stream was recreated: dirRev
// is emptied, dirEpoch moves and the snapshot is installed as read (a key read again installs its fresh result). The
// first creation time set moves dirEpoch too: a load or read that started before it may be of another stream.
//
// epoch, when not nil, is the dirEpoch the load started from. When it is not the current one the stream was recreated
// since (by another load or by reloadSender), the records read may belong to the old stream, and nothing is installed:
// stale is true. stale is also true for the recreate with an install since the read again, above.
func (e *Endpoint) installDirectoryAt(got map[string]recordResult, reread map[string]rereadKey, created time.Time, epoch *uint64) (failed int, stale bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if epoch != nil && *epoch != e.dirEpoch {
		return 0, true
	}
	reset := !created.IsZero() && !e.dirCreated.IsZero() && !created.Equal(e.dirCreated)
	if reset {
		for key, rr := range reread {
			if e.dirGen[key] != rr.prev {
				return 0, true // installed since the read again, from the old stream or the new: the next load decides
			}
		}
		e.dirRev = nil
	}
	if reset || !created.IsZero() && e.dirCreated.IsZero() {
		e.dirEpoch++
	}
	if !created.IsZero() {
		e.dirCreated = created
	}
	dir := make(map[string]store.Record, len(got))
	rev := make(map[string]uint64, len(got))
	keep := func(key string) {
		dir[key] = e.dir[key]
		rev[key] = e.dirRev[key]
	}
	for key, r := range got {
		_, cached := e.dir[key]
		marker := uint64(0) // the revision of the delete marker held for a key that is not cached
		if !cached {
			marker = e.dirRev[key]
		}
		if rr, ok := reread[key]; ok {
			r = rr.r
			e.warnBad(key, r)
			since := e.dirGen[key] != rr.prev // a concurrent read installed something since: it stays
			heldRev := e.dirRev[key]
			switch {
			case r.err != nil && !r.gone:
				failed++
				fallthrough
			case since:
				if cached {
					dir[key] = e.dir[key]
					rev[key] = heldRev
				} else if heldRev > 0 {
					rev[key] = heldRev
				}
			case r.err == nil:
				dir[key] = r.rec
				rev[key] = r.rev
				e.bumpGen(key)
			case r.rev > 0:
				rev[key] = r.rev // gone at a known revision: no record, the marker's revision
				e.bumpGen(key)
			}
			continue
		}
		e.warnBad(key, r)
		newer := cached && r.rev > 0 && e.dirRev[key] > r.rev
		switch {
		case newer:
			keep(key)
		case r.err == nil && r.rev > 0 && r.rev < marker:
			rev[key] = marker // a put older than the marker held: gone, as the marker says
		case r.err == nil:
			dir[key] = r.rec
			rev[key] = r.rev
			e.bumpGen(key)
		case !r.gone:
			failed++
			if cached {
				keep(key)
			} else if marker > 0 {
				rev[key] = marker // the read failed: the marker held still stands
			}
		case r.rev > 0:
			rev[key] = max(r.rev, marker) // gone at a known revision: no record, the marker's revision
			e.bumpGen(key)
		}
	}
	for n, old := range e.dir {
		if r, ok := dir[n]; !ok || old.User != r.User {
			delete(e.lastSeen, n) // an answer the old key signed is not presence for the new key, or for none
			if !ok {
				e.bumpGen(n) // removed: a load that read the key earlier must not put it back (its generation moved)
			}
		}
	}
	for key := range e.dirRev {
		if _, ok := rev[key]; !ok {
			e.bumpGen(key) // a revision marker (a delete marker too) that this load drops: an earlier load's reread must not restore the key
		}
	}
	e.dir = dir
	e.dirRev = rev
	e.byUser = make(map[string]string, len(dir))
	for n, r := range dir {
		e.byUser[r.User] = n
	}
	e.fullDir = true
	return failed, false
}

// maxFailedLookups bounds the remembered failed sender lookups.
const maxFailedLookups = 1024

// reloadSender reads the directory record of the endpoint a message's sender header names, bypassing the cached
// directory, and installs it when it is the record of the header's key. It reports whether the cache changed.
func (e *Endpoint) reloadSender(h sap.SenderHeader) bool {
	if h.Name == "" || h.User == "" || !recordKey(h.Name) {
		return false
	}
	// A lookup that found nothing for this (name, key) is not repeated for one directory poll interval, and the memory
	// of them is bounded: a full table evicts its oldest entry, never refusing a lookup.
	fail := h.Name + "\x00" + h.User
	e.mu.Lock()
	if until, ok := e.failedLookups[fail]; ok && time.Now().Before(until) {
		e.mu.Unlock()
		return false
	}
	if len(e.failedLookups) >= maxFailedLookups {
		// Full: expired entries go, and if none had expired the oldest (the earliest to expire) makes room, so a
		// flood of fake keys never stops the lookup of a real new sender.
		now := time.Now()
		oldestK, oldest := "", time.Time{}
		for k, until := range e.failedLookups {
			if !now.Before(until) {
				delete(e.failedLookups, k)
			} else if oldestK == "" || until.Before(oldest) {
				oldestK, oldest = k, until
			}
		}
		if len(e.failedLookups) >= maxFailedLookups && oldestK != "" {
			delete(e.failedLookups, oldestK)
		}
	}
	e.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	changed, recreated := e.readSender(ctx, h, fail)
	if recreated { // the read was dropped: make it once more, against the current epoch
		changed, _ = e.readSender(ctx, h, fail)
	}
	return changed
}

// readSender is one read of reloadSender's. recreated is true when the read was dropped because the stream was found
// recreated while it was in flight: a read that failed or saw another key is then not remembered as a failed lookup.
func (e *Endpoint) readSender(ctx context.Context, h sap.SenderHeader, fail string) (changed, recreated bool) {
	e.mu.RLock()
	epoch := e.dirEpoch // the stream this read starts from: a recreate found since makes the read one of the old stream
	e.mu.RUnlock()
	r := e.fetchRecord(ctx, h.Name)
	if r.err != nil || r.rec.User != h.User {
		e.mu.Lock()
		defer e.mu.Unlock()
		if e.dirEpoch != epoch {
			return false, true
		}
		if e.failedLookups == nil {
			e.failedLookups = map[string]time.Time{}
		}
		e.failedLookups[fail] = time.Now().Add(DirectoryPoll)
		return false, false
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.dirEpoch != epoch {
		return false, true // another read found the stream recreated while this one was in flight: it may hold the old stream's record
	}
	if e.dir == nil {
		e.dir = map[string]store.Record{}
	}
	if r.rev != 0 && r.rev < e.dirRev[h.Name] { // rev 0: not known, never refused
		// The cache holds a revision above this read's: the record was replaced while the read was in flight, or the
		// stream was restored or recreated and numbers its records again. The stream's creation time tells a recreate
		// (asked without e.mu held): the revisions held are then of the old stream, and the read is installed.
		old, gen := e.dirCreated, e.dirGen[h.Name]
		e.mu.Unlock()
		st, err := e.directoryState(ctx)
		var fresh recordResult
		if err == nil && !st.Created.IsZero() && !old.IsZero() && !st.Created.Equal(old) {
			// The first read may have come from the old stream (it was made before the state read): read again, now
			// that the state says which stream is current, and install that read.
			fresh = e.fetchRecord(ctx, h.Name)
		}
		e.mu.Lock()
		if !e.dirCreated.Equal(old) || e.dirEpoch != epoch {
			return false, true
		}
		// A generation that moved is an install made while e.mu was free: this read does not replace it.
		if err != nil || st.Created.IsZero() || old.IsZero() || st.Created.Equal(old) || e.dirGen[h.Name] != gen {
			return false, false
		}
		if fresh.err != nil || fresh.rec.User != h.User {
			return false, false
		}
		r = fresh
		e.dirCreated = st.Created
		e.dirRev = nil
		e.dirEpoch++
	}
	if old, ok := e.dir[h.Name]; ok && old.User == r.rec.User {
		e.setDirRev(h.Name, max(r.rev, e.dirRev[h.Name]))
		return false, false
	}
	if old, ok := e.dir[h.Name]; ok && e.byUser[old.User] == h.Name {
		delete(e.byUser, old.User)
	}
	if old, ok := e.dir[h.Name]; ok && old.User != r.rec.User {
		delete(e.lastSeen, h.Name) // an answer the old key signed is not presence for the new key
	}
	e.dir[h.Name] = r.rec
	e.setDirRev(h.Name, r.rev)
	e.markLearnedOutside(h.Name)
	if e.byUser == nil {
		e.byUser = map[string]string{}
	}
	e.byUser[r.rec.User] = h.Name
	return true, false
}
