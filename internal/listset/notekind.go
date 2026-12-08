package listset

import "strings"

// IsDuplicate reports whether the note is about a statement made twice: the second is ignored.
func (n Note) IsDuplicate() bool { return strings.HasSuffix(n.Reason, reasonStatedTwice) }

// IsDenyWins reports whether the note is about an allow exception dropped because a deny exception names the same pair.
func (n Note) IsDenyWins() bool { return n.Reason == reasonDenyWins }
