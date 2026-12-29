package main

import (
	"encoding/json"
	"regexp"
	"strconv"
	"strings"
)

// message is one whole message as the session saw it.
type message struct {
	Number      int
	From        string
	Trust       string
	Kind        string
	Body        string
	Redelivered bool
}

// mark is the first line of the body: how a send of this program names its mail.
func (m message) mark() string {
	first, _, _ := strings.Cut(m.Body, "\n")
	return first
}

var (
	fullHead   = regexp.MustCompile(`^--- #(\d+) from (.+) \[([a-z-]+)\] at \S+$`)
	digestLine = regexp.MustCompile(`^#(\d+)\tfrom `)
)

// quoted takes the run of "> " lines at the start of lines and returns their text.
func quoted(lines []string) string {
	var body []string
	for _, l := range lines {
		t, ok := strings.CutPrefix(l, "> ")
		if !ok {
			break
		}
		body = append(body, t)
	}
	return strings.Join(body, "\n")
}

// parseHook reads what `mash hook` printed: the messages shown whole, and the numbers of those only listed in a
// digest. A digest line carries a preview of the text and is not an arrival.
func parseHook(stdout []byte) (shown []message, listed []int) {
	var out struct {
		H struct {
			Context string `json:"additionalContext"`
		} `json:"hookSpecificOutput"`
	}
	if json.Unmarshal(stdout, &out) != nil {
		return nil, nil
	}
	lines := strings.Split(out.H.Context, "\n")
	for i := 0; i < len(lines); i++ {
		if d := digestLine.FindStringSubmatch(lines[i]); d != nil {
			n, _ := strconv.Atoi(d[1])
			listed = append(listed, n)
			continue
		}
		h := fullHead.FindStringSubmatch(lines[i])
		if h == nil {
			continue
		}
		m := message{From: h[2], Trust: h[3]}
		m.Number, _ = strconv.Atoi(h[1])
		for i++; i < len(lines) && !strings.HasPrefix(lines[i], "> "); i++ {
			if k, ok := strings.CutPrefix(lines[i], "kind: "); ok {
				m.Kind = k
			}
			if strings.HasPrefix(lines[i], "note: ") && strings.Contains(lines[i], "re-delivered") {
				m.Redelivered = true
			}
		}
		if i == len(lines) {
			break // a head with no body shown is not an arrival
		}
		m.Body = quoted(lines[i:])
		i += strings.Count(m.Body, "\n")
		shown = append(shown, m)
	}
	return shown, listed
}

// parseRead reads the text of the read tool's result: labelled lines, a blank line and the quoted body.
func parseRead(text string) (message, bool) {
	head, body, ok := strings.Cut(text, "\n\n")
	if !ok || !strings.HasPrefix(body, "> ") {
		return message{}, false
	}
	var m message
	for _, l := range strings.Split(head, "\n") {
		label, v, _ := strings.Cut(l, ":")
		v = strings.TrimSpace(v)
		switch label {
		case "number":
			m.Number, _ = strconv.Atoi(v)
		case "from":
			m.From = v
		case "trust":
			m.Trust = v
		case "kind":
			m.Kind = v
		}
	}
	m.Body = quoted(strings.Split(body, "\n"))
	return m, m.Number > 0 && m.From != ""
}
