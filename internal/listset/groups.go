package listset

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"sort"
	"strings"
)

// GroupsSchema is the schema value of a group file (shape C).
const GroupsSchema = "mash.groups/1"

// GroupFile is shape C: rules between groups and exceptions between single instances, for one owner. It is a front end:
// Lower turns it into the ListSet (shape A) the rest of the package compiles, checks, explains and dry-runs.
//
// Defaults, with a file in force: mail and prompt are closed unless a rule allows them. Status and heartbeat are open to
// the whole owner unless a rule with effect "close" closes them. An exception is one instance's addition to (allow) or
// removal from (deny) what the rules give; deny beats allow.
type GroupFile struct {
	// Schema is GroupsSchema in a decoded file. Lower accepts it empty so a file built in code need not say it.
	Schema string `json:"schema"`
	// Owner is the account's owner part.
	Owner string `json:"owner"`
	// Generation is the generation this file would become.
	Generation uint64 `json:"generation"`
	// Base is the generation the writer based this file on (ListSet.Base).
	Base       uint64          `json:"base_generation"`
	Rules      []FileRule      `json:"rules"`
	Exceptions []FileException `json:"exceptions"`
}

// FileRule is one group-to-group rule. From and To are bare group names (the owner is the file's) or "*", every group
// of the owner. Effect is "allow" (the default when empty) or "close"; close is legal only for status and heartbeat.
//
// From is the sender's side and To the receiver's. A From of "*" is written out onto the template of every group that
// has an endpoint; a To of "*" alone is one line, agents.<verb>.<owner>.*.*.
//
// Heartbeat reads the other way round, as a watch: From is the observer and To the endpoint seen. A heartbeat rule
// puts a subscribe line on From's template, agents.hb.<owner>.<to>.* (agents.hb.<owner>.*.* for a To of "*"). The
// endpoint's own heartbeat publish is a fixed line of its template and needs no rule.
type FileRule struct {
	Verbs  []Verb     `json:"verb"`
	From   string     `json:"from"`
	To     string     `json:"to"`
	Effect RuleEffect `json:"effect,omitempty"`
}

// ExceptionEffect is what an exception does to one sender's reach of one address.
type ExceptionEffect string

// The two exception effects. The effect is required.
const (
	ExceptionAllow ExceptionEffect = "allow"
	ExceptionDeny  ExceptionEffect = "deny"
)

// FileException is one instance-to-instance exception. From and To are exact three-part addresses.
//
// An exception has no verb. A tag carries no verb, so an exception applies to all verbs in this release, for the pair it
// names; per-verb exceptions would need per-verb tags. A "verb" key is refused by DecodeGroups.
type FileException struct {
	From   string          `json:"from"`
	To     string          `json:"to"`
	Effect ExceptionEffect `json:"effect"`
}

// exceptionVerbRefusal is the reason a "verb" key on an exception is refused.
const exceptionVerbRefusal = "an exception applies to all verbs in this release"

// UnmarshalJSON decodes an exception strictly: a "verb" key is refused with exceptionVerbRefusal, and any other unknown
// key is refused as the strict group decoder would.
func (e *FileException) UnmarshalJSON(b []byte) error {
	var keys map[string]json.RawMessage
	if err := json.Unmarshal(b, &keys); err == nil {
		if _, ok := keys["verb"]; ok {
			return errors.New(exceptionVerbRefusal)
		}
	}
	type plain FileException
	var p plain
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&p); err != nil {
		return err
	}
	*e = FileException(p)
	return nil
}

// DecodeGroups decodes a group file strictly: an unknown field, a second JSON value or a schema other than GroupsSchema
// is an error.
func DecodeGroups(b []byte) (GroupFile, error) {
	var g GroupFile
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&g); err != nil {
		return GroupFile{}, fmt.Errorf("group file: %w", err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return GroupFile{}, errors.New("group file: trailing data after the JSON object")
	}
	if g.Schema != GroupsSchema {
		return GroupFile{}, fmt.Errorf("group file: schema is %q, want %q", g.Schema, GroupsSchema)
	}
	return g, nil
}

// bareGroup parses a group name of a file: "*" alone for every group, otherwise one name without the owner. It returns
// the name, or the reason it is refused.
func bareGroup(owner, s string) (string, string) {
	switch {
	case s == "*":
		return "*", ""
	case strings.ContainsAny(s, "*>"):
		return "", `wildcards are refused: name one group, or "*" alone for every group`
	case strings.Contains(s, "."):
		return "", "a group is a bare name without the owner; the owner is the file's"
	}
	if _, _, reason := parseGroup(owner + "." + s); reason != "" {
		return "", reason
	}
	return s, ""
}

// Lower turns a group file into a ListSet. endpoints are the three-part addresses of the owner's instances; each becomes
// one SenderLists entry, and its group gets all four switches closed (the rules, not the switches, open anything).
//
//   - Rules with From "*" are written out for every group that has an endpoint. To "*" stays "*".
//   - Status and heartbeat get an owner-wide open rule (To "*") for every group that has an endpoint, unless a close
//     rule names that group and verb. A close of one group pair leaves an open rule for each other group that has an
//     endpoint; a close to "*" leaves none. The open default is not stated by the file, so an explicit allow of status or
//     heartbeat changes nothing, and a close always wins over it. Close rules stay in the list set, only so Explain can
//     name them; they add no template line.
//   - Status and heartbeat are open only for groups that have an endpoint. This is deliberate: the first endpoint created
//     in a new group writes that group's template, so a group with no endpoint has no template to carry a line, and
//     the lines the others hold already name every group ("*" or each group that had an endpoint then).
//   - An exception becomes an allow or deny of its sender. An allow and a deny of the same pair are both kept, and the
//     validator refuses the result ("also on the allow list; an address is allowed or denied, not both").
//
// The result is validated; every problem is returned in one *ValidationError and nothing else. Lower does not run
// Compile. Lower never panics. When only the final validation refuses (for instance the allow and deny of one pair),
// the lowered list set is returned with the error so the caller can show what was lowered; for any problem found while
// lowering it is empty.
func Lower(g GroupFile, endpoints []string) (ListSet, error) {
	var ps []Problem
	bad := func(entry, format string, a ...any) { ps = append(ps, Problem{entry, fmt.Sprintf(format, a...)}) }
	ls := ListSet{Owner: g.Owner, Base: g.Base}

	// Endpoints.
	senders := map[string]*SenderLists{}
	groupSet := map[string]bool{} // bare group names with an endpoint
	for _, e := range endpoints {
		a, reason := parseAddress(e)
		switch {
		case reason != "":
			bad("endpoint "+quote(e), "%s", reason)
		case a.owner != g.Owner:
			bad("endpoint "+quote(e), "owner %q is not the file's owner %q", a.owner, g.Owner)
		case senders[a.String()] != nil:
			bad("endpoint "+quote(e), "listed twice")
		default:
			senders[a.String()] = &SenderLists{Sender: a.String()}
			groupSet[a.group] = true
		}
	}
	groups := sortedKeys(groupSet)
	key := func(name string) string { return g.Owner + "." + name }

	// Switches: every verb closed, for every group with an endpoint.
	for _, name := range groups {
		for _, v := range Verbs {
			ls.Switches = append(ls.Switches, SwitchEntry{key(name), v, Closed})
		}
	}

	// Rules.
	type pair struct{ from, to string } // group keys; to may be "*"
	allows := map[pair]map[Verb]bool{}
	closes := map[pair]map[Verb]bool{}
	put := func(m map[pair]map[Verb]bool, p pair, v Verb) {
		if m[p] == nil {
			m[p] = map[Verb]bool{}
		}
		m[p][v] = true
	}
	seen := map[string]bool{}
	for i, r := range g.Rules {
		entry := fmt.Sprintf("rule %d (%s to %s)", i+1, quote(r.From), quote(r.To))
		ok := true
		from, reason := bareGroup(g.Owner, r.From)
		if reason != "" {
			bad(entry, "from: %s", reason)
			ok = false
		}
		to, reason := bareGroup(g.Owner, r.To)
		if reason != "" {
			bad(entry, "to: %s", reason)
			ok = false
		}
		eff := r.Effect
		if eff == "" {
			eff = Allow
		}
		if eff != Allow && eff != Close {
			bad(entry, "unknown effect %q: use allow or close", string(r.Effect))
			ok = false
		}
		if len(r.Verbs) == 0 {
			bad(entry, "no verbs")
			ok = false
		}
		for _, v := range r.Verbs {
			if !v.valid() {
				bad(entry, "unknown verb %q: use mail, prompt, status or heartbeat", string(v))
				ok = false
			} else if eff == Close && v != Status && v != Heartbeat {
				bad(entry, "close is legal only for status and heartbeat, which are open unless closed; %s is closed unless a rule allows it", v)
				ok = false
			}
		}
		if !ok {
			continue
		}
		froms := []string{key(from)}
		if from == "*" {
			froms = nil
			for _, name := range groups {
				froms = append(froms, key(name))
			}
		}
		tokey := "*"
		if to != "*" {
			tokey = key(to)
		}
		for _, v := range r.Verbs {
			k := string(eff) + ">" + from + ">" + to + ">" + string(v)
			if seen[k] {
				bad(entry, "%s stated twice for this from and to", v)
				continue
			}
			seen[k] = true
			for _, f := range froms {
				switch {
				case eff == Close:
					put(closes, pair{f, tokey}, v)
				case v == Mail || v == Prompt:
					put(allows, pair{f, tokey}, v)
				}
				// An allow of status or heartbeat states the default and adds nothing.
			}
		}
	}

	// The open rules of status and heartbeat: the default, less what a close rule takes.
	for _, name := range groups {
		f := key(name)
		for _, v := range []Verb{Status, Heartbeat} {
			anyClose := false
			for p, vs := range closes {
				if p.from == f && vs[v] {
					anyClose = true
				}
			}
			if !anyClose {
				put(allows, pair{f, "*"}, v)
				continue
			}
			for _, t := range groups {
				if !closes[pair{f, "*"}][v] && !closes[pair{f, key(t)}][v] {
					put(allows, pair{f, key(t)}, v)
				}
			}
		}
	}

	type group3 struct {
		from, to string
		effect   RuleEffect
	}
	merged := map[group3][]Verb{}
	for p, vs := range allows {
		for v := range vs {
			merged[group3{p.from, p.to, Allow}] = append(merged[group3{p.from, p.to, Allow}], v)
		}
	}
	for p, vs := range closes {
		for v := range vs {
			merged[group3{p.from, p.to, Close}] = append(merged[group3{p.from, p.to, Close}], v)
		}
	}
	keys := make([]group3, 0, len(merged))
	for k := range merged {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		a, b := keys[i], keys[j]
		if a.from != b.from {
			return a.from < b.from
		}
		if a.to != b.to {
			return a.to < b.to
		}
		return a.effect < b.effect
	})
	for _, k := range keys {
		vs := merged[k]
		slices.SortFunc(vs, func(a, b Verb) int { return slices.Index(Verbs, a) - slices.Index(Verbs, b) })
		ls.Rules = append(ls.Rules, GroupRule{From: k.from, To: k.to, Verbs: vs, Effect: k.effect})
	}

	// Exceptions. An allow and a deny of one pair are both kept; Validate refuses them.
	type exc struct{ from, to address }
	denied := map[exc]bool{}
	var allowed []exc
	closedFor := func(from, to address, v Verb) bool {
		return closes[pair{from.groupKey(), "*"}][v] || closes[pair{from.groupKey(), to.groupKey()}][v]
	}
	for i, e := range g.Exceptions {
		entry := fmt.Sprintf("exception %d (%s to %s)", i+1, quote(e.From), quote(e.To))
		ok := true
		from, reason := parseAddress(e.From)
		switch {
		case reason != "":
			bad(entry, "from: %s", reason)
			ok = false
		case from.owner != g.Owner:
			bad(entry, "from: owner %q is not the file's owner %q", from.owner, g.Owner)
			ok = false
		case senders[from.String()] == nil:
			bad(entry, "from: %s is not an endpoint of the owner", from)
			ok = false
		}
		to, reason := parseAddress(e.To)
		switch {
		case reason != "":
			bad(entry, "to: %s", reason)
			ok = false
		case to.owner != g.Owner:
			bad(entry, "to: owner %q is not the file's owner %q", to.owner, g.Owner)
			ok = false
		}
		if e.Effect != ExceptionAllow && e.Effect != ExceptionDeny {
			bad(entry, "effect %q: use allow or deny (it is required)", string(e.Effect))
			ok = false
		}
		if !ok {
			continue
		}
		if e.Effect == ExceptionDeny {
			denied[exc{from, to}] = true
			continue
		}
		for _, v := range []Verb{Status, Heartbeat} {
			if closedFor(from, to, v) {
				bad(entry, "an exception applies to all verbs and would open %s, which a close rule closes between %s and %s; drop the exception or the close rule", v, from.groupKey(), to.groupKey())
				break
			}
		}
		allowed = append(allowed, exc{from, to})
	}
	for _, a := range allowed {
		s := senders[a.from.String()]
		if !slices.Contains(s.Allow, a.to.String()) {
			s.Allow = append(s.Allow, a.to.String())
		}
	}
	for d := range denied {
		s := senders[d.from.String()]
		if !slices.Contains(s.Deny, d.to.String()) {
			s.Deny = append(s.Deny, d.to.String())
		}
	}
	for _, name := range sortedStrings(senders) {
		s := senders[name]
		sort.Strings(s.Allow)
		sort.Strings(s.Deny)
		ls.Senders = append(ls.Senders, *s)
	}

	if len(ps) > 0 {
		return ListSet{}, &ValidationError{Problems: ps}
	}
	if err := Validate(ls); err != nil {
		return ls, err
	}
	return ls, nil
}

func sortedStrings[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
