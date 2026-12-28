package endpoint

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/bogworks/mash/internal/config"
	"github.com/bogworks/mash/internal/delivery"
	"github.com/bogworks/mash/internal/sap"
)

// Refusing unverified mail. Only mail whose trust is verified reaches the session, the inbox listing and mash read.
// Mail that is unsigned (absent), signed by an unknown key, claimed but unproven, or stale is dropped and counted, and
// the sender is not told. accept_unverified (MASH_ACCEPT_UNVERIFIED, mash serve --accept-unverified) delivers it, with
// its label, as before. Forged and malformed mail was never shown and still is not (classify).

// refusedSeqsFile lists, one decimal stream sequence per line, the inbox messages serve refused. The inbox stream keeps
// everything the server stored, so the counts mash inbox reports leave these out: the file says which they are. It is a
// help for the counts only; a missing or damaged file means the counts include the refused mail still stored.
//
// The count file (RefusedFile) is the running count, which includes the sequences pruned from this file. The file
// therefore also records how many it dropped (refusedSeqsPruned), so that count == pruned + recorded sequences holds
// after every write and a count left low by a kill can be repaired from the file alone.
const refusedSeqsFile = "refused-unverified.seqs"

// refusedSeqsHeader opens the sequences file: the identity of the inbox stream the sequences belong to (its name and
// creation time, as the spool binds to). Stream sequences restart when a stream is recreated, so a file of another
// stream's identity is stale: its sequences and the count beside it are discarded, never applied to the new stream.
const refusedSeqsHeader = "stream "

// refusedSeqsKeep is the size at which the file is pruned: past twice that, the sequences below the inbox stream's
// first sequence (gone from the stream) are dropped, and the number dropped is added to the file's pruned marker. A
// sequence the stream still holds is never dropped.
var refusedSeqsKeep = 4096

// refusedSeqsPruned opens the marker line "pruned N": N is the decimal count of sequences dropped from this file so far,
// for the stream identity in its header. A reader that does not know the marker ignores it, as it ignores any line that
// is not a decimal sequence (ParseUint fails and the line is skipped), so an older mash reads the same sequences.
const refusedSeqsPruned = "pruned "

// judgedSinceFile is the second state file beside the sequences file. Its first line "<stream id> <from>" says from
// which ack floor the sequences file is a reliable record of every refusal: messages at or below from were acked
// before the list was (re)built, so an absence from the list proves nothing about them. Another program may receive the
// same mail and write no list (NoRecords), so serve adds "judged <to>": serve itself judged the mail after from up to
// to. Lines "judged <from> <to>" are older such ranges. v0.6.6 reads and writes the first line only. Only a sequence in
// a range, acked by a serve that kept the list, is vouched for as judged and kept (judgedAndKept).
const judgedSinceFile = "judged-since"

// judgedRangesKeep is how many older ranges the file keeps; the oldest is dropped.
const judgedRangesKeep = 32

// judgedSince is the judged-since file as read.
type judgedSince struct {
	id    string
	from  uint64
	two   bool // there is a second line; without it (v0.6.6's file) all mail after from counts
	to    uint64
	older [][2]uint64
}

// covers reports whether the file vouches that serve judged seq.
func (j judgedSince) covers(seq uint64) bool {
	if seq > j.from && (!j.two || seq <= j.to) {
		return true
	}
	return slices.ContainsFunc(j.older, func(r [2]uint64) bool { return seq > r[0] && seq <= r[1] })
}

// next makes the present range an older one, unless it is empty, and begins an empty one at at.
func (j *judgedSince) next(at uint64) {
	if j.to > j.from {
		j.older = append(j.older, [2]uint64{j.from, j.to})
		j.older = j.older[max(0, len(j.older)-judgedRangesKeep):]
	}
	j.from, j.to = max(j.from, at), at
}

// judging is what serve holds in memory to raise <to>; guarded by refusedMu. It is zero, and nothing is written, until
// startJudged: only serve writes what it judged.
type judging struct {
	id        string
	delivered uint64 // the consumer's last delivered stream sequence when serve started
	highest   uint64 // the highest sequence decided since
	undecided map[uint64]bool
	told      bool   // a failed write was logged
	seen      uint64 // the consumer's own sequence of the last delivery serve saw
	gap       bool   // somebody else may have received mail: <to> does not rise
	fresh     uint64 // the stream sequence of the delivery now judged, when it is its first
	// keys are those of the mail judge handed on -> the latest store time.
	keys map[string]time.Time
}

// judgedKeysPrune is the size from which old keys are forgotten: larger, and after longer, than in seenSet. seenSet can
// still know an old key that is forgotten here, as it forgets only while it grows (ADR 0320).
const judgedKeysPrune = 1024

// noteKey records the key of mail judge hands on and reports whether it was known: the mail may then be a copy.
func (e *Endpoint) noteKey(p delivery.Pending) (known bool) {
	refusedMu.Lock()
	defer refusedMu.Unlock()
	g := &e.judging
	if g.id == "" || p.Key == "" {
		return false
	}
	at, known := g.keys[p.Key]
	if len(g.keys) >= judgedKeysPrune {
		keep := 2 * newSeenSet(e.dupWindow()).retention()
		maps.DeleteFunc(g.keys, func(_ string, at time.Time) bool { return p.Mail.At.Sub(at) >= keep })
	}
	if p.Mail.At.After(at) {
		at = p.Mail.At
	}
	g.keys[p.Key] = at
	return known
}

// decided counts mail that judge left open as judged: it is no copy, or its drop is written down.
func (e *Endpoint) decided(p delivery.Pending) {
	if p.Again {
		e.noteJudged(p.Mail.Seq, true)
	}
}

// startJudged begins serve's record, before its first message. What was delivered before and lies above <to> was not
// judged by a serve that wrote it down: that gap is left out.
func (e *Endpoint) startJudged(id string, delivered, seen uint64) {
	if e.noRecords || e.cfg.StateDir == "" {
		return
	}
	refusedMu.Lock()
	e.judging = judging{id: id, delivered: delivered, seen: seen, undecided: map[uint64]bool{}, keys: map[string]time.Time{}}
	refusedMu.Unlock()
	e.noteJudged(0, true)
}

// noteDelivered looks at every delivery before it is judged. The consumer counts its deliveries to anybody, one by one:
// a number that serve did not see means that somebody else may have received mail, and refused it.
func (e *Endpoint) noteDelivered(meta *jetstream.MsgMetadata) {
	refusedMu.Lock()
	defer refusedMu.Unlock()
	g := &e.judging
	g.gap = g.gap || meta.Sequence.Consumer != g.seen+1
	g.seen, g.fresh = meta.Sequence.Consumer, 0
	if meta.NumDelivered == 1 {
		g.fresh = meta.Sequence.Stream
	}
}

// noteJudged records that seq was decided, or could not be. It is called before a decided message is acked, nak'd or
// handed on. A failed write leaves <to> too low, which hides and never shows.
func (e *Endpoint) noteJudged(seq uint64, decided bool) {
	refusedMu.Lock()
	g := &e.judging
	var err error
	if g.id != "" {
		end := uint64(0) // a first delivery above all known: what others got first is below it, and the gap ends
		if decided {
			delete(g.undecided, seq)
			if g.gap && seq == g.fresh && seq > max(g.highest, g.delivered) {
				end = seq
			}
			g.highest = max(g.highest, seq)
		} else {
			g.undecided[seq] = true
		}
		err = e.saveJudgedLocked(end)
	}
	tell := err != nil && !g.told
	g.told = g.told || err != nil
	refusedMu.Unlock()
	if tell {
		e.log.Printf("what serve has judged could not be recorded: %v", err)
	}
}

// saveJudgedLocked brings the file up to what serve knows. It reads the file again and only raises: another process
// may have written it. end, when not 0, is the message that ends the gap. The caller holds refusedMu.
func (e *Endpoint) saveJudgedLocked(end uint64) error {
	g := &e.judging
	dir, err := SpoolDir(e.cfg)
	if err != nil {
		return err
	}
	p := filepath.Join(dir, judgedSinceFile)
	j, ok := readJudgedSince(p)
	if !ok || j.id != g.id {
		return nil
	}
	changed, ended := false, false
	switch {
	case !j.two:
		j.two, j.to, changed = true, g.delivered, true
	case g.delivered > j.to:
		j.next(g.delivered)
		changed = true
	case end > max(j.from, j.to):
		j.next(end - 1)
		changed, ended = true, true
	}
	to := g.highest
	if g.gap && !ended {
		to = 0
	}
	for seq := range g.undecided {
		if seq > max(j.from, j.to) { // one at or below is in a range already, or never will be
			to = min(to, seq-1)
		}
	}
	if to > j.to {
		j.to, changed = to, true
	}
	if !changed {
		return nil
	}
	if err := writeJudgedSince(p, j); err != nil {
		return err // the gap stays: the next write must not stretch the old range over it
	}
	g.gap = g.gap && !ended
	return nil
}

// decidedLocked is the highest sequence serve has decided for the stream id, which <to> in the file lies below when a
// write failed; 0 when serve has no record of this stream. The caller holds refusedMu.
func (e *Endpoint) decidedLocked(id string) uint64 {
	if e.judging.id != id {
		return 0
	}
	return e.judging.highest
}

// writeFloorLocked writes the judged-since file after a list was lost: nothing at or below from is vouched for, so
// the older ranges go. from rises at least to <to> of this stream and to what serve has decided: nothing judged before
// the loss is vouched for. <to> stays, and may be below from: that range is empty. The caller holds refusedMu.
func (e *Endpoint) writeFloorLocked(path, id string, from uint64) error {
	j := judgedSince{id: id, from: max(from, e.decidedLocked(id)), two: true}
	if old, ok := readJudgedSince(path); ok && old.id == id {
		j.from, j.to = max(j.from, old.from, old.to), old.to
	}
	return writeJudgedSince(path, j)
}

// refusedMu serialises the writers of the count and the sequence list, so concurrent arrivals lose no count.
var refusedMu sync.Mutex

// refusedFileReads counts the reads of the sequences file (tests check a reader does not parse it per message).
var refusedFileReads atomic.Int64

// refuses reports whether mail of this trust is refused: accept_unverified is off and the trust is not verified.
func (e *Endpoint) refuses(t sap.Trust) bool {
	return !e.cfg.AcceptUnverified && t != sap.TrustVerified
}

// refuse records one refused message: the count (RefusedFile, replaced whole), the sequence and one line on the log
// without the body. A failure to write is logged and reported: the message is then not acknowledged. It reports whether the
// refusal is recorded and whether this call added it.
func (e *Endpoint) refuse(seq uint64, claimed string, trust sap.Trust) (recorded, added bool) {
	if e.noRecords { // only the log line, and the message counts as recorded
		_ = e.Refuse(seq, claimed, fmt.Sprintf("not verified (%s)", trust))
		return true, true
	}
	line := fmt.Sprintf("refused message %d from %s: not verified (%s)", seq, refusedSender(claimed), trust)
	_, added, nameErr, err := e.recordRefusalNamed(seq, &claimed)
	if err != nil {
		line += fmt.Sprintf("; the refusal could not be recorded: %v", err)
	}
	if nameErr != nil {
		line += fmt.Sprintf("; who it says it is from could not be recorded: %v", nameErr)
	}
	e.log.Print(line)
	return err == nil, added
}

// unknownSender stands in the log line for a message that claims no sender at all.
const unknownSender = "(unknown sender)"

// refusedSender is the address a refused message claims, for the log line: control characters (newline and tab too)
// shown as visible \xNN escapes, so a sender cannot forge a log line. A message that claims nothing is unknownSender.
func refusedSender(claimed string) string {
	if claimed == "" || claimed == "?" {
		return unknownSender
	}
	return oneLine(claimed)
}

// oneLine is s with its control characters (newline and tab too) as visible \xNN escapes.
func oneLine(s string) string {
	return strings.NewReplacer("\n", `\x0a`, "\t", `\x09`).Replace(config.EscapeText(s))
}

// claimedAddress is the address a message claims to come from: the name its sender header gives, else what classify
// resolved, which is empty when nothing was claimed.
func claimedAddress(h sap.SenderHeader, from string) string {
	if h.Name != "" {
		return h.Name
	}
	return from
}

// refusedSeq reports whether serve refused the inbox message with this sequence (it is in the sidecar). The record
// holds whatever accept_unverified is now: mail refused earlier is not delivered afterwards, and a later directory
// update does not make it verified.
func (e *Endpoint) refusedSeq(seq uint64, stream string) bool {
	return e.refusedSnapshot().has(seq, stream)
}

// refusedSnap is the sequences file as read once: a reader that judges many messages reads the file once and asks the
// snapshot for each, instead of opening and parsing it per message. A missing or unreadable file, or none to find, is
// an empty snapshot: nothing is refused.
type refusedSnap struct {
	id   string
	seqs map[uint64]bool
	// floor is the inbox consumer's ack floor as the reader knows it (0: not known, nothing counts as judged). Set by
	// the reader; refusedSnapshot leaves it 0.
	floor uint64
	// floorFn reads the floor when the reader did not have it and a message needs it (a single read, no cost to a
	// read that never asks).
	floorFn func() uint64
	// since is what serve has judged with the list kept (judgedSinceFile); sinceKnown is false when the file is missing
	// or for another stream than the list, and then nothing counts as judged.
	since      judgedSince
	sinceKnown bool
	// damaged is set when a line of the sequences file was unreadable: the readable sequences are still listed (has),
	// but the file proves nothing about mail it does not list, so judgedAndKept is always false.
	damaged bool
	// dropped is the dropped-duplicate file (droppedSeqsFile) as read with the snapshot: its stream identity, its
	// sequences and whether a line of it was unreadable. A message listed in it, or a file that is damaged or belongs to
	// another stream, is not vouched for as kept.
	droppedID      string
	dropped        map[uint64]bool
	droppedDamaged bool
	// refreshFn re-reads the sequences file. judgedAndKept calls it after reading the live floor, so a refusal
	// recorded between the snapshot and the floor read is not missed (one extra file read, only on that path).
	refreshFn func() refusedSnap
}

// judgedAndKept reports whether serve judged the message seq and did not refuse it: the sidecar is valid for this
// inbox stream (a missing or damaged one cannot say), seq is not in it, seq is in a range serve recorded as judged,
// seq is at or below the ack floor, and serve did not drop it as a duplicate (droppedSeqsFile: a copy serve acked
// without showing it is not a message that was kept). A shell shows an unknown-signer message of that kind whose
// signer has since left the directory.
func (s refusedSnap) judgedAndKept(seq uint64, id *string) bool {
	if id == nil || s.damaged || s.id != *id || s.seqs == nil || s.seqs[seq] || !s.sinceKnown || !s.since.covers(seq) || s.droppedHides(seq, *id) {
		return false
	}
	if s.floor == 0 && s.floorFn != nil {
		if seq > s.floorFn() {
			return false
		}
		if s.refreshFn != nil {
			fresh := s.refreshFn()
			return !fresh.damaged && fresh.id == s.id && fresh.seqs != nil && !fresh.seqs[seq] && fresh.sinceKnown && fresh.since.covers(seq) &&
				!fresh.droppedHides(seq, s.id)
		}
		return true
	}
	return seq <= s.floor
}

// droppedHides reports whether the dropped-duplicate file rules out seq for the inbox stream with identity id: it lists
// seq, or it is damaged, missing or for another stream, so it cannot say that seq was not dropped.
func (s refusedSnap) droppedHides(seq uint64, id string) bool {
	return s.droppedDamaged || s.droppedID != id || s.dropped[seq]
}

// refusedSnapshot reads the sequences file once, and the dropped-duplicate file with it.
func (e *Endpoint) refusedSnapshot() refusedSnap {
	dir, err := SpoolDir(e.cfg)
	if err != nil {
		return refusedSnap{}
	}
	id, seqs, _, damaged := readRefusedChecked(filepath.Join(dir, refusedSeqsFile))
	set := make(map[uint64]bool, len(seqs))
	for _, n := range seqs {
		set[n] = true
	}
	snap := refusedSnap{id: id, seqs: set, damaged: damaged}
	did, dseqs, _, ddamaged := readRefusedChecked(filepath.Join(dir, droppedSeqsFile))
	snap.droppedID, snap.droppedDamaged, snap.dropped = did, ddamaged, make(map[uint64]bool, len(dseqs))
	for _, n := range dseqs {
		snap.dropped[n] = true
	}
	if j, ok := readJudgedSince(filepath.Join(dir, judgedSinceFile)); ok && j.id == id {
		snap.since, snap.sinceKnown = j, true
	}
	return snap
}

// readJudgedSince reads the judged-since file. ok is false when it is missing or its first line is damaged. Another
// line that cannot be read vouches for nothing.
func readJudgedSince(path string) (j judgedSince, ok bool) {
	b, err := os.ReadFile(path)
	if err != nil {
		return j, false
	}
	line, rest, _ := strings.Cut(string(b), "\n")
	i := strings.LastIndexByte(line, ' ')
	if i <= 0 {
		return j, false
	}
	n, err := strconv.ParseUint(strings.TrimSpace(line[i+1:]), 10, 64)
	if err != nil {
		return j, false
	}
	j = judgedSince{id: line[:i], from: n, two: rest != ""}
	for k, l := range strings.Split(rest, "\n") {
		f := strings.Fields(l)
		if len(f) < 2 || f[0] != "judged" {
			continue
		}
		a, err := strconv.ParseUint(f[1], 10, 64)
		switch {
		case err != nil:
		case k == 0 && len(f) == 2:
			j.to = a
		case k > 0 && len(f) == 3:
			if to, err := strconv.ParseUint(f[2], 10, 64); err == nil {
				j.older = append(j.older, [2]uint64{a, to})
			}
		}
	}
	return j, true
}

// writeJudgedSince replaces the judged-since file whole. A variable for tests.
var writeJudgedSince = func(path string, j judgedSince) error {
	b := fmt.Sprintf("%s %d\n", j.id, j.from)
	if j.two {
		b += fmt.Sprintf("judged %d\n", j.to)
		for _, r := range j.older {
			b += fmt.Sprintf("judged %d %d\n", r[0], r[1])
		}
	}
	return replaceFile(path, []byte(b))
}

// has reports whether the snapshot lists seq as refused for the inbox stream with this identity.
func (s refusedSnap) has(seq uint64, stream string) bool {
	return s.id == stream && s.seqs[seq]
}

// streamIdentity is the identity of the inbox stream described by info.
func streamIdentity(info *jetstream.StreamInfo) string {
	return info.Config.Name + "@" + info.Created.UTC().Format(time.RFC3339Nano)
}

// bindRefusals ties the count and the sequences to the inbox stream's identity: when the files belong to another
// stream (it was recreated) they are discarded, the count with them. It returns the identity.
func (e *Endpoint) bindRefusals(ctx context.Context) (string, error) {
	if id := e.refusedStream.Load(); id != nil {
		return *id, nil
	}
	st, err := e.js.Stream(ctx, e.ident.InboxStream())
	if err != nil {
		return "", err
	}
	e.bindInfo.Store(st.CachedInfo())
	return e.bindRefusalsTo(streamIdentity(st.CachedInfo()))
}

// bindRefusalsTo is bindRefusals for the stream identity id, already read.
func (e *Endpoint) bindRefusalsTo(id string) (string, error) {
	if e.cfg.StateDir != "" {
		dir, err := SpoolDir(e.cfg)
		if err != nil {
			return "", err
		}
		refusedMu.Lock()
		defer refusedMu.Unlock()
		// The malformed list belongs to a stream identity too: another stream's list, its scanned line with it, is
		// replaced by a header alone, so the new stream is scanned.
		if mp := filepath.Join(dir, malformedSeqsFile); readSeqList(mp).ID != id {
			if _, err := os.Stat(mp); err == nil {
				if err := replaceFile(mp, []byte(refusedSeqsHeader+id+"\n")); err != nil {
					return "", err
				}
			}
		}
		p := filepath.Join(dir, refusedSeqsFile)
		if have, _ := readRefusedSeqs(p); have != id {
			_, seenFile := os.Stat(p)
			if seenFile == nil || RefusedCount(e.cfg) > 0 {
				if err := os.MkdirAll(dir, 0o700); err != nil {
					return "", err
				}
				// The judged-since file for the new list is written FIRST: a crash between the two leaves a missing
				// list (markJudging rebuilds it), never a list that an old judged-since file for the same stream
				// vouches for. The floor is the stream's last sequence at bind (everything stored so far may have
				// been refused with the lost list); with no info, the highest sequence, which vouches for nothing.
				floor := uint64(math.MaxUint64)
				if info := e.bindInfo.Load(); info != nil {
					floor = info.State.LastSeq
				}
				if err := e.writeFloorLocked(filepath.Join(dir, judgedSinceFile), id, floor); err != nil {
					return "", err
				}
				if err := replaceFile(filepath.Join(dir, RefusedFile), []byte("0\n")); err != nil {
					return "", err
				}
				if err := replaceFile(p, []byte(refusedSeqsHeader+id+"\n")); err != nil {
					return "", err
				}
			}
		}
	}
	e.refusedStream.Store(&id)
	return id, nil
}

// markJudging makes the refused-sequences file exist for the stream with identity id, with no refusals in it when there
// are none, and records in judgedSinceFile the ack floor from which that list is reliable. A shell then reads "serve
// judged this stream above the floor, and refused only what is listed" (judgedAndKept); a missing file says nothing
// of who judged. floor reads the inbox consumer's ack floor now, called only when a list is built fresh (or, when that cannot be read,
// the stream's last sequence: higher hides more). A list that was just created or rebuilt gets that floor, as mail acked before may have
// been refused with the lost list; a list that exists for this stream with no judged-since file (an older serve, which
// may have lost and rebuilt it) gets that floor too: hide, do not trust an old list. The dropped-duplicate file
// (droppedSeqsFile) is treated the same way: an older serve wrote none, and the mail it acked may include copies it
// dropped, so a missing one is created empty with the floor raised to the stream's last sequence.
// All three files matching is a no-op.
func (e *Endpoint) markJudging(id string, floor func() uint64) error {
	if e.cfg.StateDir == "" {
		return nil
	}
	dir, err := SpoolDir(e.cfg)
	if err != nil {
		return err
	}
	p := filepath.Join(dir, refusedSeqsFile)
	sp := filepath.Join(dir, judgedSinceFile)
	dp := filepath.Join(dir, droppedSeqsFile)
	// The floor is a network round trip: read it before taking the package lock, and only when a file looks missing or
	// has no judged-since file for this stream (all rechecked under the lock).
	var floorVal uint64
	haveFloor := false
	if _, err := os.Stat(p); err != nil {
		floorVal, haveFloor = floor(), true
	} else if j, ok := readJudgedSince(sp); !ok || j.id != id {
		floorVal, haveFloor = floor(), true
	} else if did, _ := readRefusedSeqs(dp); did != id {
		floorVal, haveFloor = floor(), true
	}
	refusedMu.Lock()
	defer refusedMu.Unlock()
	have, _ := readRefusedSeqs(p)
	_, statErr := os.Stat(p)
	if statErr == nil && have != id {
		return nil // another stream's file: bindRefusals has just replaced it, so this is not reached
	}
	j, sinceOK := readJudgedSince(sp)
	sinceOK = sinceOK && j.id == id
	did, _ := readRefusedSeqs(dp)
	droppedOK := did == id
	if statErr == nil && sinceOK && droppedOK {
		return nil
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if !haveFloor { // a file vanished after the first look: rare, the one case that reads the floor under the lock
		floorVal = floor()
	}
	if sinceOK {
		// Never lower what an earlier start recorded. A list was lost, so nothing judged so far is vouched for either.
		floorVal = max(floorVal, j.from, j.to, e.decidedLocked(id))
	}
	if !droppedOK && statErr == nil {
		// An older serve's acks may be out of order: anything stored may be a copy it acked, so the floor is the last
		// stored sequence, not the ack floor. (No list at all is a first start: nothing was acked by an older serve.)
		floorVal = max(floorVal, e.conservativeFloor(0))
	}
	// Judged-since first, the files it vouches for after: a crash between leaves a missing file, which the next start
	// rebuilds. The "list exists, no judged-since" case is therefore never produced by this path, nor by bindRefusalsTo:
	// it is only a list an older serve wrote, as is a list with no dropped-duplicate file.
	// A list was lost, so any older ranges go. A known <to> stays, at or below from. The file has a second line, with
	// nothing judged, so that startJudged begins at the last delivered sequence: one line would read as v0.6.6's file,
	// and vouch for all mail above from.
	next := judgedSince{id: id, from: floorVal, two: true}
	if sinceOK {
		next.to = j.to
	}
	if err := writeJudgedSince(sp, next); err != nil {
		return err
	}
	if !droppedOK {
		if err := replaceFile(dp, []byte(refusedSeqsHeader+id+"\n")); err != nil {
			return err
		}
	}
	if statErr != nil { // no list: a fresh one, which says nothing of the mail acked before it
		return replaceFile(p, []byte(refusedSeqsHeader+id+"\n"))
	}
	return nil
}

// conservativeFloor is a judged-since floor that needs no network call: the stream's last sequence at bind, or seq when
// that is higher (a message being refused now is stored), and the highest sequence, which vouches for nothing, when the
// stream info is not known.
func (e *Endpoint) conservativeFloor(seq uint64) uint64 {
	info := e.bindInfo.Load()
	if info == nil {
		return math.MaxUint64
	}
	return max(info.State.LastSeq, seq)
}

// RefusedMessageError is the error of a read of a message serve refused because it was not verified.
// Class is the class of the refusal (REQ-017); empty or "not verified" for mail that was not verified.
type RefusedMessageError struct {
	Seq   uint64
	Class string
}

func (e *RefusedMessageError) Error() string {
	if e.Class == "" || e.Class == ClassNotVerified {
		return fmt.Sprintf("mash: message #%d was refused: it was not verified", e.Seq)
	}
	return fmt.Sprintf("mash: message #%d was refused: %s", e.Seq, e.Class)
}

// recordRefusal records the refusal of seq. An error means nothing was counted. The sequence is written first, the
// count after: a count that fails after the sequence was recorded is retried by the redelivery, which finds the
// sequence and does not count it twice.
func (e *Endpoint) recordRefusal(seq uint64) (int, error) {
	n, _, err := e.recordRefusalNew(seq)
	return n, err
}

// refusedFirstSeq is the first sequence the inbox stream still holds.
func (e *Endpoint) refusedFirstSeq(ctx context.Context) (uint64, error) {
	if e.firstSeqFn != nil {
		return e.firstSeqFn(ctx)
	}
	if e.js == nil {
		return 0, errors.New("no stream")
	}
	st, err := e.js.Stream(ctx, e.ident.InboxStream())
	if err != nil {
		return 0, err
	}
	info, err := st.Info(ctx)
	if err != nil {
		return 0, err
	}
	return info.State.FirstSeq, nil
}

// writeRefusedSeqs replaces the sequences file with the stream identity id, the pruned marker (only when pruned is
// above 0) and seqs.
func writeRefusedSeqs(p, id string, pruned int, seqs []uint64) error {
	return writeSeqList(p, seqList{ID: id, Pruned: pruned, Entries: entriesOf(seqs)})
}

// repairRefusedCountLocked raises the count file to pruned plus the number of recorded sequences when it is lower
// (every pruned and every recorded sequence was counted; a kill between the two writes leaves it low) and returns the
// count as it stands. The caller holds refusedMu.
func (e *Endpoint) repairRefusedCountLocked(dir string, pruned int, seqs []uint64) (int, error) {
	cur := RefusedCount(e.cfg)
	have := max(cur, pruned+len(seqs))
	if have > cur {
		if err := replaceFile(filepath.Join(dir, RefusedFile), []byte(strconv.Itoa(have)+"\n")); err != nil {
			return cur, err
		}
	}
	return have, nil
}

// reconcileRefusedCount repairs a count left low by a kill, for the redelivery of a recorded refusal that is
// acknowledged without going through recordRefusalNew. Errors are returned for logging; they never block the ack.
func (e *Endpoint) reconcileRefusedCount(stream string) error {
	dir, err := SpoolDir(e.cfg)
	if err != nil {
		return err
	}
	refusedMu.Lock()
	defer refusedMu.Unlock()
	id, seqs, pruned := readRefusedFile(filepath.Join(dir, refusedSeqsFile))
	if id != stream {
		return nil
	}
	_, err = e.repairRefusedCountLocked(dir, pruned, seqs)
	return err
}

// recordRefusalNew is recordRefusal; added reports whether seq was new (counted now), false when it was already
// recorded and the count is returned as it stands.
func (e *Endpoint) recordRefusalNew(seq uint64) (n int, added bool, err error) {
	n, added, _, err = e.recordRefusalNamed(seq, nil)
	return n, added, err
}

// recordRefusalNamed is recordRefusalNew; with claimed set it also records who a new refusal says it is from, before
// the refusal is listed, so that a hook never sees the one without the other. nameErr is that record's failure, which
// holds nothing up: it costs a name.
func (e *Endpoint) recordRefusalNamed(seq uint64, claimed *string) (n int, added bool, nameErr, err error) {
	if e.cfg.StateDir == "" {
		return 0, false, nil, errors.New("no state directory")
	}
	dir, err := SpoolDir(e.cfg)
	if err != nil {
		return 0, false, nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	id, err := e.bindRefusals(ctx)
	if err != nil {
		return 0, false, nil, err
	}
	refusedMu.Lock()
	defer refusedMu.Unlock()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return 0, false, nil, err
	}
	p := filepath.Join(dir, refusedSeqsFile)
	if _, err := os.Stat(p); err != nil {
		// The list is gone while serve runs (deleted by hand): the file made below is a fresh one, which says nothing of
		// the mail refused and acked before it. Judged-since goes first, with a floor no lower than anything stored so
		// far (no network call), so that mail is not vouched for.
		if err := e.writeFloorLocked(filepath.Join(dir, judgedSinceFile), id, e.conservativeFloor(seq)); err != nil {
			return 0, false, nameErr, err
		}
	}
	fid, seqs, pruned := readRefusedFile(p)
	if fid != id {
		seqs, pruned = nil, 0 // another stream's sequences are not this stream's
	}
	// Every pruned and every recorded sequence was counted, so the count is never below their number. A kill between
	// the sequence write and the count write leaves it below: the redelivery repairs it here, before it returns.
	have, rerr := e.repairRefusedCountLocked(dir, pruned, seqs)
	// A legacy file (written by a mash before the marker) may already have been pruned: its count is above its recorded
	// sequences and it has no marker, so pruned reads 0. Persist the difference as the marker before this call changes
	// the file, so a kill after the append or prune and before the count write leaves pruned+recorded at or above the
	// old count, and the repair above is exact. A file whose marker is current has base == pruned and is not rewritten.
	if fid == id {
		if base := have - len(seqs); base > pruned {
			if err := writeRefusedSeqs(p, id, base, seqs); err != nil {
				return 0, false, nameErr, err
			}
			pruned = base
		}
	}
	if slices.Contains(seqs, seq) {
		return have, false, nil, rerr
	}
	if claimed != nil {
		nameErr = e.writeClaimedSender(dir, id, seq, *claimed)
	}
	if err := e.appendListEntry(ctx, p, seqList{ID: id, Pruned: pruned, Entries: entriesOf(seqs)}, seqEntry{Seq: seq}); err != nil {
		return 0, false, nameErr, err
	}
	n = have + 1
	if err := replaceFile(filepath.Join(dir, RefusedFile), []byte(strconv.Itoa(n)+"\n")); err != nil {
		return 0, false, nameErr, err
	}
	return n, true, nameErr, nil
}

// replaceFile writes data to a temporary file beside path and renames it over path, so a reader never sees half of it.
func replaceFile(path string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	_, werr := tmp.Write(data)
	cerr := tmp.Close()
	if werr == nil {
		werr = cerr
	}
	if werr == nil {
		werr = os.Chmod(name, 0o600)
	}
	if werr == nil {
		werr = os.Rename(name, path)
	}
	if werr != nil {
		_ = os.Remove(name) // the temporary file this call made
	}
	return werr
}

// readRefusedSeqs reads the sequences file: the stream identity of its header line ("" when there is none) and the
// distinct sequences, in file order. A sequence written twice (two processes appending across a handover) is one
// refusal, so every count derived from the list is of distinct sequences.
func readRefusedSeqs(path string) (string, []uint64) {
	id, seqs, _ := readRefusedFile(path)
	return id, seqs
}

// readRefusedFile is readRefusedSeqs with the pruned total of the marker line too (0 when there is none or its number
// is malformed; the last marker wins).
func readRefusedFile(path string) (id string, seqs []uint64, pruned int) {
	id, seqs, pruned, _ = readRefusedChecked(path)
	return id, seqs, pruned
}

// readRefusedChecked is readRefusedFile that also says whether a line of the file was unreadable (damaged).
func readRefusedChecked(path string) (id string, seqs []uint64, pruned int, damaged bool) {
	refusedFileReads.Add(1)
	l := readSeqList(path)
	seen := map[uint64]bool{}
	for _, en := range l.Entries {
		if !seen[en.Seq] {
			seen[en.Seq] = true
			seqs = append(seqs, en.Seq)
		}
	}
	return l.ID, seqs, l.Pruned, l.Damaged
}

// refusedStored is how many of the refused messages the inbox stream, whose sequences run from first to last, may still
// hold.
func (e *Endpoint) refusedStored(first, last uint64, stream string) (stored int) {
	dir, err := SpoolDir(e.cfg)
	if err != nil {
		return 0
	}
	seen := map[uint64]bool{}
	id, seqs := readRefusedSeqs(filepath.Join(dir, refusedSeqsFile))
	if id != stream {
		return 0
	}
	for _, s := range seqs {
		if s >= first && s <= last && !seen[s] {
			seen[s] = true
		}
	}
	return len(seen)
}

// deliveredSeqsFile lists, in the format of refusedSeqsFile, the inbox messages serve delivered although they were not
// verified, because accept_unverified was on for serve. A shell command (mash read, mash inbox) shows them with their
// trust label whatever its own setting says. Mail no serve has judged is judged by the shell's own setting. A missing or
// damaged file means nothing is recorded: the shell uses its own setting for all of it.
const deliveredSeqsFile = "delivered-unverified.seqs"

// deliveredSeq reports whether serve delivered the unverified inbox message with this sequence (it is in the sidecar
// and the sidecar belongs to this inbox stream).
func (e *Endpoint) deliveredSeq(seq uint64, stream string) bool {
	dir, err := SpoolDir(e.cfg)
	if err != nil {
		return false
	}
	id, seqs := readRefusedSeqs(filepath.Join(dir, deliveredSeqsFile))
	return id == stream && slices.Contains(seqs, seq)
}

// shownAtShell reports whether a shell shows an unverified message that its own setting would refuse: yes when serve
// delivered it (the delivered sidecar). The caller has already checked the refused sidecar, which wins.
func (e *Endpoint) shownAtShell(seq uint64) bool {
	id := e.inboxID.Load()
	return id != nil && e.deliveredSeq(seq, *id)
}

// recordDelivered records that serve delivers the unverified message seq, before it is queued or acknowledged. An error
// means nothing is recorded (the shell then falls back to its own setting).
func (e *Endpoint) recordDelivered(seq uint64) error { return e.recordSeq(deliveredSeqsFile, seq) }

// droppedSeqsFile lists, in the format of refusedSeqsFile, the inbox messages serve acknowledged as duplicates without
// showing them: a signed copy of mail already shown, stored at another sequence (a replay). The ack floor passes them,
// and they are not in the refused list, so without this record a shell would take them for mail serve kept
// (judgedAndKept) once their signer is gone. A missing, damaged or other-stream file vouches for nothing.
const droppedSeqsFile = "dropped-duplicate.seqs"

// recordDropped records that serve acknowledges the duplicate copy seq without showing it, before it acknowledges it.
// An error means nothing is recorded and the copy must not be acknowledged.
func (e *Endpoint) recordDropped(seq uint64) error { return e.recordSeq(droppedSeqsFile, seq) }

// recordSeq appends seq to the sequence list file name of this inbox stream (delivered or dropped), pruning sequences
// the stream no longer holds past twice refusedSeqsKeep.
func (e *Endpoint) recordSeq(name string, seq uint64) error {
	if e.cfg.StateDir == "" {
		return errors.New("no state directory")
	}
	dir, err := SpoolDir(e.cfg)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	id, err := e.bindRefusals(ctx)
	if err != nil {
		return err
	}
	refusedMu.Lock()
	defer refusedMu.Unlock()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	p := filepath.Join(dir, name)
	fid, seqs := readRefusedSeqs(p)
	if fid != id {
		seqs = nil // another stream's sequences are not this stream's
		if name == droppedSeqsFile {
			// The file is gone while serve runs (deleted by hand) or is another stream's: the fresh one says nothing of the
			// copies acked before it. Judged-since goes first, no lower than it is, so those are not vouched for.
			if err := e.writeFloorLocked(filepath.Join(dir, judgedSinceFile), id, e.conservativeFloor(seq)); err != nil {
				return err
			}
		}
		if err := writeRefusedSeqs(p, id, 0, nil); err != nil {
			return err
		}
	}
	if slices.Contains(seqs, seq) {
		return nil
	}
	if len(seqs) >= 2*refusedSeqsKeep {
		// Only sequences the stream no longer holds are dropped.
		if first, err := e.refusedFirstSeq(ctx); err == nil {
			kept := make([]uint64, 0, len(seqs)+1)
			for _, s := range seqs {
				if s >= first {
					kept = append(kept, s)
				}
			}
			if len(kept) < len(seqs) {
				return writeRefusedSeqs(p, id, 0, append(kept, seq))
			}
		}
	}
	return appendSeqLine(p, entryLine(seqEntry{Seq: seq}))
}

// openSeqList opens a sequence list to append to it; a var so a test can make it fail.
var openSeqList = func(p string) (*os.File, error) { return os.OpenFile(p, os.O_APPEND|os.O_RDWR, 0o600) }

// writeSeqLine writes to a sequence list; a var so a test can make the write break off.
var writeSeqLine = func(f *os.File, b []byte) (int, error) { return f.Write(b) }

// brokenMark ends a line that was left without its newline, so that it is not read as a number later.
const brokenMark = "!"

// seqLockWait is how long appendSeqLine waits for the list's lock. A variable so tests can lower it.
var seqLockWait = time.Second

// flockSeqList locks a sequence list; a var so a test can be a file system without locks.
var flockSeqList = syscall.Flock

// lockSeqList takes an exclusive flock on the open list f, which closing f releases. An error: another serve has it
// longer than seqLockWait. A file system without locks gives none, and no error.
func lockSeqList(f *os.File) error {
	for end := time.Now().Add(seqLockWait); ; time.Sleep(5 * time.Millisecond) {
		err := flockSeqList(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		switch {
		case err == nil, errors.Is(err, errors.ErrUnsupported), err == syscall.ENOLCK, err == syscall.EINVAL:
			return nil
		case err != syscall.EWOULDBLOCK && err != syscall.EINTR:
			return fmt.Errorf("lock %s: %w", f.Name(), err)
		case !time.Now().Before(end):
			return fmt.Errorf("lock %s: another process is writing to it: %w", f.Name(), err)
		}
	}
}

// sameSeqList is an error when p is no longer the open file f.
func sameSeqList(f *os.File, p string) error {
	open, err := f.Stat()
	if err != nil {
		return err
	}
	now, err := os.Stat(p)
	if err != nil {
		return err
	}
	if !os.SameFile(open, now) {
		return fmt.Errorf("%s was replaced while it was opened", p)
	}
	return nil
}

// appendSeqLine appends line, which ends in a newline, to the sequence list p, under the file's lock: two serves can
// write to it at a handover. A line that a write left without its newline (a full disk, a kill) is ended first, marked
// as broken, so that its number does not join the next one. It is not cut off, and the file is not written anew: an
// older mash writes without the lock, and what it added would be lost. The caller holds refusedMu.
func appendSeqLine(p, line string) (err error) {
	f, err := openSeqList(p)
	if err != nil {
		return err
	}
	defer func() {
		if cerr := f.Close(); err == nil {
			err = cerr
		}
	}()
	if err := lockSeqList(f); err != nil { // before the read
		return err
	}
	// The list may have been replaced during the wait: a line added to the old file would be lost.
	if err := sameSeqList(f, p); err != nil {
		return err
	}
	old, err := io.ReadAll(f)
	if err != nil {
		return err
	}
	if len(old) > 0 && old[len(old)-1] != '\n' {
		if bytes.IndexByte(old, '\n') < 0 && bytes.HasPrefix(old, []byte(refusedSeqsHeader)) {
			line = "\n" + line // the header alone
		} else {
			line = brokenMark + "\n" + line
		}
	}
	n, err := writeSeqLine(f, []byte(line))
	if err == nil && n < len(line) {
		err = io.ErrShortWrite
	}
	return err
}

// deliveredEarlier reports whether serve recorded this unverified message as delivered, under accept_unverified, before:
// a redelivery (its ack was lost, or serve restarted with the setting off) keeps that verdict and is not refused now,
// the way a recorded refusal stays refused.
func (e *Endpoint) deliveredEarlier(seq uint64) bool {
	if e.cfg.StateDir == "" || e.noRecords {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	id, err := e.bindRefusals(ctx)
	return err == nil && e.deliveredSeq(seq, id)
}

// recordDeliveredBatch records the unverified messages serve is about to show or spool under accept_unverified, so a
// shell shows them with their label whatever its own setting. It runs after the lease check, the no-channel hold and
// the duplicate check: a message the worker naks unseen or holds unacknowledged is never recorded. A failure to record is logged and leaves the shell on its own setting.
func (e *Endpoint) recordDeliveredBatch(batch []delivery.Pending) {
	if !e.cfg.AcceptUnverified {
		return
	}
	for _, p := range batch {
		if p.Mail.Trust == sap.TrustVerified {
			continue
		}
		if err := e.recordDelivered(p.Mail.Seq); err != nil {
			e.log.Printf("#%d: delivery of unverified mail not recorded: %v", p.Mail.Seq, err)
		}
	}
}
