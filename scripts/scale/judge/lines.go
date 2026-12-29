package judge

import (
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/bogworks/mash/scripts/scale/record"
)

// The screen is 80 columns wide and the status takes the first ones.
const (
	lineWidth   = 80
	statusWidth = 9
	textWidth   = lineWidth - statusWidth
)

func line(status record.Status, text string) string {
	return fmt.Sprintf("%-*s", statusWidth, status) + fit(text, textWidth)
}

// plain keeps what the ledger holds from moving the cursor or starting a new line.
func plain(s string) string {
	return strings.Map(func(c rune) rune {
		if !unicode.IsPrint(c) {
			return ' '
		}
		return c
	}, s)
}

// columns counts two for every rune that a terminal might draw wide: a line may come out short, never long.
func columns(c rune) int {
	if c < 0x300 {
		return 1
	}
	return 2
}

func width(s string) (n int) {
	for _, c := range s {
		n += columns(c)
	}
	return n
}

// fit cuts text at a word to the room there is.
func fit(text string, room int) string {
	text = plain(text)
	if width(text) <= room {
		return text
	}
	n, end := 0, 0
	for i, c := range text {
		if n += columns(c); n > room-len("...") {
			end = i
			break
		}
	}
	cut := text[:end]
	if i := strings.LastIndexByte(cut, ' '); i > 0 && text[end] != ' ' {
		cut = cut[:i]
	}
	return strings.TrimRight(cut, " ,;:") + "..."
}

// mailLine counts the mail faults by kind and names the mails of the first kind, as many as fit.
func mailLine(arrived, accepted int, f *faults) string {
	var counts []string
	var first []faultyMail
	for k, list := range f.of {
		if len(list) == 0 {
			continue
		}
		if counts == nil {
			first = list
		}
		counts = append(counts, fmt.Sprintf("%d %s", len(list), faultNames[k]))
	}
	head := fmt.Sprintf("mail: %d of %d arrived; ", arrived, accepted)
	if counts == nil { // nothing wrong with any mail: the caller has nothing to name
		return head
	}
	rest := ""
	for _, c := range counts[1:] {
		rest += "; " + c
	}
	// The mails of one endpoint go together, its address said once.
	var to []string
	for _, m := range first {
		if !slices.Contains(to, m.to) {
			to = append(to, m.to)
		}
	}
	var items []string
	for _, ep := range to {
		name := ep + " "
		for _, m := range first {
			if m.to == ep {
				items = append(items, name+number(m.mark))
				name = ""
			}
		}
	}
	for n := len(items); n > 0; n-- {
		list := strings.Join(items[:n], ", ")
		if n < len(items) {
			list += fmt.Sprintf(" and %d more", len(items)-n)
		}
		if s := plain(head + counts[0] + ": " + list + rest); width(s) <= textWidth {
			return s
		}
	}
	return head + strings.Join(counts, ", ") + ": see the record"
}

// clock is the length of an outage, as m:ss.
func clock(d time.Duration) string {
	s := int(d.Round(time.Second).Seconds())
	return fmt.Sprintf("%d:%02d", s/60, s%60)
}

func secs(d time.Duration) string { return fmt.Sprintf("%d s", int(d.Round(time.Second).Seconds())) }
