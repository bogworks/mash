package endpoint

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/bogworks/mash/internal/config"
	"github.com/bogworks/mash/internal/sap"
	"github.com/bogworks/mash/internal/spool"
)

// Who refused mail says it is from, and which refusals the session has been told of (ADR 0319). Both are files of
// their own beside the refused lists, which an older mash ignores. Neither is needed to deliver mail: a missing or
// damaged one costs names, or a notice said again, and nothing else.

const (
	// refusedSendersFile is the stream header line and then "<seq> <name>" per refusal, oldest first; the name is "-"
	// when the message claims none that has the form of an address.
	refusedSendersFile = "refused-senders"
	// refusedToldFile is one line "<stream id> <highest sequence named> <unix time of the notice>".
	refusedToldFile = "refused-told"

	refusedSendersMax   = 256
	refusedSendersBytes = 16 << 10
)

// RefusalNoticeEvery is the least time between two notices of refused mail.
const RefusalNoticeEvery = 10 * time.Minute

// ClaimedSender is the address claimed names, as it is shown: "" unless it has the form of an address. Nothing proves
// that the message is from there.
func ClaimedSender(claimed string) string {
	d := sap.Display(claimed)
	if _, err := sap.ParseAddress(d); err != nil {
		return ""
	}
	return config.Clean(d)
}

// readSmall reads at most 64 KiB of a state file: both files are far smaller, so more is damage.
func readSmall(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, 64<<10))
	if err != nil {
		return ""
	}
	return string(b)
}

type claimedEntry struct {
	seq  uint64
	name string // "" when none is shown
}

// readRefusedSenders reads the senders file: the stream it belongs to and its readable entries.
func readRefusedSenders(path string) (id string, out []claimedEntry) {
	head, rest, _ := strings.Cut(readSmall(path), "\n")
	id, ok := strings.CutPrefix(head, refusedSeqsHeader)
	if !ok {
		return "", nil
	}
	for line := range strings.SplitSeq(rest, "\n") {
		n, name, ok := strings.Cut(line, " ")
		seq, err := strconv.ParseUint(n, 10, 64)
		if ok && err == nil {
			out = append(out, claimedEntry{seq, ClaimedSender(name)})
		}
	}
	return id, out
}

// writeClaimedSender adds the refusal of seq, on the stream with identity id, to the senders file of the state
// directory dir. The caller holds refusedMu.
func (e *Endpoint) writeClaimedSender(dir, id string, seq uint64, claimed string) error {
	p := filepath.Join(dir, refusedSendersFile)
	have, entries := readRefusedSenders(p)
	if have != id {
		entries = nil
	}
	// a record tried again (the list could not be written) does not hold two
	entries = slices.DeleteFunc(entries, func(en claimedEntry) bool { return en.seq == seq })
	entries = append(entries, claimedEntry{seq, ClaimedSender(claimed)})
	lines := make([]string, len(entries))
	size := len(refusedSeqsHeader) + len(id) + 1
	for i, en := range entries {
		name := en.name
		if name == "" {
			name = "-"
		}
		lines[i] = strconv.FormatUint(en.seq, 10) + " " + name + "\n"
		size += len(lines[i])
	}
	for len(lines) > 0 && (len(lines) > refusedSendersMax || size > refusedSendersBytes) {
		size -= len(lines[0])
		lines = lines[1:]
	}
	return replaceFile(p, []byte(refusedSeqsHeader+id+"\n"+strings.Join(lines, "")))
}

// ClaimedCount is a name refused mail claims and how many of the messages claim it.
type ClaimedCount struct {
	Name string
	N    int
}

// NewRefusals is the mail refused as not verified that the session has not been told of.
type NewRefusals struct {
	Count int
	// Names is who the messages say they are from, the most claimed first. Complete is false when the senders file no
	// longer holds every one of them: the numbers are then too low to show.
	Names    []ClaimedCount
	Complete bool

	stream string
	high   uint64
}

// UntoldRefusals reads what there is to tell, from the files alone (no server). ok is false when there is nothing new,
// or a notice was given less than RefusalNoticeEvery before now. A told file that is missing, damaged or of another
// inbox stream has told nothing. With neither that file nor the senders file, the list is an older mash's alone, whose
// ages the files do not say: nothing is told until serve has marked the old ones (markOldRefusalsTold).
func UntoldRefusals(cfg config.Config, now time.Time) (r NewRefusals, ok bool) {
	dir, err := SpoolDir(cfg)
	if err != nil {
		return r, false
	}
	unverified := readSeqList(filepath.Join(dir, refusedSeqsFile))
	id := unverified.ID
	if id == "" {
		return r, false
	}
	if !exists(filepath.Join(dir, refusedToldFile)) && !exists(filepath.Join(dir, refusedSendersFile)) {
		return r, false
	}
	toldID, told, at := readRefusedTold(filepath.Join(dir, refusedToldFile))
	if toldID != id { // another stream's record has told nothing of this one, and holds nothing back
		told, at = 0, time.Time{}
	}
	// A time ahead of the clock is a clock that was set back: it does not silence the notice.
	if since := now.Sub(at); !at.IsZero() && since >= 0 && since < RefusalNoticeEvery {
		return r, false
	}
	// A sequence on both lists is malformed, and the notice is of mail not verified.
	_, seqs := mergeRefusedLists(id, readSeqList(filepath.Join(dir, malformedSeqsFile)), unverified)
	fresh := map[uint64]bool{}
	for _, s := range seqs {
		if s > told {
			fresh[s] = true
			r.high = max(r.high, s)
		}
	}
	if len(fresh) == 0 {
		return r, false
	}
	r.Count, r.stream = len(fresh), id
	sid, entries := readRefusedSenders(filepath.Join(dir, refusedSendersFile))
	n := map[string]int{}
	covered := map[uint64]bool{}
	for _, en := range entries {
		if sid == id && fresh[en.seq] && !covered[en.seq] {
			covered[en.seq] = true
			if en.name != "" {
				n[en.name]++
			}
		}
	}
	r.Complete = len(covered) == len(fresh)
	for name, c := range n {
		r.Names = append(r.Names, ClaimedCount{name, c})
	}
	slices.SortFunc(r.Names, func(a, b ClaimedCount) int {
		if a.N != b.N {
			return b.N - a.N
		}
		return strings.Compare(a.Name, b.Name)
	})
	return r, true
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// markOldRefusalsTold is serve's part at its start: when there is no record of what was told of this inbox (a first
// start, an upgrade, a damaged file, a new inbox), the refusals stored before RecentRefused are taken as told, without
// a word. status does not count them either. With nothing listed yet, all mail stored before RecentRefused is taken so:
// a lost list is rebuilt by redeliveries, which come later. The record is written also then, so that the hook is not
// held back by a senders file that could not be written. When the server cannot be read nothing is written.
func (e *Endpoint) markOldRefusalsTold(ctx context.Context) {
	dir, err := SpoolDir(e.cfg)
	bound, info := e.refusedStream.Load(), e.bindInfo.Load()
	if err != nil || e.cfg.StateDir == "" || e.noRecords || bound == nil || info == nil || streamIdentity(info) != *bound {
		return
	}
	id := *bound
	toldPath := filepath.Join(dir, refusedToldFile)
	if told, _, _ := readRefusedTold(toldPath); told == id {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, lostTimeout)
	defer cancel()
	high, err := e.oldRefusedHigh(ctx, dir, info)
	if err != nil {
		return
	}
	// The hook reads and writes the record under the spool lock: what it recorded meanwhile stays.
	unlock, err := spool.Spool{Dir: dir}.LockContext(ctx)
	if err != nil {
		e.log.Printf("mash: recording old refused mail as told: %v", err)
		return
	}
	defer unlock()
	if told, _, _ := readRefusedTold(toldPath); told == id {
		return
	}
	line := id + " " + strconv.FormatUint(high, 10) + " 0\n"
	if err := replaceFile(toldPath, []byte(line)); err != nil {
		e.log.Printf("mash: recording old refused mail as told: %v", err)
	}
}

// oldRefusedHigh is the sequence up to which refusals of the inbox described by info are taken as told: the last one
// listed, or with none listed the last one stored, before RecentRefused. It is never below FirstSeq-1: a refusal that
// has expired out of the stream is taken as told.
func (e *Endpoint) oldRefusedHigh(ctx context.Context, dir string, info *jetstream.StreamInfo) (uint64, error) {
	id, since := streamIdentity(info), LostClock().Add(-RecentRefused)
	unverified := readSeqList(filepath.Join(dir, refusedSeqsFile))
	held := map[uint64]string{}
	expired := max(info.State.FirstSeq, 1) - 1
	if unverified.ID == id && len(unverified.Entries) > 0 {
		_, seqs := mergeRefusedLists(id, readSeqList(filepath.Join(dir, malformedSeqsFile)), unverified)
		for _, seq := range seqs {
			if seq >= info.State.FirstSeq {
				held[seq] = ClassNotVerified
			}
		}
	} else {
		// The stream's own times answer the usual cases without reading a message.
		switch st := info.State; {
		case st.Msgs == 0 || st.LastTime.Before(since):
			return st.LastSeq, nil
		case !st.FirstTime.Before(since):
			return expired, nil
		default:
			for seq := st.FirstSeq; seq <= st.LastSeq; seq++ {
				held[seq] = ClassNotVerified
			}
		}
	}
	if len(held) == 0 {
		return expired, nil
	}
	s, err := e.js.Stream(ctx, e.ident.InboxStream())
	if err != nil {
		return 0, err
	}
	recent, _, err := recentSeqs(ctx, e.storedTime(s), held, since)
	if err != nil {
		return 0, err
	}
	high := expired
	for seq := range held {
		if len(recent) == 0 || seq < recent[0] {
			high = max(high, seq)
		}
	}
	return high, nil
}

// MarkRefusalsTold records that r was said at now, so that a later run, or a restart, does not say it again.
func MarkRefusalsTold(cfg config.Config, r NewRefusals, now time.Time) error {
	dir, err := SpoolDir(cfg)
	if err != nil {
		return err
	}
	line := r.stream + " " + strconv.FormatUint(r.high, 10) + " " + strconv.FormatInt(now.Unix(), 10) + "\n"
	return replaceFile(filepath.Join(dir, refusedToldFile), []byte(line))
}

func readRefusedTold(path string) (id string, high uint64, at time.Time) {
	line, _, _ := strings.Cut(readSmall(path), "\n")
	f := strings.Fields(line)
	if len(f) != 3 {
		return "", 0, time.Time{}
	}
	high, err1 := strconv.ParseUint(f[1], 10, 64)
	unix, err2 := strconv.ParseInt(f[2], 10, 64)
	if err1 != nil || err2 != nil {
		return "", 0, time.Time{}
	}
	return f[0], high, time.Unix(unix, 0)
}
