package cliframe

import (
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/bogworks/mash/internal/cellwidth"
)

// Error is a command failure that carries what the user sees and the process exit code. Code is 1 for a failure and 2
// for a usage error.
type Error struct {
	Msg  string // what went wrong, without a leading "error:"
	Hint string // an optional next step
	Code int    // 1 failure, 2 usage
	Wrap bool   // the text rendering wraps a long message at WrapWidth columns (WrapAt when set); the JSON message stays one line
	// WrapAt is the width of a wrapped line for this error; 0 means WrapWidth.
	WrapAt int
	// Text, when set, is what the text rendering prints after "error: " in place of Msg: the short headline, and a path
	// or name that would not fit on its own line below it, indented. The JSON message stays Msg.
	Text string
	// Whole, when set, is a path on a line of its own in Text (indented two spaces) that is never folded. A relative
	// path with spaces does not look like a path to Fold. More than one such path is one per line.
	Whole string
}

// WithText returns a copy of e whose text rendering is text (lines after the first start with spaces).
func (e *Error) WithText(text string) *Error {
	c := *e
	c.Text = text
	return &c
}

// WithPathText is WithText for a text that holds path on a line of its own: that line is never folded, nor is the
// line of a path given to an earlier call.
func (e *Error) WithPathText(text, path string) *Error {
	c := e.WithText(text)
	c.Whole = strings.TrimPrefix(c.Whole+"\n"+path, "\n")
	return c
}

// foldText folds text line by line, leaving each line that holds a path of whole alone.
func foldText(text, whole string) string {
	lines := strings.Split(text, "\n")
	for i, l := range lines {
		path, indented := strings.CutPrefix(l, foldIndent)
		if whole == "" || !indented || !slices.Contains(strings.Split(whole, "\n"), path) {
			lines[i] = Fold(l)
		}
	}
	return strings.Join(lines, "\n")
}

// Error returns the message.
func (e *Error) Error() string { return e.Msg }

// Failf returns a failure (exit code 1).
func Failf(format string, a ...any) *Error {
	return &Error{Msg: fmt.Sprintf(format, a...), Code: 1}
}

// Usagef returns a usage error (exit code 2).
func Usagef(format string, a ...any) *Error {
	return &Error{Msg: fmt.Sprintf(format, a...), Code: 2}
}

// WithHint returns a copy of e with the hint set.
func (e *Error) WithHint(h string) *Error {
	c := *e
	c.Hint = h
	return &c
}

// WrapWidth is the width of a wrapped error line, and WrapIndent the continuation: it sits under the text after "error: ".
const (
	WrapWidth  = 80
	WrapIndent = "       "
)

// WithWrap returns a copy of e that the text rendering wraps at WrapWidth columns.
func (e *Error) WithWrap() *Error {
	c := *e
	c.Wrap = true
	return &c
}

// WithWrapAt returns a copy of e that the text rendering wraps at n columns instead of WrapWidth.
func (e *Error) WithWrapAt(n int) *Error {
	c := *e
	c.Wrap = true
	c.WrapAt = n
	return &c
}

// wrapError lays out "error: MSG" in lines of at most width terminal cells (WrapWidth when width is 0), a continuation indented by WrapIndent. A line
// breaks at a space, after a semicolon when one lies within the width, else at the last space that fits; a word too
// long for a line keeps one to itself.
func wrapError(msg string, width int) string {
	if width <= 0 {
		width = WrapWidth
	}
	line := "error: " + msg
	var out []string
	for cellwidth.String(line) > width {
		r := []rune(line)
		cut, semi := -1, -1
		fit, cells := 0, cellwidth.Rune(r[0]) // r[:fit] is within the width
		for i := 1; i < len(r) && cells <= width; i++ {
			fit = i
			cells += cellwidth.Rune(r[i])
			if r[i] == ' ' && r[i-1] != ' ' {
				cut = i
				if r[i-1] == ';' {
					semi = i
				}
			}
		}
		if semi >= 0 {
			cut = semi
		}
		if cut < 0 { // no space within the width: break at the first one after it
			for i := fit; i < len(r); i++ {
				if r[i] == ' ' {
					cut = i
					break
				}
			}
			if cut < 0 {
				break
			}
		}
		out = append(out, string(r[:cut]))
		line = WrapIndent + strings.TrimLeft(string(r[cut:]), " ")
	}
	return strings.Join(append(out, line), "\n")
}

// Report writes err to the user and returns the process exit code. A nil err writes nothing and returns 0. An *Error
// (found with errors.As) keeps its code when that is 1 or 2, otherwise the code is 1; any other error is a failure with
// code 1 and its text as the message.
//
// In text mode stderr gets "error: MSG" and, when there is a hint, "hint: HINT"; stdout gets nothing. In JSON mode stdout
// gets the object {"error":"MSG","hint":"HINT"} with the hint left out when empty, indented when stdout is a terminal and one
// compact line otherwise (WriteJSON); stderr gets nothing.
func Report(stdout, stderr io.Writer, err error, jsonOut bool) int {
	return report(stdout, stderr, err, jsonOut, false)
}

// ReportFold is Report for a tool whose every line passes no more than 80 columns (standing order 18): the text of an
// error that is not already wrapped is folded by Fold, and the JSON is the same.
func ReportFold(stdout, stderr io.Writer, err error, jsonOut bool) int {
	return report(stdout, stderr, err, jsonOut, true)
}

func report(stdout, stderr io.Writer, err error, jsonOut, fold bool) int {
	if err == nil {
		return 0
	}
	msg, hint, code, wrap, width := err.Error(), "", 1, false, 0
	text, whole := "", ""
	var e *Error
	if errors.As(err, &e) && e != nil {
		wrap, width = e.Wrap, e.WrapAt
		msg, hint, text, whole = e.Msg, e.Hint, e.Text, e.Whole
		if e.Code == 2 {
			code = 2
		}
	}
	msg = strings.TrimPrefix(msg, "error: ")
	if jsonOut {
		out := struct {
			Error string `json:"error"`
			Hint  string `json:"hint,omitempty"`
		}{msg, hint}
		_ = WriteJSON(stdout, out) // indented at a terminal, one compact line otherwise
		return code
	}
	switch {
	case wrap:
		fmt.Fprintf(stderr, "%s\n", wrapError(msg, width))
	case fold && text != "":
		fmt.Fprintf(stderr, "%s\n", foldText("error: "+strings.TrimPrefix(text, "error: "), whole))
	case fold:
		fmt.Fprintf(stderr, "%s\n", Fold("error: "+msg))
	default:
		fmt.Fprintf(stderr, "error: %s\n", msg)
	}
	if hint != "" {
		line := "hint: " + hint
		if fold && ProseHint(hint) { // prose folds; a command to paste stays on one line
			line = Fold(line)
		}
		fmt.Fprintf(stderr, "%s\n", line)
	}
	return code
}

// ProseHint reports whether hint is prose, which may be folded: it has a "; " outside every shell-quoted word. A command
// to paste can hold one only inside such a word, as in --config-dir '/a; b'. A quote opens a word at the start, after a
// space or "=", or after an escaped quote, so the apostrophe of "mashctl's" opens none.
func ProseHint(hint string) bool {
	quoted := false
	for i := 0; i < len(hint); i++ {
		switch {
		case quoted:
			quoted = hint[i] != '\''
		case hint[i] == '\'':
			quoted = i == 0 || hint[i-1] == ' ' || hint[i-1] == '=' || strings.HasSuffix(hint[:i], `\'`)
		case strings.HasPrefix(hint[i:], "; "):
			return true
		}
	}
	return false
}
