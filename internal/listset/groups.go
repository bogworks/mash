package listset

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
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
// the whole owner unless a rule with effect "deny" denies them. An exception is one instance's addition to (allow) or
// removal from (deny) what the rules give, for mail and prompt only; deny beats allow.
type GroupFile struct {
	// Schema is GroupsSchema in a decoded file. Lower accepts it empty so a file built in code need not say it.
	Schema string `json:"schema"`
	// Owner is the account's owner part.
	Owner string `json:"owner"`
	// The file carries no generation: the next one is the generation in force plus one, and apply's
	// --expect-generation states the one the writer meant (REQ-002). "generation" and "base_generation" are unknown
	// fields like any other.
	Rules      []FileRule      `json:"rules"`
	Exceptions []FileException `json:"exceptions"`
}

// FileRule is one group-to-group rule. From and To are bare group names (the owner is the file's) or "*", every group
// of the owner. Effect is "allow" (the default when empty) or "deny", on all four verbs; a deny beats every allow.
//
// From is the sender's side and To the receiver's. A From of "*" is written out onto the template of every group that
// has an endpoint; a To of "*" alone is one line, agents.<verb>.<owner>.*.*.
//
// Heartbeat reads the other way round, as a watch: From is the observer and To the endpoint seen. A heartbeat rule
// puts a subscribe line on From's template, agents.hb.<owner>.<to>.* (agents.hb.<owner>.*.* for a To of "*"). The
// endpoint's own heartbeat publish is a fixed line of its template and needs no rule.
type FileRule struct {
	Verbs  []Verb     `json:"verbs"`
	From   string     `json:"from"`
	To     string     `json:"to"`
	Effect RuleEffect `json:"effect,omitempty"`
	// Note says why the rule exists. It is never compiled: messages that name the rule print it.
	Note string `json:"note,omitempty"`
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
// An exception has no verb, so it covers mail and prompt (both) for the pair it names;
// status and heartbeat stay open unless a deny rule denies them. A "verb" key is an unknown field and DecodeGroups refuses it as such.
type FileException struct {
	From   string          `json:"from"`
	To     string          `json:"to"`
	Effect ExceptionEffect `json:"effect"`
	// Note says why the exception exists. It is never compiled: messages that name the exception print it.
	Note string `json:"note,omitempty"`
}

// ruleEntry names rule i (0-based) of a file in a message: its position, its pair and its note when it has one.
func ruleEntry(i int, r FileRule) string {
	return fmt.Sprintf("rule %d (%s to %s%s)", i+1, quote(r.From), quote(r.To), noteSuffix(r.Note))
}

// exceptionEntry is ruleEntry for an exception.
func exceptionEntry(i int, e FileException) string {
	return fmt.Sprintf("exception %d (%s to %s%s)", i+1, quote(e.From), quote(e.To), noteSuffix(e.Note))
}

func noteSuffix(note string) string {
	if note == "" {
		return ""
	}
	return ", note " + quote(note)
}

// UnmarshalJSON decodes an exception strictly: any unknown key, a "verb" key included, is refused as the strict group
// decoder would ("unknown field").
func (e *FileException) UnmarshalJSON(b []byte) error {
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

// DecodeGroups decodes a group file strictly: an unknown field, a repeated key, a key that differs from a field only by
// case, JSON null, a second JSON value or a schema other than GroupsSchema is an error.
func DecodeGroups(b []byte) (GroupFile, error) {
	if err := checkStrictJSON(b); err != nil {
		return GroupFile{}, fmt.Errorf("group file: %w", err)
	}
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

// checkStrictJSON walks the tokens of b against GroupFile and refuses what Go's decoder lets through: a key repeated in
// one object (at any depth), a key that matches a field only when case is ignored, and JSON null anywhere. Unknown keys
// and trailing data are left to the decoder. A syntax error is returned as the decoder would.
func checkStrictJSON(b []byte) error {
	dec := json.NewDecoder(bytes.NewReader(b))
	return walkJSON(dec, reflect.TypeOf(GroupFile{}), "the file")
}

// walkJSON reads one JSON value from dec. typ is the Go type the value decodes into, or nil when it is not known (an
// unknown key's value). where names the value in a message.
func walkJSON(dec *json.Decoder, typ reflect.Type, where string) error {
	tok, err := dec.Token()
	if err != nil {
		return err
	}
	if tok == nil {
		return fmt.Errorf("%s is null: null is refused, give a value or leave the key out", where)
	}
	delim, ok := tok.(json.Delim)
	if !ok {
		return nil
	}
	for typ != nil && typ.Kind() == reflect.Pointer {
		typ = typ.Elem()
	}
	switch delim {
	case '[':
		var elem reflect.Type
		if typ != nil && typ.Kind() == reflect.Slice {
			elem = typ.Elem()
		}
		for i := 0; dec.More(); i++ {
			if err := walkJSON(dec, elem, fmt.Sprintf("%s[%d]", where, i)); err != nil {
				return err
			}
		}
	case '{':
		var fields map[string]reflect.Type
		if typ != nil && typ.Kind() == reflect.Struct {
			fields = jsonFields(typ)
		}
		seen := map[string]bool{}
		for dec.More() {
			kt, err := dec.Token()
			if err != nil {
				return err
			}
			key, _ := kt.(string)
			if seen[key] {
				return fmt.Errorf("%s: key %q is repeated", where, key)
			}
			seen[key] = true
			ft, known := fields[key]
			if !known && fields != nil {
				for name := range fields {
					if strings.EqualFold(name, key) {
						return fmt.Errorf("%s: key %q is not a field: write %q", where, key, name)
					}
				}
			}
			if err := walkJSON(dec, ft, where+"."+key); err != nil {
				return err
			}
		}
	}
	_, err = dec.Token() // the closing delimiter
	return err
}

// jsonFields maps the json key of each field of struct type t to the field's type.
func jsonFields(t reflect.Type) map[string]reflect.Type {
	out := map[string]reflect.Type{}
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		if name == "" || name == "-" {
			continue
		}
		out[name] = f.Type
	}
	return out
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
//   - Status and heartbeat get an owner-wide open rule (To "*") for every group that has an endpoint, whatever the
//     deny rules say. A deny rule is a rule of effect Deny in the list set and becomes deny lines on the templates of its
//     From group (a deny beats an allow in NATS), so a group created later is covered with no change to the open
//     rule. The open default is not stated by the file, so an explicit allow of status or heartbeat changes nothing.
//   - An exception becomes an allow or deny of its sender. An allow and a deny of the same pair: deny wins, the allow is
//     dropped and a note says so (the validator still refuses both on one hand-written sender).
//   - A statement made twice (a rule verb for the same effect, from and to, or an exception) is a note, and the second is
//     ignored. Only a duplicate endpoint is refused.
//
// The result is validated; every problem is returned in one *ValidationError and nothing else. Lower does not run
// Compile. Lower never panics. When only the final validation refuses, the lowered list set is returned with the error
// so the caller can show what was lowered; for any problem found while lowering it is empty.
//
// Lower is LowerWithNotes without the notes.
func Lower(g GroupFile, endpoints []string) (ListSet, error) {
	ls, _, err := LowerWithNotes(g, endpoints)
	return ls, err
}

// LowerWithNotes is Lower and also returns the notes: things the file says that change nothing or that another statement
// overrides (see Note). Notes are never refusals. They are returned on success and when only the final validation
// refuses; a problem found while lowering returns none.
func LowerWithNotes(g GroupFile, endpoints []string) (ListSet, []Note, error) {
	var notes []Note
	var ps []Problem
	bad := func(entry, format string, a ...any) { ps = append(ps, Problem{entry, fmt.Sprintf(format, a...)}) }
	ls := ListSet{Owner: g.Owner}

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
	allows := map[rulePair]map[Verb]bool{}
	denies := map[rulePair]map[Verb]bool{}
	put := func(m map[rulePair]map[Verb]bool, p rulePair, v Verb) {
		if m[p] == nil {
			m[p] = map[Verb]bool{}
		}
		m[p][v] = true
	}
	seen := map[string]bool{}
	for i, r := range g.Rules {
		entry := ruleEntry(i, r)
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
		if eff != Allow && eff != Deny {
			bad(entry, "unknown effect %q: use allow or deny", string(r.Effect))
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
			}
		}
		if !ok {
			continue
		}
		for _, name := range slices.Compact([]string{from, to}) {
			if name != "*" && !groupSet[name] {
				notes = append(notes, noGroupEndpointNote(entry, name))
			}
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
				notes = append(notes, Note{LevelInfo, entry, string(v) + " " + reasonStatedTwice, false})
				continue
			}
			seen[k] = true
			if eff == Allow && (v == Status || v == Heartbeat) {
				notes = append(notes, Note{LevelInfo, entry, string(v) + " " + reasonDefaultAllow, true})
			}
			for _, f := range froms {
				switch {
				case eff == Deny:
					put(denies, rulePair{f, tokey}, v)
				case v == Mail || v == Prompt:
					put(allows, rulePair{f, tokey}, v)
				}
				// An allow of status or heartbeat states the default and adds nothing.
			}
		}
	}

	// The open rules of status and heartbeat: the default. A deny rule takes from it by a deny line, not by leaving it out.
	for _, name := range groups {
		for _, v := range []Verb{Status, Heartbeat} {
			put(allows, rulePair{key(name), "*"}, v)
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
	for p, vs := range denies {
		for v := range vs {
			merged[group3{p.from, p.to, Deny}] = append(merged[group3{p.from, p.to, Deny}], v)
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

	// Exceptions: the code is in exceptions.go.
	excNotes, kept := lowerExceptions(g, senders, denies, bad)
	notes = append(notes, excNotes...)
	for _, name := range sortedStrings(senders) {
		s := senders[name]
		sort.Strings(s.Allow)
		sort.Strings(s.Deny)
		ls.Senders = append(ls.Senders, *s)
	}

	if len(ps) > 0 {
		return ListSet{}, nil, &ValidationError{Problems: ps}
	}
	m, err := validate(ls)
	if err != nil {
		return ls, notes, err
	}
	notes = append(notes, defeatedAllowNotes(g)...)
	notes = append(notes, denyDetailNotes(m, kept)...)
	return ls, notes, nil
}

type rulePair struct{ from, to string } // group keys; to may be "*"

func sortedStrings[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
