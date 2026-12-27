package cmds

import (
	"fmt"
	"strconv"
	"strings"
	"time"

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
	if n.AtLeast == 1 {
		return "at least 1 unread message was removed to make room"
	}
	return "at least " + strconv.FormatUint(n.AtLeast, 10) + " unread messages were removed to make room"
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

// noteLines is the lines under status's one line. The server keeps no time for dropped mail, so a line about it could
// not be left out once it is old: it is shown with --detail only.
func noteLines(notes []Note) string {
	var b strings.Builder
	for _, n := range notes {
		if n.Note == NoteLost {
			continue
		}
		b.WriteString("\n  " + n.label() + ": " + n.words())
		if n.Note == NoteRefused || n.Note == NoteWaiting {
			b.WriteString(" (mash inbox)")
		}
	}
	return b.String()
}

// detailNoteLines is the same for --detail, whose own refused lines count all the inbox holds.
func detailNoteLines(notes []Note, refused int) string {
	var b strings.Builder
	line := func(label, text string) { fmt.Fprintf(&b, "\n%-16s%s", label+":", text) }
	if refused > 0 {
		line("note", "forged mail is dropped and is not in the refused count")
	}
	for _, n := range notes {
		switch n.Note {
		case NoteRefused:
		case NoteLost:
			line(n.label(), n.words()+"; when is not known")
		default:
			line(n.label(), n.words())
		}
	}
	return b.String()
}
