package endpoint

import (
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/bogworks/mash/internal/config"
	"github.com/bogworks/mash/internal/sap"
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

// recordClaimedSender adds the refusal of seq, on the stream with identity id, to the senders file.
func (e *Endpoint) recordClaimedSender(id string, seq uint64, claimed string) error {
	dir, err := SpoolDir(e.cfg)
	if err != nil {
		return err
	}
	refusedMu.Lock()
	defer refusedMu.Unlock()
	p := filepath.Join(dir, refusedSendersFile)
	have, entries := readRefusedSenders(p)
	if have != id {
		entries = nil
	}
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
// inbox stream has told nothing.
func UntoldRefusals(cfg config.Config, now time.Time) (r NewRefusals, ok bool) {
	dir, err := SpoolDir(cfg)
	if err != nil {
		return r, false
	}
	toldID, told, at := readRefusedTold(filepath.Join(dir, refusedToldFile))
	// A time ahead of the clock is a clock that was set back: it does not silence the notice.
	if since := now.Sub(at); !at.IsZero() && since >= 0 && since < RefusalNoticeEvery {
		return r, false
	}
	id, seqs := readRefusedSeqs(filepath.Join(dir, refusedSeqsFile))
	if id == "" {
		return r, false
	}
	if toldID != id {
		told = 0
	}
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
