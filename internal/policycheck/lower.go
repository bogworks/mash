package policycheck

import (
	"errors"
	"strconv"
	"strings"

	"github.com/bogworks/mash/internal/listset"
	"github.com/bogworks/mash/internal/sap"
)

// endpoints is a stand-in set of endpoints for a file read alone. The file names no endpoints, but the engine reports an
// exception only for an endpoint it knows, and says a group is empty when it has none. Each exception sender, and one
// placeholder for each group the file names that has no sender, stand in; they live only in this check.
func (c *checker) endpoints() []string {
	if !c.ownerOK {
		return nil
	}
	have := map[string]bool{}
	groups := map[string]bool{}
	var out []string
	c.standIn = map[string]bool{}
	add := func(a sap.Address) {
		if !have[a.String()] {
			have[a.String()] = true
			out = append(out, a.String())
		}
		groups[a.Group] = true
	}
	for i, e := range c.g.Exceptions {
		if c.excBad[i] {
			continue
		}
		if a, err := sap.ParseAddress(e.From); err == nil && a.Owner == c.g.Owner {
			add(a)
		}
	}
	want := map[string]bool{}
	for i, r := range c.g.Rules {
		if !c.ruleBad[i] {
			want[r.From], want[r.To] = true, true
		}
	}
	for i, e := range c.g.Exceptions {
		if c.excBad[i] {
			continue
		}
		for _, s := range []string{e.From, e.To} {
			if a, err := sap.ParseAddress(s); err == nil {
				want[a.Group] = true
			}
		}
	}
	for g := range want {
		if g == "*" || groups[g] {
			continue
		}
		if a, err := sap.NewAddress(c.g.Owner, g, "check"); err == nil {
			add(a)
			c.standIn[a.String()] = true
		}
	}
	return out
}

// entryIndex reads "rule 2 (...)" or "exception 1 (...)" as the engine names an entry.
func entryIndex(entry string) (kind string, i int, ok bool) {
	for _, k := range []string{"rule", "exception"} {
		rest, found := strings.CutPrefix(entry, k+" ")
		if !found {
			continue
		}
		num, _, _ := strings.Cut(rest, " ")
		n, err := strconv.Atoi(num)
		if err != nil || n < 1 {
			return "", 0, false
		}
		return k, n - 1, true
	}
	return "", 0, false
}

// at is the offset, label, note and badness of the file entry the engine named, or the owner's place when it named none.
func (c *checker) at(entry string) (off int, label, note string, bad bool) {
	kind, i, ok := entryIndex(entry)
	switch {
	case ok && kind == "rule" && i < len(c.ruleOff):
		return c.ruleOff[i], c.ruleLabel[i], c.ruleNote[i], c.ruleBad[i]
	case ok && kind == "exception" && i < len(c.excOff):
		return c.excOff[i], c.excLabel[i], c.excNote[i], c.excBad[i]
	}
	off = c.root.off
	if c.owner != nil {
		off = c.owner.off
	}
	return off, entry, "", false
}

// compile is listset.Compile; a test replaces it to reach the case where a clean lowering does not compile.
var compile = listset.Compile

// problemField is the field of a rule or exception an engine problem is about, read from how the engine words it: its
// lowering says "from: ...", "to: ...", "unknown effect ..." or `effect "...": ...`, "no verbs" and "unknown verb ...".
// A reason it does not know gives "".
func problemField(reason string) string {
	switch {
	case strings.HasPrefix(reason, "from:"):
		return "from"
	case strings.HasPrefix(reason, "to:"):
		return "to"
	case strings.HasPrefix(reason, "unknown effect"), strings.HasPrefix(reason, "effect "):
		return "effect"
	case strings.HasPrefix(reason, "no verbs"), strings.HasPrefix(reason, "unknown verb"):
		return "verbs"
	}
	return ""
}

// reported says whether the file-level checks already reported what the engine problem is about: the whole entry, or
// the field the problem names. A bad entry's problem about a field they did not report, or any other, is a different
// mistake and is still reported, except that a reason this does not know is taken to repeat the file-level error.
func (c *checker) reported(p listset.Problem) bool {
	kind, i, ok := entryIndex(p.Entry)
	if !ok {
		return false
	}
	var cov map[string]bool
	switch {
	case kind == "rule" && i < len(c.ruleCov):
		cov = c.ruleCov[i]
	case kind == "exception" && i < len(c.excCov):
		cov = c.excCov[i]
	}
	f := problemField(p.Reason)
	if f != "" && cov[f+" owner"] && strings.HasPrefix(p.Reason, f+": owner ") {
		return true // the cross-owner check covers the owner-mismatch problem only, not a parse error for the address
	}
	return cov["*"] || f == "" || cov[f]
}

// lower hands the file to the engine and turns its problems and notes into diagnostics at their entries. An entry
// already reported as bad by the file-level checks is not reported a second time for the same field.
func (c *checker) lower() {
	c.endpointList = c.endpoints()
	ls, notes, err := listset.LowerWithNotes(c.g, c.endpointList)
	var ve *listset.ValidationError
	if errors.As(err, &ve) {
		for _, p := range ve.Problems {
			off, label, note, bad := c.at(p.Entry)
			if !bad || !c.reported(p) {
				c.add(off, Error, label, p.Reason, note, "")
			}
		}
	} else if err != nil {
		c.add(c.root.off, Error, "file", err.Error(), "", "")
	} else if comp, cerr := compile(ls); cerr != nil {
		// Not seen to happen with any file the engine accepts today, but a file that cannot be compiled is not valid.
		c.add(c.root.off, Error, "file", cerr.Error(), "", "")
	} else {
		c.comp = comp
		// The size budget (ADR 0062): the account and the user JWTs of the endpoints the file names, with the default
		// limits. It is an estimate from the file alone; plan and apply measure against the servers.
		for _, p := range listset.SizeCheck(comp, 0, nil) {
			c.add(c.root.off, Error, p.Entry, p.Reason, "", "")
		}
	}
	for _, n := range notes {
		off, label, note, bad := c.at(n.Entry)
		if bad {
			continue
		}
		if kind, i, ok := entryIndex(n.Entry); ok && kind == "exception" && c.g.Exceptions[i].Effect != "" {
			label += " (" + string(c.g.Exceptions[i].Effect) + ")"
		}
		sev := Info
		if n.Level == listset.LevelWarning || n.IsDuplicate() || n.IsDenyWins() {
			sev = Warning
		}
		c.add(off, sev, label, n.Reason, note, "")
	}
}
