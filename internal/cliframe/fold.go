package cliframe

import (
	"strings"

	"github.com/bogworks/mash/internal/cellwidth"
)

// FoldWidth is the widest line a person is shown (standing order 18).
const FoldWidth = 80

// foldIndent is how far a continuation line, and a path moved to a line of its own, is indented.
const foldIndent = "  "

// Fold lays out text, which may hold several lines, so that no line passes FoldWidth columns. A line that fits is
// left as it is. A longer line breaks at spaces, after a semicolon when the line is already well filled, and every
// continuation is indented two spaces. A path (a word that starts with / or ~/ or ./) that does not fit where it
// stands goes whole on a line of its own; the colon or comma that followed it is dropped on purpose, since the path stands alone: the sentence before it is the
// short headline, and the words after it start a new line. Nothing is cut, and a path wider than a line is not broken.
func Fold(text string) string { return FoldAt(text, FoldWidth, foldIndent) }

// FoldAt is Fold with the width and the continuation indent given: a row of a table folds its detail at the width
// that is left of its columns.
func FoldAt(text string, width int, indent string) string {
	lines := strings.Split(text, "\n")
	var out []string
	for _, l := range lines {
		out = append(out, foldLine(l, width, indent)...)
	}
	return strings.Join(out, "\n")
}

func isPathWord(w string) bool {
	w = strings.TrimLeft(w, "\"'`")
	if len(w) < 2 {
		return false
	}
	if w[0] == '~' || w[0] == '.' { // a path in the home folder, or one relative to here
		return w[1] == '/'
	}
	return w[0] == '/'
}

func foldLine(line string, width int, indent string) []string {
	if cellwidth.String(line) <= width {
		return []string{line}
	}
	lead := line[:len(line)-len(strings.TrimLeft(line, " "))]
	if lead != "" && isPathWord(strings.TrimLeft(line, " ")) {
		return []string{line} // an indented line that is a path, spaces and all, is one value: never broken
	}
	cont := lead
	if len(cont) < len(indent) {
		cont = indent
	}
	words := codeSpans(strings.Fields(line))
	var out []string
	cur := lead
	has := false // cur holds a word
	flush := func() {
		if has {
			out = append(out, cur)
		}
		cur, has = cont, false
	}
	for _, w := range words {
		if isPathWord(w) {
			joined := cur
			if has {
				joined += " "
			}
			joined += w
			if cellwidth.String(joined) <= width {
				cur, has = joined, true
				continue
			}
			flush()
			out = append(out, cont+strings.TrimRight(w, ":,"))
			continue
		}
		next := cur
		if has {
			next += " "
		}
		next += w
		if has && cellwidth.String(next) > width {
			flush()
			next = cont + w
		}
		cur, has = next, true
		if strings.HasSuffix(w, ";") && cellwidth.String(cur) >= width*6/10 {
			flush()
		}
	}
	flush()
	return out
}

// codeSpans joins the words of a `command in backticks` into one word, so a fold never splits a command a person may
// paste.
func codeSpans(words []string) []string {
	var out []string
	for i := 0; i < len(words); i++ {
		w := words[i]
		if strings.Count(w, "`")%2 == 1 {
			// join up to the word that closes the span; a lone backtick with no closing one joins nothing
			for j := i + 1; j < len(words); j++ {
				if strings.Contains(words[j], "`") {
					w += " " + strings.Join(words[i+1:j+1], " ")
					i = j
					break
				}
			}
		}
		out = append(out, w)
	}
	return out
}
