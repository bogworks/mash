package listset

import "fmt"

// NoteLevel is how much a note matters.
type NoteLevel string

// The note levels. A note is never a refusal.
const (
	LevelWarning NoteLevel = "warning"
	LevelInfo    NoteLevel = "info"
)

// Note is something a group file says that changes nothing, or that another statement overrides. LowerWithNotes returns
// them; none stops the file from lowering.
type Note struct {
	Level NoteLevel
	// Entry names the file entry the note is about, as a problem would, for example "exception 2 (...)".
	Entry string
	// Reason is one plain sentence.
	Reason string
	// Detail marks a note shown only on request (--detail).
	Detail bool
}

// Summary is the one-line verdict of a valid file: "valid: 0 errors, 0 warnings, 2 notes".
func Summary(errors, warnings, notes int) string {
	return fmt.Sprintf("valid: %d errors, %d warnings, %d notes", errors, warnings, notes)
}

// The reason texts of the notes.
const (
	reasonStatedTwice  = "stated twice; the second is ignored"
	reasonDefaultAllow = "is open by default; this allow states the default and changes nothing"
	reasonDenyWins     = "deny wins: the same pair is also denied, so this allow is dropped"
	reasonDenyNothing  = "nothing is open between this pair, so this deny changes nothing"
	reasonRuleDenied   = "a deny rule already denies this pair, so this deny changes nothing"
)

func noGroupEndpointNote(entry, group string) Note {
	return Note{LevelInfo, entry, fmt.Sprintf("group %s has no endpoint yet; the rule takes effect when one is created", group), false}
}
