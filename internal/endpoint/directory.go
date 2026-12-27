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

	"github.com/bogworks/mash/internal/sap"
	"github.com/bogworks/mash/internal/sapsdk"
	"github.com/bogworks/mash/internal/store"
	"github.com/bogworks/mash/internal/storedmsg"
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
	if h := e.s5Hook(); h != nil {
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
	// Ours is whether the lease names this open endpoint's own instance, not another process that holds the same name.
	Ours bool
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
	info := LeaseInfo{Host: lv.Host, Version: lv.Version, Ours: lv.Instance == e.instance}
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
//
// A one-message load that began later and was installed first saw one key, so it does not stand for this load: the
// whole directory is read again, under a new number and with the markers snapshotted again, at most learnRounds times
// in all. Then errDirectoryMoved is returned.
func (e *Endpoint) loadDirectory(ctx context.Context) (err error) {
	for n := 0; n < learnRounds; n++ {
		if err = e.loadDirectoryOnce(ctx); !errors.Is(err, errDirectoryMoved) {
			break
		}
	}
	return err
}

// errDirectoryMoved: one-message loads that began later were installed while a full load read the directory.
var errDirectoryMoved = errors.New("mash: directory: it changed while it was read; try again")

// loadDirectoryOnce is one round of loadDirectory.
func (e *Endpoint) loadDirectoryOnce(ctx context.Context) error {
	e.mu.Lock()
	e.loadStarted++
	load := e.loadStarted
	marked := make(map[string]uint64, len(e.learnedOutside))
	for k, g := range e.learnedOutside {
		marked[k] = g
	}
	e.mu.Unlock()
	keys, _, created, err := e.directoryKeys(ctx)
	if err != nil {
		return fmt.Errorf("mash: reading the directory: %w", err)
	}
	got := e.fetchRecords(ctx, keys)
	st, err := e.directoryState(ctx) // the confirm read: the stream's state after the records were read
	if err != nil {
		return err
	}
	failed, stale, err := e.installLoad(ctx, load, got, created, st)
	if err != nil || stale { // stale: what is installed is at least as new, and the markers are left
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

// errDirectoryRetry: a load was not installed, and the next load decides (the poller records no state, so it
// reloads at its next tick; after loadDirectoryNewest it does the full load at once).
var errDirectoryRetry = errors.New("mash: directory: the stream was recreated during the load; reloading at the next poll")

// rereadKey is a key a full load read again: the fresh result, and the revision the cache held for the key when the
// load found it refused. installDirectoryAt installs the fresh result only while the cache still holds that revision.
type rereadKey struct {
	r    recordResult
	prev uint64
}

// rereadHook, set only by tests, runs after the refused keys were read again and before they are installed.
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
func (e *Endpoint) installLoaded(ctx context.Context, got map[string]recordResult, listed time.Time, st DirState) (failed int, err error) {
	failed, _, err = e.installLoad(ctx, 0, got, listed, st)
	return failed, err
}

// installLoad is installLoaded for the full load numbered load (0: not numbered). stale reports that a full load that
// began later was installed already, so this one changed nothing; err is then that one's partialLoadError, if it had
// one. When only one-message loads that began later were installed, nothing changes and err is errDirectoryMoved.
func (e *Endpoint) installLoad(ctx context.Context, load uint64, got map[string]recordResult, listed time.Time,
	st DirState) (failed int, stale bool, err error) {
	if !listed.IsZero() && !st.Created.IsZero() && !listed.Equal(st.Created) {
		return 0, false, errDirectoryRetry
	}
	prevs := map[string]uint64{}
	e.mu.RLock()
	for key, r := range got {
		if r.rev > 0 && r.rev < e.dirRev[key] {
			prevs[key] = e.dirRev[key]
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
	e.mu.Lock()
	defer e.unlockAndWarn()
	if load != 0 {
		if load < e.fullInstalled {
			if e.loadPartial != nil { // the poller must not take itself for up to date
				return 0, true, e.loadPartial
			}
			return 0, true, nil
		}
		if load < e.loadInstalled {
			return 0, false, errDirectoryMoved
		}
		e.loadInstalled, e.fullInstalled = load, load
	}
	failed = e.installLocked(got, reread, st.Created)
	if load != 0 {
		e.loadPartial = nil
		if failed > 0 {
			e.loadPartial = &partialLoadError{failed: failed, total: len(got)}
		}
	}
	return failed, false, nil
}

// readFresh reads one key again, outside fetchRecord's test hooks. freshRead, set only by tests, replaces the read.
func (e *Endpoint) readFresh(ctx context.Context, key string) recordResult {
	if e.freshRead != nil {
		return e.freshRead(ctx, key)
	}
	return e.readRecord(ctx, key)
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
//
// The same holds with added false for a key held at seq itself, whoever loaded it (ADR 0309): it was read before the
// poll counted that message (by a Reload, or by the poll's own full load, which records the state read before it), so
// it may be a new message and not a replacement.
func (e *Endpoint) loadDirectoryNewest(ctx context.Context, seq uint64, added bool) error {
	e.mu.Lock()
	e.loadStarted++
	load := e.loadStarted
	e.mu.Unlock()
	v, err := e.directoryEntry(ctx, "")
	if err != nil && !errors.Is(err, storedmsg.ErrNotEntry) {
		return err
	}
	key, got := v.Key, v.Revision // both are empty when the answer hides whose it is: then the full reload finds it
	if got != seq {
		return fmt.Errorf("directory: newest message is %d, want %d", got, seq)
	}
	if !storedmsg.Name(key) {
		return fmt.Errorf("directory: newest message has no usable key")
	}
	if hp := fetchRecordHook.Load(); hp != nil { // tests: a read that fails before it is made, as in fetchRecord
		if err := (*hp)(key); err != nil {
			return err
		}
	}
	r := recordOf(key, v, err)
	e.mu.Lock()
	defer e.unlockAndWarn()
	if load < e.loadInstalled { // a load that began later was installed
		if e.loadPartial != nil {
			return errDirectoryRetry // it missed records: the full load follows
		}
		return nil
	}
	old, had := e.dir[key]
	if added {
		if had || v.Deleted {
			return fmt.Errorf("directory: a new message does not add a new key")
		}
	} else if !had {
		return fmt.Errorf("directory: a replaced message is not a key we hold")
	} else if _, outside := e.learnedOutside[key]; outside {
		return fmt.Errorf("directory: a replaced message is a key learned outside the poll")
	} else if e.dirRev[key] == seq {
		return fmt.Errorf("directory: the newest message was read before the poll counted it")
	}
	if had && r.rev < e.dirRev[key] {
		return nil // the record held was read at a newer revision than this message
	}
	e.loadInstalled = load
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

// setDirRev records the revision a cached record was read at. Call it with e.mu held.
func (e *Endpoint) setDirRev(key string, rev uint64) {
	if e.dirRev == nil {
		e.dirRev = map[string]uint64{}
	}
	e.dirRev[key] = rev
}

// partialLoadError: some records could not be read (transiently) in a directory load that otherwise worked.
type partialLoadError struct{ failed, total int }

func (p *partialLoadError) Error() string {
	return fmt.Sprintf("mash: directory: %d of %d records could not be read; retrying at the next poll", p.failed, p.total)
}

// installDirectory is installDirectoryAt for a snapshot whose creation time is not known and that read nothing again.
func (e *Endpoint) installDirectory(got map[string]recordResult) (failed int) {
	return e.installDirectoryAt(got, nil, time.Time{})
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
// (reread: the fresh result and the revision the cache held when the key was found refused, prev). The fresh result is
// the stream's current value (History 1) and is installed even at a lower revision, but only while dirRev[key] still
// equals prev, checked here under e.mu: when it changed, a concurrent read installed something since, and that stays.
// A fresh read that failed keeps the cached record and counts in failed.
//
// created is the creation time of the stream as a state read made after the records were fetched saw it (zero: not
// known). A creation time that differs from the one the revisions were read from means the stream was recreated: dirRev
// is emptied and the snapshot is installed as read (a key read again installs its fresh result).
func (e *Endpoint) installDirectoryAt(got map[string]recordResult, reread map[string]rereadKey, created time.Time) (failed int) {
	e.mu.Lock()
	defer e.unlockAndWarn()
	return e.installLocked(got, reread, created)
}

// installLocked is installDirectoryAt with e.mu held.
func (e *Endpoint) installLocked(got map[string]recordResult, reread map[string]rereadKey, created time.Time) (failed int) {
	reset := !created.IsZero() && !e.dirCreated.IsZero() && !created.Equal(e.dirCreated)
	if reset {
		e.dirRev = nil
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
			switch {
			case r.err != nil && !r.gone:
				failed++
				fallthrough
			case !reset && e.dirRev[key] != rr.prev: // a concurrent read installed something since: it stays
				if cached {
					keep(key)
				} else if marker > 0 {
					rev[key] = marker
				}
			case r.err == nil:
				dir[key] = r.rec
				rev[key] = r.rev
			case r.rev > 0:
				rev[key] = r.rev // gone at a known revision: no record, the marker's revision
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
		case !r.gone:
			failed++
			if cached {
				keep(key)
			} else if marker > 0 {
				rev[key] = marker // the read failed: the marker held still stands
			}
		case r.rev > 0:
			rev[key] = max(r.rev, marker) // gone at a known revision: no record, the marker's revision
		}
	}
	for n, old := range e.dir {
		if r, ok := dir[n]; !ok || old.User != r.User {
			delete(e.lastSeen, n) // an answer the old key signed is not presence for the new key, or for none
		}
	}
	e.fullLoads++
	e.dir = dir
	e.dirRev = rev
	e.byUser = make(map[string]string, len(dir))
	for n, r := range dir {
		e.byUser[r.User] = n
	}
	e.fullDir = true
	return failed
}

// maxFailedLookups bounds the remembered failed sender lookups.
const maxFailedLookups = 1024

// A read of a sender's record that failed is remembered for unreadLookupFor. Mail it left unchecked is tried again
// after unreadRetryFirst, doubled with every delivery up to unreadRetryMax, and logged once per unreadTellEvery.
var (
	unreadLookupFor  = time.Second
	unreadRetryFirst = time.Second
	unreadRetryMax   = 30 * time.Second
	unreadTellEvery  = time.Minute
)

// failedLookup is a sender lookup that installed nothing, not repeated before until. unread is why the read gave no
// answer, nil when it found no record of that key. told is when mail left unchecked by it was last logged.
type failedLookup struct {
	until  time.Time
	unread error
	told   time.Time
}

// unreadRetryDelay is how long mail left unchecked waits after its delivery number n.
func unreadRetryDelay(n uint64) time.Duration {
	d := unreadRetryFirst
	for ; n > 1 && d < unreadRetryMax; n-- {
		d *= 2
	}
	return min(d, unreadRetryMax)
}

// tellUnread reports whether mail of h's sender left unchecked is to be logged now.
func (e *Endpoint) tellUnread(h sap.SenderHeader) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	fail := h.Name + "\x00" + h.User
	f, ok := e.failedLookups[fail]
	if !ok {
		return true
	}
	if time.Since(f.told) < unreadTellEvery {
		return false
	}
	f.told = time.Now()
	e.failedLookups[fail] = f
	return true
}

// reloadSender reads the directory record of the endpoint a message's sender header names, bypassing the cached
// directory, and installs it when it is the record of the header's key. It reports whether the cache changed; in name
// whom the cache held for that key just then, "" when nobody or the read found nothing; and in unread why there is no
// answer: the read failed, or full loads overtook it in every round.
func (e *Endpoint) reloadSender(h sap.SenderHeader) (changed bool, name string, unread error) {
	if h.Name == "" || h.User == "" || !storedmsg.Name(h.Name) {
		return false, "", nil
	}
	// A lookup that found nothing for this (name, key) is not repeated for one directory poll interval, one that failed
	// for unreadLookupFor. The memory of them is bounded: a full table evicts its oldest, never refusing a lookup.
	fail := h.Name + "\x00" + h.User
	e.mu.Lock()
	if f, ok := e.failedLookups[fail]; ok && time.Now().Before(f.until) {
		e.mu.Unlock()
		return false, "", f.unread
	}
	if len(e.failedLookups) >= maxFailedLookups {
		// Full: expired entries go, and if none had expired the oldest (the earliest to expire) makes room, so a
		// flood of fake keys never stops the lookup of a real new sender.
		now := time.Now()
		oldestK, oldest := "", time.Time{}
		for k, f := range e.failedLookups {
			if !now.Before(f.until) {
				delete(e.failedLookups, k)
			} else if oldestK == "" || f.until.Before(oldest) {
				oldestK, oldest = k, f.until
			}
		}
		if len(e.failedLookups) >= maxFailedLookups && oldestK != "" {
			delete(e.failedLookups, oldestK)
		}
	}
	e.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	missed := false
	open := e.readAgain([]string{h.Name}, func(keys []string, seen uint64) []string {
		r := e.fetchRecord(ctx, h.Name)
		if r.err != nil && !r.gone {
			unread = r.err
		}
		if missed = r.err != nil || r.rec.User != h.User; missed {
			return nil
		}
		e.mu.Lock()
		defer e.mu.Unlock()
		if e.maybePurged(h.Name, seen) {
			return keys
		}
		changed = e.installSender(h.Name, r)
		name = e.byUser[h.User] // now: a full load that listed before the sender was added can drop it again
		return nil
	})
	if len(open) > 0 {
		unread = fmt.Errorf("directory %s: full loads overtook every read of it", h.Name)
	}
	if missed || len(open) > 0 {
		hold := DirectoryPoll
		if unread != nil {
			hold = unreadLookupFor
		}
		e.mu.Lock()
		defer e.mu.Unlock()
		if e.failedLookups == nil {
			e.failedLookups = map[string]failedLookup{}
		}
		e.failedLookups[fail] = failedLookup{until: time.Now().Add(hold), unread: unread, told: e.failedLookups[fail].told}
		return false, "", unread
	}
	return changed, name, nil
}

// installSender installs the record reloadSender read for name, and reports whether the cache changed. The caller
// holds e.mu.
func (e *Endpoint) installSender(name string, r recordResult) bool {
	if e.dir == nil {
		e.dir = map[string]store.Record{}
	}
	if r.rev != 0 && r.rev < e.dirRev[name] { // rev 0: not known, never refused
		return false // the cache holds a record read after this one: it was replaced while this read was in flight
	}
	if old, ok := e.dir[name]; ok && old.User == r.rec.User {
		e.setDirRev(name, max(r.rev, e.dirRev[name]))
		return false
	}
	if old, ok := e.dir[name]; ok && e.byUser[old.User] == name {
		delete(e.byUser, old.User)
	}
	if old, ok := e.dir[name]; ok && old.User != r.rec.User {
		delete(e.lastSeen, name) // an answer the old key signed is not presence for the new key
	}
	e.dir[name] = r.rec
	e.setDirRev(name, r.rev)
	e.markLearnedOutside(name)
	if e.byUser == nil {
		e.byUser = map[string]string{}
	}
	e.byUser[r.rec.User] = name
	return true
}
