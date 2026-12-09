// Package policycheck is `mashctl policy check`: it reads one policy file and reports, with positions, what is wrong
// with it and what it will do, using only the file. It adds the positions and the file-level rules (required fields,
// strict JSON, one owner) around the engine in internal/listset, which decides what a rule or an exception means.
package policycheck

import (
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"unicode"

	"github.com/bogworks/mash/internal/listset"
	"github.com/bogworks/mash/internal/sap"
)

// Severities of a diagnostic.
const (
	Error   = "error"
	Warning = "warning"
	Info    = "info"
)

// Options is what Check knows besides the file's text.
type Options struct {
	// File is the name as given on the command line; it starts each diagnostic.
	File string
	// Owner is the owner mashctl is configured for; "" when none is, which skips the owner comparison.
	Owner string
}

// Diag is one thing Check found.
type Diag struct {
	File     string `json:"file"`
	Line     int    `json:"line"`
	Col      int    `json:"col"`
	Severity string `json:"severity"`
	// Entry names what the diagnostic is about: "rule ops -> dev", "exception A -> B", "owner" or "file".
	Entry string `json:"entry"`
	Text  string `json:"text"`
	// Context says more about this diagnostic, on an indented line under the headline.
	Context string `json:"context,omitempty"`
	// Note is the entry's own note from the file, shown on a context line.
	Note string `json:"note,omitempty"`
	// Hint is a line that can be typed as shown.
	Hint string `json:"hint,omitempty"`

	off int
}

// Headline is the one line `FILE:LINE:COL: SEVERITY: entry: text`. An exception is shown by its pair, with its effect
// in front when it has one ("allow A -> B"), to leave the text room under 80 columns; Entry (JSON) keeps its full form.
func (d Diag) Headline() string {
	return fmt.Sprintf("%s:%d:%d: %s: %s: %s", d.File, d.Line, d.Col, d.Severity, d.shortEntry(), d.Text)
}

func (d Diag) shortEntry() string {
	e, ok := strings.CutPrefix(d.Entry, "exception ")
	if !ok {
		return d.Entry
	}
	for _, eff := range []string{"allow", "deny"} {
		if pair, ok := strings.CutSuffix(e, " ("+eff+")"); ok {
			return eff + " " + pair
		}
	}
	return e
}

// Result is everything Check found.
type Result struct {
	File     string
	Diags    []Diag
	Errors   int
	Warnings int
	// Decoded is true when the file was a JSON object; Owner, Rules and Exceptions then describe it.
	Decoded    bool
	Owner      string
	Rules      int
	Exceptions int
}

// Valid reports whether the file has no error. Warnings never change it.
func (r Result) Valid() bool { return r.Errors == 0 }

// Summary is the last line: `FILE: valid, 0 errors, 3 warnings; not compared with the servers` or
// `FILE: invalid, 3 errors, 0 warnings`.
func (r Result) Summary() string {
	counts := plural(r.Errors, "error") + ", " + plural(r.Warnings, "warning")
	if r.Valid() {
		return r.File + ": valid, " + counts + "; not compared with the servers"
	}
	return r.File + ": invalid, " + counts
}

func plural(n int, noun string) string {
	if n == 1 {
		return "1 " + noun
	}
	return fmt.Sprintf("%d %ss", n, noun)
}

// NoteWidth is the width a context line is wrapped under.
const NoteWidth = 78

// Lines is the text for a person: each diagnostic's headline, its note on indented context lines and its hint. Info
// diagnostics are left out unless detail is set.
func (r Result) Lines(detail bool) []string {
	var out []string
	for _, d := range r.Diags {
		if d.Severity == Info && !detail {
			continue
		}
		out = append(out, d.Headline())
		if d.Context != "" {
			out = append(out, "  "+d.Context)
		}
		if d.Note != "" {
			out = append(out, noteLines(d.Note)...)
		}
		if d.Hint != "" {
			out = append(out, "hint: "+d.Hint)
		}
	}
	return out
}

// noteLines is `  note: "..."`, wrapped at NoteWidth columns with a continuation indent.
func noteLines(note string) []string {
	const first, more = "  note: ", "        "
	var out []string
	line := first
	for _, w := range strings.Fields(strconv.Quote(note)) {
		switch {
		case line == first || line == more:
			line += w
		case len([]rune(line))+1+len([]rune(w)) > NoteWidth:
			out = append(out, line)
			line = more + w
		default:
			line += " " + w
		}
	}
	return append(out, line)
}

type pend struct {
	off             int
	text, hint, ctx string // ctx is a context line under the headline
}

type checker struct {
	src   []byte
	file  string
	diags []Diag

	g       listset.GroupFile
	root    *node
	owner   *node // the owner value, for a message about the file's owner
	ownerOK bool  // g.Owner is one plain name, so a cross-owner test means something

	ruleOff, excOff     []int
	ruleNote, excNote   []string
	ruleLabel, excLabel []string
	ruleBad, excBad     []bool
	// ruleCov and excCov say, per entry, which fields the file-level checks already reported ("*" is all of them), so
	// the engine's problem about the same field is not reported twice; its problems about other fields still are.
	ruleCov, excCov []map[string]bool

	endpointList []string        // the stand-in endpoints, set by lower
	standIn      map[string]bool // the ones that are placeholders for a group with no sender
	comp         *listset.Compiled
}

// Check reads src, the text of a policy file, and reports every problem that stands alone, each with the position of
// the entry. A file that is not JSON gets one parse error.
func Check(src []byte, opt Options) Result {
	r, _ := Lowered(src, opt)
	return r
}

// Lowered is Check and, for a file without errors, what the engine compiled it to (see Lowering). The Result is the
// one Check gives; the Lowering is nil when the file has an error.
func Lowered(src []byte, opt Options) (Result, *Lowering) {
	c := &checker{src: src, file: opt.File}
	if sp := validate(src); sp != nil {
		c.add(sp.off, Error, "file", sp.msg, "", "")
		return c.result(), nil
	}
	c.root = parseTree(src)
	if c.root.kind != 'o' {
		c.add(c.root.off, Error, "file", `the file is not a JSON object: it holds "schema", "owner", "rules" and "exceptions"`, "", "")
		return c.result(), nil
	}
	c.top()
	c.lower()
	if opt.Owner != "" && c.ownerOK && c.g.Owner != opt.Owner {
		c.add(c.owner.off, Error, "owner", fmt.Sprintf("owner %q is not the configured owner %q; the file is refused", c.g.Owner, opt.Owner), "", "")
	}
	r := c.result()
	r.Decoded = true
	r.Owner, r.Rules, r.Exceptions = c.g.Owner, len(c.g.Rules), len(c.g.Exceptions)
	if !r.Valid() || c.comp == nil {
		return r, nil
	}
	return r, c.lowering()
}

// EntryPos is where one rule or exception of a policy file starts, and its note.
type EntryPos struct {
	Line int    `json:"line"` // 1-based
	Col  int    `json:"col"`  // 1-based, in characters
	Note string `json:"note,omitempty"`
}

// positions are the position and note of each entry the checker has read.
func (c *checker) positions() (rules, exceptions []EntryPos) {
	at := func(offs []int, notes []string) []EntryPos {
		out := make([]EntryPos, len(offs))
		for i, off := range offs {
			out[i].Line, out[i].Col = lineCol(c.src, off)
			if i < len(notes) {
				out[i].Note = notes[i]
			}
		}
		return out
	}
	return at(c.ruleOff, c.ruleNote), at(c.excOff, c.excNote)
}

func (c *checker) add(off int, sev, entry, text, note, hint string) {
	line, col := lineCol(c.src, off)
	c.diags = append(c.diags, Diag{File: c.file, Line: line, Col: col, Severity: sev, Entry: entry, Text: text, Note: note, Hint: hint, off: off})
}

func (c *checker) result() Result {
	sort.SliceStable(c.diags, func(i, j int) bool { return c.diags[i].off < c.diags[j].off })
	r := Result{File: c.file, Diags: c.diags}
	for _, d := range c.diags {
		switch d.Severity {
		case Error:
			r.Errors++
		case Warning:
			r.Warnings++
		}
	}
	return r
}

var (
	topFields  = []string{"schema", "owner", "rules", "exceptions"}
	ruleFields = []string{"verbs", "from", "to", "effect", "note"}
	excFields  = []string{"from", "to", "effect", "note"}
)

// unknown is the text for a key that is not a field. A key that differs from a field by case or one letter names it.
func unknown(key string, fields []string, noVerbs bool) string {
	if f := nearField(key, fields); f != "" {
		if key != f && strings.EqualFold(key, f) {
			return fmt.Sprintf("key %q is not a field: write %q", key, f)
		}
		return fmt.Sprintf("unknown field %q; use %q", key, f)
	}
	if noVerbs && key == "verbs" {
		return `unknown field "verbs"; an exception covers mail and prompt only`
	}
	return fmt.Sprintf("unknown field %q", key)
}

// nearField is the field a mistyped key was probably meant as: the same name in another case, or one letter off.
func nearField(key string, fields []string) string {
	for _, f := range fields {
		if (key != f && strings.EqualFold(key, f)) || oneEdit(strings.ToLower(key), f) {
			return f
		}
	}
	return ""
}

// oneEdit reports whether a and b differ by one inserted, dropped or changed letter, or by two adjacent letters swapped.
func oneEdit(a, b string) bool {
	x, y := []rune(a), []rune(b)
	if len(x) > len(y) {
		x, y = y, x
	}
	if len(y)-len(x) > 1 || a == b {
		return false
	}
	i := 0
	for i < len(x) && x[i] == y[i] {
		i++
	}
	if len(x) == len(y) {
		if i+1 < len(x) && x[i] == y[i+1] && x[i+1] == y[i] && string(x[i+2:]) == string(y[i+2:]) {
			return true
		}
		return string(x[i+1:]) == string(y[i+1:])
	}
	return string(x[i:]) == string(y[i+1:])
}

// top reads the file's own keys and its entries.
func (c *checker) top() {
	seen := map[string]bool{}
	present := map[string]bool{}
	var rules, excs *node
	for _, m := range c.root.members {
		if seen[m.key] {
			c.add(m.keyOff, Error, "file", fmt.Sprintf("key %q is repeated", m.key), "", "")
			continue
		}
		seen[m.key] = true
		if !contains(topFields, m.key) {
			c.add(m.keyOff, Error, "file", unknown(m.key, topFields, false), "", "")
			continue
		}
		if m.val.kind == 'z' {
			c.add(m.val.off, Error, "file", nullText(m.key), "", "")
			present[m.key] = true // said once; not also missing
			continue
		}
		switch m.key {
		case "schema", "owner":
			present[m.key] = true // said once; not also missing
			if m.val.kind != 's' {
				c.add(m.val.off, Error, "file", fmt.Sprintf("%q must be a string", m.key), "", "")
				continue
			}
			if m.key == "schema" {
				c.g.Schema = m.val.str
				if m.val.str != listset.GroupsSchema {
					c.add(m.val.off, Error, "file", fmt.Sprintf("schema is %q; it must be exactly %q", m.val.str, listset.GroupsSchema), "", "")
				}
			} else {
				c.g.Owner, c.owner = m.val.str, m.val
				_, err := sap.NewAddress(m.val.str, "g", "n")
				c.ownerOK = err == nil
			}
		case "rules", "exceptions":
			present[m.key] = true
			if m.val.kind != 'a' {
				c.add(m.val.off, Error, "file", fmt.Sprintf("%q must be an array; an empty one is []", m.key), "", "")
				continue
			}
			if m.key == "rules" {
				rules = m.val
			} else {
				excs = m.val
			}
		}
	}
	for _, name := range []string{"schema", "owner", "rules", "exceptions"} {
		if !present[name] {
			c.add(c.root.off, Error, "file", fmt.Sprintf("missing required field %q", name), "", "")
		}
	}
	if rules != nil {
		for i, el := range rules.elems {
			c.rule(i, el)
		}
	}
	if excs != nil {
		for i, el := range excs.elems {
			c.exception(i, el)
		}
	}
}

func nullText(key string) string {
	return fmt.Sprintf("%q is null: null is refused; give a value or leave the key out", key)
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// keyProblem is something wrong with a key of an entry; it is reported once the entry can be named.
type keyProblem struct {
	off  int
	text string
}

// fields reads the keys of one entry object against the names it may hold. A key that is not a field, repeated or null is
// a keyProblem (at the key, or at the null) and the entry is bad; the rest are returned for the caller to type.
func fields(n *node, names []string, isExc bool) (vals map[string]*node, probs []keyProblem, bad bool, cov map[string]bool) {
	vals = map[string]*node{}
	cov = map[string]bool{}
	exact := map[string]bool{}
	for _, m := range n.members {
		exact[m.key] = true
	}
	for _, m := range n.members {
		switch {
		case vals[m.key] != nil:
			probs = append(probs, keyProblem{m.keyOff, fmt.Sprintf("key %q is repeated", m.key)})
		case !contains(names, m.key):
			probs = append(probs, keyProblem{m.keyOff, unknown(m.key, names, isExc)})
			if f := nearField(m.key, names); f != "" && !exact[f] {
				cov[f] = true // the typo stands for this field (written only as the typo), so the engine finding it missing is the same mistake
			}
		case m.val.kind == 'z':
			probs = append(probs, keyProblem{m.val.off, nullText(m.key)})
			cov[m.key] = true
			vals[m.key] = &node{kind: 'x'}
		default:
			vals[m.key] = m.val
			continue
		}
		bad = true
	}
	return vals, probs, bad, cov
}

// clean makes a string from the file safe to show on one line.
func clean(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsPrint(r) {
			return r
		}
		return '?'
	}, s)
}

func (c *checker) rule(i int, n *node) {
	c.ruleOff = append(c.ruleOff, n.off)
	label := fmt.Sprintf("rule %d", i+1)
	if n.kind != 'o' {
		c.add(n.off, Error, label, "a rule is an object: { \"verbs\": [...], \"from\": ..., \"to\": ... }", "", "")
		c.g.Rules = append(c.g.Rules, listset.FileRule{})
		c.ruleNote, c.ruleLabel, c.ruleBad = append(c.ruleNote, ""), append(c.ruleLabel, label), append(c.ruleBad, true)
		c.ruleCov = append(c.ruleCov, map[string]bool{"*": true})
		return
	}
	// Read the strings first so every message of the entry can name it.
	vals, probs, bad, cov := fields(n, ruleFields, false)
	var r listset.FileRule
	var late []pend
	get := func(key string) string {
		v := vals[key]
		switch {
		case v == nil || v.kind == 'x':
			return ""
		case v.kind != 's':
			late = append(late, pend{v.off, fmt.Sprintf("%q must be a string", key), "", ""})
			bad = true
			cov[key] = true
			return ""
		}
		return v.str
	}
	r.From, r.To, r.Note = get("from"), get("to"), get("note")
	r.Effect = listset.RuleEffect(get("effect"))
	if v := vals["verbs"]; v != nil && v.kind != 'x' {
		if v.kind != 'a' {
			late = append(late, pend{v.off, `"verbs" must be an array of verbs, such as ["mail", "prompt"]`, "", ""})
			bad = true
			cov["verbs"] = true
		}
		skipped := false
		for _, e := range v.elems {
			if e.kind != 's' {
				late = append(late, pend{e.off, `"verbs" holds only verb names, such as "mail"`, "", ""})
				bad = true
				skipped = true
				continue
			}
			if slices.Contains(r.Verbs, listset.Verb(e.str)) {
				late = append(late, pend{e.off, fmt.Sprintf("verb %q is listed twice; name each verb once", e.str), "", ""})
				bad = true
				continue // not appended again, so the engine reports an unknown verb once
			}
			r.Verbs = append(r.Verbs, listset.Verb(e.str))
		}
		if skipped && len(r.Verbs) == 0 {
			cov["verbs"] = true // the engine's "no verbs" is the same mistake
		}
	}
	if r.From != "" && r.To != "" {
		label = fmt.Sprintf("rule %s -> %s", clean(r.From), clean(r.To))
	}
	for _, side := range []struct {
		key, val string
	}{{"from", r.From}, {"to", r.To}} {
		if first, _, dotted := strings.Cut(side.val, "."); dotted && c.ownerOK {
			v := vals[side.key]
			if first != c.g.Owner {
				late = append(late, pend{n.off, "cross-owner: unsupported", "", "remove this rule; rules across owners are not in this release"})
				bad = true
				cov[side.key] = true
			} else {
				late = append(late, pend{v.off, fmt.Sprintf("%q must name a group", side.key), "",
					`for one endpoint, add an exception to "exceptions"`})
				bad = true
				cov[side.key] = true
			}
		}
	}
	for _, p := range probs {
		c.add(p.off, Error, label, p.text, r.Note, "")
	}
	for _, p := range late {
		c.add(p.off, Error, label, p.text, r.Note, p.hint)
		c.diags[len(c.diags)-1].Context = p.ctx
	}
	c.g.Rules = append(c.g.Rules, r)
	c.ruleNote, c.ruleLabel, c.ruleBad = append(c.ruleNote, r.Note), append(c.ruleLabel, label), append(c.ruleBad, bad)
	c.ruleCov = append(c.ruleCov, cov)
}

func (c *checker) exception(i int, n *node) {
	c.excOff = append(c.excOff, n.off)
	label := fmt.Sprintf("exception %d", i+1)
	if n.kind != 'o' {
		c.add(n.off, Error, label, "an exception is an object: { \"from\": ..., \"to\": ..., \"effect\": ... }", "", "")
		c.g.Exceptions = append(c.g.Exceptions, listset.FileException{})
		c.excNote, c.excLabel, c.excBad = append(c.excNote, ""), append(c.excLabel, label), append(c.excBad, true)
		c.excCov = append(c.excCov, map[string]bool{"*": true})
		return
	}
	vals, probs, bad, cov := fields(n, excFields, true)
	var e listset.FileException
	var late []pend
	get := func(key string) string {
		v := vals[key]
		switch {
		case v == nil || v.kind == 'x':
			return ""
		case v.kind != 's':
			late = append(late, pend{v.off, fmt.Sprintf("%q must be a string", key), "", ""})
			bad = true
			cov[key] = true
			return ""
		}
		return v.str
	}
	e.From, e.To, e.Note = get("from"), get("to"), get("note")
	e.Effect = listset.ExceptionEffect(get("effect"))
	if e.From != "" && e.To != "" {
		label = fmt.Sprintf("exception %s -> %s", clean(e.From), clean(e.To))
	}
	if c.ownerOK {
		crossed := false
		for _, side := range []struct{ key, addr string }{{"from", e.From}, {"to", e.To}} {
			if parts := strings.Split(side.addr, "."); len(parts) == 3 && parts[0] != c.g.Owner {
				if !crossed {
					late = append(late, pend{n.off, "cross-owner: unsupported", "", "remove this exception; rules across owners are not in this release"})
				}
				crossed = true
				bad = true
				// Covers only the engine's owner-mismatch problem ("<side>: owner ..."); a parse error for a malformed
				// address on this side is a different mistake and is still the engine's to report.
				cov[side.key+" owner"] = true
			}
		}
	}
	for _, p := range probs {
		c.add(p.off, Error, label, p.text, e.Note, "")
	}
	for _, p := range late {
		c.add(p.off, Error, label, p.text, e.Note, p.hint)
		c.diags[len(c.diags)-1].Context = p.ctx
	}
	c.g.Exceptions = append(c.g.Exceptions, e)
	c.excNote, c.excLabel, c.excBad = append(c.excNote, e.Note), append(c.excLabel, label), append(c.excBad, bad)
	c.excCov = append(c.excCov, cov)
}
