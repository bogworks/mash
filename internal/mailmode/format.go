package mailmode

import (
	"fmt"
	"strconv"
	"strings"
	"unicode"
)

// Width is the most columns any line may take.
const Width = 80

const (
	senderCols = 18 // a longer sender is cut in the middle with …
	trustCols  = 14 // the longest label, unknown-signer; a label is never cut
	kindCols   = 9  // question and its urgent mark
	timeCols   = 11 // 12-09 11:00
	minNumCols = 3
)

// cols is how many terminal columns r takes.
func cols(r rune) int {
	switch {
	case r == 0:
		return 0
	case unicode.Is(unicode.Mn, r) || unicode.Is(unicode.Me, r) || r == 0x200B || r == 0x200D:
		return 0
	case r >= 0x1100 && r <= 0x115F, r >= 0x2E80 && r <= 0xA4CF, r >= 0xAC00 && r <= 0xD7A3,
		r >= 0xF900 && r <= 0xFAFF, r >= 0xFE30 && r <= 0xFE6F, r >= 0xFF00 && r <= 0xFF60,
		r >= 0xFFE0 && r <= 0xFFE6, r >= 0x1F300 && r <= 0x1F64F, r >= 0x1F680 && r <= 0x1F6FF, r >= 0x1F900 && r <= 0x1F9FF,
		r >= 0x1FA70 && r <= 0x1FAFF, r >= 0x2600 && r <= 0x27BF, r >= 0x20000 && r <= 0x3FFFD:
		return 2
	}
	return 1
}

// width is how many terminal columns s takes.
func width(s string) int {
	n := 0
	for _, r := range s {
		n += cols(r)
	}
	return n
}

// head is the longest start of s that fits in n columns.
func head(s string, n int) string {
	w := 0
	for i, r := range s {
		if w += cols(r); w > n {
			return s[:i]
		}
	}
	return s
}

// tail is the longest end of s that fits in n columns.
func tail(s string, n int) string {
	rs := []rune(s)
	w := 0
	for i := len(rs) - 1; i >= 0; i-- {
		if w += cols(rs[i]); w > n {
			return string(rs[i+1:])
		}
	}
	return s
}

// cut shortens s to n columns, ending it with … when it is cut.
func cut(s string, n int) string {
	if width(s) <= n {
		return s
	}
	if n < 1 {
		return ""
	}
	return head(s, n-1) + "…"
}

// cutMiddle shortens s to n columns with … in the middle.
func cutMiddle(s string, n int) string {
	if width(s) <= n {
		return s
	}
	if n < 1 {
		return ""
	}
	front := n / 2
	return head(s, front) + "…" + tail(s, n-1-width(head(s, front)))
}

func pad(s string, n int) string {
	if w := width(s); w < n {
		return s + strings.Repeat(" ", n-w)
	}
	return s
}

// oneLine turns every run of white space into a single space.
func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }

// numCols is the width of the number column for the headers shown.
func numCols(hs []Header) int {
	n := minNumCols
	for _, h := range hs {
		n = max(n, len(strconv.Itoa(h.Number)))
	}
	return n
}

// HeaderLine is one header line: > for the current message, N when it is
// undelivered, or arrived this run and not yet displayed, mash's number, the sender, the trust label,
// the kind (with ! when urgent), the time and the start of the message. The
// line never passes Width columns; only the sender and the start are cut.
func HeaderLine(h Header, current bool, numW int) string {
	mark, flag := " ", " "
	if current {
		mark = ">"
	}
	if h.New {
		flag = "N"
	}
	k := h.Kind
	if h.Urgent {
		k += "!"
	}
	when := ""
	if !h.At.IsZero() {
		when = h.At.UTC().Format("01-02 15:04")
	}
	prefix := fmt.Sprintf("%s%s %*d %s %s %s %s ", mark, flag, numW, h.Number,
		pad(cutMiddle(h.From, senderCols), senderCols), pad(h.Trust, trustCols), pad(k, kindCols), pad(when, timeCols))
	return strings.TrimRight(prefix+cut(oneLine(h.Preview), max(0, Width-width(prefix))), " ")
}

// HeaderLines is the header lines of hs, the message cur marked.
func HeaderLines(hs []Header, cur int) []string {
	w := numCols(hs)
	out := make([]string, len(hs))
	for i, h := range hs {
		out[i] = HeaderLine(h, h.Number == cur, w)
	}
	return out
}

// bodyCols is the room for a body line after its "> ".
const bodyCols = Width - 2

// FormatMessage is a message in full: the labelled lines, then the body quoted
// with "> ", as mash shows it. A body line that would pass Width is carried on
// the next line, quoted again.
func FormatMessage(m Message) []string {
	kind := m.Kind
	if m.Urgent {
		kind += ", urgent"
	}
	sent := ""
	if !m.At.IsZero() {
		sent = m.At.UTC().Format("2006-01-02 15:04") + " UTC"
	}
	out := []string{"Message " + strconv.Itoa(m.Number)}
	label := func(name, v string) {
		out = append(out, cut(fmt.Sprintf("%-9s %s", name+":", oneLine(v)), Width))
	}
	label("From", m.From)
	label("Sent", sent)
	label("Kind", kind)
	label("Trust", m.Trust)
	if m.ReplyTo > 0 {
		label("Reply-to", strconv.Itoa(m.ReplyTo))
	}
	if m.Relay != "" {
		label("Relayed", m.Relay)
	}
	for _, l := range strings.Split(strings.TrimRight(m.Body, "\n"), "\n") {
		for _, p := range wrapCols(expandTabs(l), bodyCols) {
			out = append(out, "> "+p)
		}
	}
	return out
}

// expandTabs turns each tab into spaces up to the next multiple of 4 columns.
func expandTabs(s string) string {
	if !strings.Contains(s, "\t") {
		return s
	}
	var b strings.Builder
	w := 0
	for _, r := range s {
		if r == '\t' {
			n := 4 - w%4
			b.WriteString(strings.Repeat(" ", n))
			w += n
			continue
		}
		b.WriteRune(r)
		w += cols(r)
	}
	return b.String()
}

// wrapCols splits s into pieces of at most n columns (at least one piece).
func wrapCols(s string, n int) []string {
	var out []string
	for width(s) > n {
		p := head(s, n)
		if p == "" { // a character wider than n: cannot happen for n >= 2
			break
		}
		out = append(out, p)
		s = s[len(p):]
	}
	return append(out, s)
}

// Wrap breaks text into lines of at most Width columns, at spaces; a word longer
// than that is split. A line break in text stays one.
func Wrap(text string) []string {
	var out []string
	for _, l := range strings.Split(text, "\n") {
		if l == "" {
			out = append(out, "")
			continue
		}
		out = append(out, wrapWords(l)...)
	}
	return out
}

// wrapWords breaks text into lines of at most Width columns at spaces; a word
// longer than that is split.
func wrapWords(text string) []string {
	var out []string
	line := ""
	flush := func() {
		if line != "" {
			out = append(out, line)
			line = ""
		}
	}
	for _, w := range strings.Fields(text) {
		for width(w) > Width {
			flush()
			p := head(w, Width)
			out = append(out, p)
			w = w[len(p):]
		}
		switch {
		case line == "":
			line = w
		case width(line)+1+width(w) <= Width:
			line += " " + w
		default:
			flush()
			line = w
		}
	}
	flush()
	return out
}
