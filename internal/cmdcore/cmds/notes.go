package cmds

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/bogworks/mash/internal/cliframe"
	"github.com/bogworks/mash/internal/cmdcore/render"
)

// The fixed words of a Note.
const (
	NoteRefused   = "refused"
	NoteWaiting   = "waiting"
	NoteInboxFull = "inbox_full"
	NoteLost      = "lost"
)

// Note is one thing status says beside its line (ADR 0319): a fixed word and numbers. The numbers of another word are
// absent.
type Note struct {
	Note          string `json:"note"`
	Count         int    `json:"count,omitempty"`          // refused (of the last 7 days), waiting
	NotVerified   int    `json:"not_verified,omitempty"`   // refused: the sender could not be verified
	Malformed     int    `json:"malformed,omitempty"`      // refused: the rest
	NewestSeconds *int64 `json:"newest_seconds,omitempty"` // refused: the age of the newest
	OldestSeconds *int64 `json:"oldest_seconds,omitempty"` // waiting: the age of the oldest, when it can be read
	Percent       int    `json:"percent,omitempty"`        // inbox_full
	AtLeast       uint64 `json:"at_least,omitempty"`       // lost
	// New is, of a lost note, the part that is not yet told for 7 days: what the usual answer says.
	New uint64 `json:"-"`
	// ByClass is the classes of a refused note, for the printed line.
	ByClass map[string]int `json:"-"`
}

// words is the note as a line says it, without its label.
func (n Note) words() string {
	age := func(s int64) string { return render.Age(time.Duration(s) * time.Second) }
	switch n.Note {
	case NoteRefused:
		cs := RefusedCounts{Total: n.Count, ByClass: n.ByClass}.sortedClasses()
		parts := make([]string, len(cs))
		for i, c := range cs {
			parts[i] = c.class
			if len(cs) > 1 {
				parts[i] = strconv.Itoa(c.n) + " " + c.class
			}
		}
		t := messages(n.Count) + ": " + strings.Join(parts, ", ")
		if n.NewestSeconds != nil {
			t += ", newest " + age(*n.NewestSeconds) + " ago"
		}
		return t
	case NoteWaiting:
		t := messages(n.Count)
		if n.OldestSeconds != nil {
			t += ", the oldest for " + age(*n.OldestSeconds)
		}
		return t
	case NoteInboxFull:
		return strconv.Itoa(n.Percent) + "% full; the oldest mail is removed at 100%"
	}
	return lostWords(n.AtLeast, "")
}

// lostWords says that n messages were removed unread, since being when.
func lostWords(n uint64, since string) string {
	if n == 1 {
		return "at least 1 message was removed unread" + since + ": the inbox was full or it was too old"
	}
	return "at least " + strconv.FormatUint(n, 10) + " messages were removed unread" + since + ": the inbox was full or they were too old"
}

// usualNotes is the notes of the usual answer: of lost mail only what is not yet told.
func usualNotes(all []Note) (out []Note) {
	for _, n := range all {
		if n.Note == NoteLost {
			if n.New == 0 {
				continue
			}
			n.AtLeast = n.New
		}
		out = append(out, n)
	}
	return out
}

func messages(n int) string {
	if n == 1 {
		return "1 message"
	}
	return strconv.Itoa(n) + " messages"
}

// label is the word a printed line starts with.
func (n Note) label() string {
	if n.Note == NoteInboxFull {
		return "inbox"
	}
	return n.Note
}

// foldNote is prefix and text on lines under 80 columns, every further line indented under the text. The command in
// "(mash inbox)" is not split.
func foldNote(prefix, text string) string {
	text = strings.ReplaceAll(text, "mash inbox", "mash_inbox") // one word for the fold, of the same width
	text = cliframe.FoldAt(text, cliframe.FoldWidth-1-len(prefix), "")
	text = strings.ReplaceAll(text, "mash_inbox", "mash inbox")
	return prefix + strings.ReplaceAll(text, "\n", "\n"+strings.Repeat(" ", len(prefix)))
}

// noteLines is the lines under status's one line.
func noteLines(notes []Note) string {
	var b strings.Builder
	for _, n := range notes {
		text := n.words()
		if n.Note == NoteRefused || n.Note == NoteWaiting {
			text += " (mash inbox)"
		}
		b.WriteString("\n" + foldNote("  "+n.label()+": ", text))
	}
	return b.String()
}

// detailNoteLines is the same for --detail, whose own refused lines count all the inbox holds.
func detailNoteLines(notes []Note, refused int) string {
	var b strings.Builder
	line := func(label, text string) { b.WriteString("\n" + foldNote(fmt.Sprintf("%-16s", label+":"), text)) }
	if refused > 0 {
		line("note", "forged mail is dropped and is not in the refused count")
	}
	for _, n := range notes {
		switch n.Note {
		case NoteRefused:
		case NoteLost:
			line(n.label(), lostWords(n.AtLeast, " since the inbox was made"))
		default:
			line(n.label(), n.words())
		}
	}
	return b.String()
}
