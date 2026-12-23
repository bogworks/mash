//go:build policy

package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"slices"
	"strings"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/bogworks/mash/internal/cliframe"
	"github.com/bogworks/mash/internal/config"
	"github.com/bogworks/mash/internal/ctl"
	"github.com/bogworks/mash/internal/echo"
	"github.com/bogworks/mash/internal/listset"
	"github.com/bogworks/mash/internal/policyapply"
	"github.com/bogworks/mash/internal/policycheck"
	"github.com/bogworks/mash/internal/policydoc"
	"github.com/bogworks/mash/internal/sap"
)

const policyExplainUsage = `Usage: mashctl policy explain FROM TO [--verb V] [--file FILE] [--server URL]
                              [--json] [--detail]
  FROM, TO  endpoint addresses, owner.group.name
  --verb V  only this verb: mail, prompt, status or heartbeat (default: all)
  --file F  judge this policy file instead of what is in force; no server
  --server  the servers to read (default: those in config.json)
  --json    print the answer as JSON
  --detail  also print how the policy stands on each server
Example:
  mashctl policy explain acme.ops.alice acme.dev.carol --verb mail
`

// explainEntry is one entry of the policy that decides, or is overridden by, an answer. Kind is "rule", "exception",
// "owner_line" or "default".
type explainEntry struct {
	Kind   string   `json:"kind"`
	From   string   `json:"from,omitempty"`
	To     string   `json:"to,omitempty"`
	Effect string   `json:"effect,omitempty"`
	Allows []string `json:"allows,omitempty"`
	Denies []string `json:"denies,omitempty"`
	Text   string   `json:"text,omitempty"`
}

// explainAnswer is the answer for one verb.
type explainAnswer struct {
	Verdict   string         `json:"verdict"`
	From      string         `json:"from"`
	To        string         `json:"to"`
	Verb      string         `json:"verb"`
	DecidedBy explainEntry   `json:"decided_by"`
	Overrides []explainEntry `json:"overrides"`
}

// explainSource says what was judged.
type explainSource struct {
	kind  string // "servers" or "file"
	file  string
	gen   uint64
	none  bool // servers: no policy is in force
	fromC bool // servers: they come from config.json, not --server
	state *policydoc.StateHeader
	// pending is the generation applying now, when one is (servers); partial is true when the servers hold different
	// generations; notice says either in a sentence. They show in every mode, --detail or not.
	pending *uint64
	partial bool
	notice  string
}

// explainOne is the JSON answer for one verb; explainAll for all four.
type explainOne struct {
	explainAnswer
	Source     string                 `json:"source"`
	File       string                 `json:"file,omitempty"`
	Generation *uint64                `json:"generation,omitempty"`
	State      *policydoc.StateHeader `json:"state,omitempty"`
	explainMarker
}

// explainMarker is present in every JSON answer, not only under --detail: a pending or partial generation changes
// what the answer means.
type explainMarker struct {
	Pending *uint64 `json:"pending_generation,omitempty"`
	Partial bool    `json:"partial,omitempty"`
	Notice  string  `json:"notice,omitempty"`
}

type explainAll struct {
	From       string                 `json:"from"`
	To         string                 `json:"to"`
	Verbs      []explainAnswer        `json:"verbs"`
	Source     string                 `json:"source"`
	File       string                 `json:"file,omitempty"`
	Generation *uint64                `json:"generation,omitempty"`
	State      *policydoc.StateHeader `json:"state,omitempty"`
	explainMarker
}

// readerLive opens the reader of the account's policy state: the policy bucket of the owner on the servers, read with
// the admin credentials. mashctl may run on another machine than the servers, so nothing is read from a local file. A
// test replaces it. The returned func releases the connection.
var readerLive = func(cfg config.Config, env func(string) string) (policydoc.Reader, context.Context, func(), error) {
	bucket, err := policyapply.PolicyBucket(env(policyapply.PolicyBucketEnv), cfg.Owner)
	if err != nil {
		return nil, nil, nil, err
	}
	adm, ctx, closeAdmin, err := ctl.OpenAdmin("mashctl", cfg)
	if err != nil {
		return nil, nil, nil, err
	}
	account, err := credsAccountKey(cfg.AdminCreds)
	if err != nil {
		closeAdmin()
		return nil, nil, nil, err
	}
	js, err := jetstream.New(adm.Conn())
	if err != nil {
		closeAdmin()
		return nil, nil, nil, err
	}
	l, err := policyapply.NewKVLedger(ctx, js, account, policyapply.KVLedgerOptions{Bucket: bucket})
	if err != nil {
		closeAdmin()
		return nil, nil, nil, err
	}
	return &ledgerCapture{KVLedger: l, account: account}, ctx, closeAdmin, nil
}

// keptReader is a Reader that keeps the list set it read, so the answer can name the entries without a second read.
type keptReader struct {
	policydoc.Reader
	ls         listset.ListSet
	ok         bool
	pending    listset.Record
	hasPending bool
}

func (k *keptReader) InForceViewAndStatus(ctx context.Context) (listset.Record, listset.ListSet, bool, listset.Record, bool, policyapply.Status, bool, error) {
	rec, ls, ok, p, hp, st, sok, err := k.Reader.InForceViewAndStatus(ctx)
	k.ls, k.ok, k.pending, k.hasPending = ls, ok, p, hp
	return rec, ls, ok, p, hp, st, sok, err
}

type explainArgs struct {
	from, to, verb, file string
}

func parseExplainArgs(args []string) (explainArgs, error) {
	var a explainArgs
	var pos []string
	for i := 0; i < len(args); i++ {
		name, inline, hasInline := strings.Cut(args[i], "=")
		switch {
		case name == "--verb" || name == "--file":
			v, err := flagValue(args, &i, name, inline, hasInline)
			if err != nil {
				return a, cliframe.Usagef("%s", err).WithHint("mashctl policy explain --help")
			}
			if name == "--verb" {
				a.verb = v
			} else {
				a.file = v
			}
		case strings.HasPrefix(args[i], "-") && args[i] != "-":
			return a, unknownFlag(args[i])
		default:
			pos = append(pos, args[i])
		}
	}
	if len(pos) != 2 {
		return a, cliframe.Usagef("explain needs two endpoint addresses: mashctl policy explain FROM TO").WithHint("mashctl policy explain acme.ops.alice acme.dev.carol --verb mail")
	}
	a.from, a.to = pos[0], pos[1]
	return a, nil
}

// runPolicyExplain is `mashctl policy explain FROM TO`: whether FROM may reach TO, per verb, under what is in force on the
// servers or under a file, and which entry decides. The answer is the engine's (listset.Explain on the compiled list
// set); this only names the entries. Exit 0 for any answer, 1 when it cannot answer, 2 for a wrong command line.
func runPolicyExplain(args []string, g cliframe.Global, env func(string) string, lookup config.Lookup, stdout, stderr io.Writer) int {
	jsonOut := g.JSON
	report := func(err error) int { return cliframe.Report(stdout, stderr, err, jsonOut) }
	if len(args) > 0 && (args[0] == "-h" || args[0] == "--help") {
		fmt.Fprint(stdout, policyExplainUsage)
		return 0
	}
	a, err := parseExplainArgs(args)
	if err != nil {
		return report(err)
	}
	var verbs []listset.Verb
	if a.verb == "" {
		verbs = listset.Verbs
	} else if v := listset.Verb(a.verb); slices.Contains(listset.Verbs, v) {
		verbs = []listset.Verb{v}
	} else {
		return report(cliframe.Usagef("%s is not a verb: use mail, prompt, status or heartbeat", echo.Quote(a.verb)).WithHint("mashctl policy explain FROM TO --verb mail"))
	}
	if a.file != "" && g.Set["--server"] {
		return report(cliframe.Usagef("--file reads only the file and takes no --server").WithHint("mashctl policy explain FROM TO --file FILE"))
	}
	from, ferr := sap.ParseAddress(a.from)
	to, terr := sap.ParseAddress(a.to)
	if ferr != nil || terr != nil {
		return report(cliframe.Usagef("not an endpoint address (the value is not shown): write owner.group.name, for example acme.dev.bob").WithHint("mashctl policy explain acme.ops.alice acme.dev.carol"))
	}
	if from.Owner != to.Owner {
		return report(cliframe.Failf("%s and %s are of different owners; policy does not cross owners in this release", from, to))
	}

	var (
		ls    *listset.ListSet
		exp   listset.Explanation
		src   explainSource
		rules []namedRule
	)
	if a.file != "" {
		ls, exp, rules, err = explainFile(a, from, to, env, lookup, stderr, jsonOut)
		src = explainSource{kind: "file", file: echo.Path(a.file)}
	} else {
		ls, exp, rules, src, err = explainServers(g, from, to, env, lookup, stderr)
	}
	if err != nil {
		return report(err)
	}

	var answers []explainAnswer
	for _, v := range verbs {
		answers = append(answers, answerFor(ls, rules, exp, from, to, v))
	}
	if jsonOut {
		var gen *uint64
		if src.kind == "servers" && !src.none {
			gen = &src.gen
		}
		var st *policydoc.StateHeader
		if g.Detail {
			st = src.state
		}
		mk := explainMarker{Pending: src.pending, Partial: src.partial, Notice: src.notice}
		if a.verb != "" {
			writeJSON(stdout, explainOne{explainAnswer: answers[0], Source: src.kind, File: src.file, Generation: gen, State: st, explainMarker: mk})
		} else {
			writeJSON(stdout, explainAll{From: from.String(), To: to.String(), Verbs: answers, Source: src.kind, File: src.file, Generation: gen, State: st, explainMarker: mk})
		}
		if src.notice != "" {
			fmt.Fprintf(stderr, "warning: %s\n", src.notice)
		}
		return 0
	}
	if src.notice != "" {
		fmt.Fprintf(stderr, "warning: %s\n", src.notice)
	}
	for _, an := range answers {
		fmt.Fprint(stdout, renderAnswer(an))
	}
	fmt.Fprintf(stdout, "source: %s\n", src.line())
	if g.Detail && src.state != nil {
		fmt.Fprint(stdout, renderState(*src.state))
	}
	return 0
}

func (s explainSource) line() string {
	if s.kind == "file" {
		return "file " + config.Clean(s.file)
	}
	where := "the servers"
	if s.fromC {
		where = "the servers in config.json"
	}
	if s.none {
		return where + ", no policy in force"
	}
	return fmt.Sprintf("%s, generation %d", where, s.gen)
}

func renderState(h policydoc.StateHeader) string {
	var b strings.Builder
	if h.InForceGeneration == 0 {
		b.WriteString("in force: none\n")
	} else {
		fmt.Fprintf(&b, "in force: generation %d\n", h.InForceGeneration)
	}
	for _, s := range h.Servers {
		gen := "unknown"
		if s.Generation != nil {
			gen = fmt.Sprint(*s.Generation)
		}
		fmt.Fprintf(&b, "server %s: generation %s at the last apply\n", config.Clean(s.Server), gen)
	}
	return b.String()
}

// explainFile judges a file with no server: the file is checked, lowered with FROM and TO as its endpoints, compiled and
// explained by the same engine as the list set in force.
func explainFile(a explainArgs, from, to sap.Address, env func(string) string, lookup config.Lookup, stderr io.Writer, jsonOut bool) (*listset.ListSet, listset.Explanation, []namedRule, error) {
	none := listset.Explanation{}
	raw, err := os.ReadFile(a.file)
	if err != nil {
		var pe *fs.PathError
		if errors.As(err, &pe) {
			err = pe.Err
		}
		return nil, none, nil, cliframe.Failf("cannot read %s: %s", echo.Path(config.Clean(a.file)), echo.PathError(a.file, err))
	}
	cfg, err := loadConfig(env, lookup)
	if err != nil {
		return nil, none, nil, err
	}
	res := policycheck.Check(raw, policycheck.Options{File: echo.Path(a.file), Owner: cfg.Owner})
	if !res.Valid() {
		if !jsonOut {
			for _, l := range res.Lines(false) {
				fmt.Fprintln(stderr, l)
			}
		}
		return nil, none, nil, cliframe.Failf("%s does not check, so nothing was judged", echo.Path(config.Clean(a.file))).WithHint("mashctl policy check " + echo.Path(config.Clean(a.file)))
	}
	gf, err := listset.DecodeGroups(raw)
	if err != nil {
		return nil, none, nil, cliframe.Failf("cannot read %s: %s", echo.Path(config.Clean(a.file)), echo.PathError(a.file, err))
	}
	if gf.Owner != from.Owner {
		return nil, none, nil, cliframe.Failf("%s is a policy for owner %s; %s is of owner %s", echo.Path(config.Clean(a.file)), config.Clean(gf.Owner), from, config.Clean(from.Owner))
	}
	endpoints := []string{from.String(), to.String()}
	for _, e := range gf.Exceptions {
		if x, err := sap.ParseAddress(e.From); err == nil && x.Owner == gf.Owner && !slices.Contains(endpoints, x.String()) {
			endpoints = append(endpoints, x.String())
		}
	}
	ls, err := listset.Lower(gf, endpoints)
	if err != nil {
		return nil, none, nil, cliframe.Failf("%s cannot be judged: %v", echo.Path(config.Clean(a.file)), err)
	}
	c, err := listset.Compile(ls)
	if err != nil {
		return nil, none, nil, cliframe.Failf("%s cannot be judged: %v", echo.Path(config.Clean(a.file)), err)
	}
	e, err := listset.Explain(ls, c, from.String(), to.String())
	if err != nil {
		return nil, none, nil, cliframe.Failf("cannot answer: %v", err)
	}
	return &ls, e, namedFromFile(gf.Rules), nil
}

// explainServers reads what is in force through the ledger reader and explains it with policydoc.Explain.
func explainServers(g cliframe.Global, from, to sap.Address, env func(string) string, lookup config.Lookup, stderr io.Writer) (*listset.ListSet, listset.Explanation, []namedRule, explainSource, error) {
	none := listset.Explanation{}
	cfg, err := loadCtlConfig(env, lookup, true)
	if err != nil {
		return nil, none, nil, explainSource{}, failErr(err)
	}
	if from.Owner != cfg.Owner {
		return nil, none, nil, explainSource{}, cliframe.Failf("%s is of owner %s, and the configured owner is %s: the policy read is %s's, so nothing was judged",
			from, config.Clean(from.Owner), config.Clean(cfg.Owner), config.Clean(cfg.Owner)).
			WithHint("set \"owner\" in config.json to " + config.Clean(from.Owner) + " (mashctl has no --owner flag), or judge a file with --file")
	}
	announceTarget(cfg, env, stderr, g.Detail)
	r, ctx, closeFn, err := readerLive(cfg, env)
	if err != nil {
		return nil, none, nil, explainSource{}, failErr(err)
	}
	defer closeFn()
	kept := &keptReader{Reader: r}
	res, err := policydoc.Explain(ctx, kept, from.String(), to.String())
	if err != nil {
		return nil, none, nil, explainSource{}, cliframe.Failf("cannot answer: %v", err)
	}
	h := res.Header
	src := explainSource{kind: "servers", gen: h.InForceGeneration, none: !res.ListSetInForce, fromC: !g.Set["--server"], state: &h, partial: h.Partial}
	var notes []string
	if h.Notice != "" && h.Notice != policydoc.NoPolicyNotice {
		notes = append(notes, h.Notice)
	}
	if kept.hasPending && kept.pending.Generation > h.InForceGeneration {
		p := kept.pending.Generation
		src.pending = &p
		if h.InForceGeneration == 0 {
			notes = append(notes, fmt.Sprintf("generation %d is pending and nothing is in force yet", p))
		} else {
			notes = append(notes, fmt.Sprintf("generation %d is pending; this answers for generation %d, in force", p, h.InForceGeneration))
		}
	}
	src.notice = strings.Join(notes, "; ")
	if !res.ListSetInForce {
		return nil, none, nil, src, nil
	}
	return &kept.ls, *res.Explanation, namedFromListSet(&kept.ls), src, nil
}

// defaultText is what the policy says when no entry decides.
func defaultText(v listset.Verb, hasRules bool) string {
	switch {
	case !hasRules:
		return "no list or switch allows it"
	case v == listset.Status || v == listset.Heartbeat:
		return "status and heartbeat allowed unless denied"
	}
	return "mail and prompt denied unless allowed"
}

// namedRule is a rule as its author wrote it: bare group names, or "*" for every group.
type namedRule struct {
	From, To string
	Verbs    []listset.Verb
	Effect   listset.RuleEffect
}

// namedFromFile is the rules of a policy file, as written (so a rule from "*" is named so).
func namedFromFile(rs []listset.FileRule) []namedRule {
	out := make([]namedRule, 0, len(rs))
	for _, r := range rs {
		out = append(out, namedRule{From: r.From, To: r.To, Verbs: r.Verbs, Effect: r.Effect})
	}
	return out
}

// namedFromListSet is the rules of a list set read from the servers. The set holds a rule from "*" written out per
// group, so the copies are collapsed back to one (collapseStarRules).
func namedFromListSet(ls *listset.ListSet) []namedRule {
	var one []groupRuleOne
	for _, r := range ls.Rules {
		bare := func(s string) string {
			_, g, ok := strings.Cut(s, ".")
			if !ok {
				return s // "*"
			}
			return g
		}
		for _, v := range r.Verbs {
			one = append(one, groupRuleOne{From: bare(r.From), To: bare(r.To), Verb: v, Effect: r.Effect})
		}
	}
	var senders []string
	for _, s := range ls.Senders {
		senders = append(senders, s.Sender)
	}
	type key struct {
		from, to string
		effect   listset.RuleEffect
	}
	var out []namedRule
	at := map[key]int{}
	for _, r := range collapseStarRules(one, groupsOfSenders(senders)) {
		eff := r.Effect
		if eff == "" {
			eff = listset.Allow
		}
		k := key{r.From, r.To, eff}
		i, ok := at[k]
		if !ok {
			i = len(out)
			at[k] = i
			out = append(out, namedRule{From: r.From, To: r.To, Effect: eff})
		}
		out[i].Verbs = append(out[i].Verbs, r.Verb)
	}
	return out
}

// ruleEntries are the rules that name the pair for verb v with effect eff, as entries.
func ruleEntries(rules []namedRule, from, to sap.Address, v listset.Verb, eff listset.RuleEffect) []explainEntry {
	var out []explainEntry
	for _, r := range rules {
		re := r.Effect
		if re == "" {
			re = listset.Allow
		}
		// The lowered set carries rules for the open verbs too (status and heartbeat, allowed unless a rule denies them);
		// those are the default, not entries of the file, so an allow is named only for mail and prompt.
		if eff == listset.Allow && v != listset.Mail && v != listset.Prompt {
			continue
		}
		if re != eff || !slices.Contains(r.Verbs, v) || (r.From != "*" && r.From != from.Group) || (r.To != "*" && r.To != to.Group) {
			continue
		}
		e := explainEntry{Kind: "rule", From: r.From, To: r.To}
		for _, x := range r.Verbs {
			if eff == listset.Allow {
				if x != listset.Mail && x != listset.Prompt {
					continue
				}
				e.Allows = append(e.Allows, string(x))
			} else {
				e.Denies = append(e.Denies, string(x))
			}
		}
		out = append(out, e)
	}
	return out
}

// answerFor names the deciding entry and the entries it overrides for one verb. The verdict is the engine's.
func answerFor(ls *listset.ListSet, rules []namedRule, exp listset.Explanation, from, to sap.Address, v listset.Verb) explainAnswer {
	an := explainAnswer{From: from.String(), To: to.String(), Verb: string(v), Overrides: []explainEntry{}}
	if ls == nil { // nothing in force: everything is open
		an.Verdict = "allowed"
		an.DecidedBy = explainEntry{Kind: "default", Text: "no policy is in force, so it is open"}
		return an
	}
	var ve listset.VerbExplanation
	for _, x := range exp.Verbs {
		if x.Verb == v {
			ve = x
		}
	}
	an.Verdict = "denied"
	if ve.Allowed {
		an.Verdict = "allowed"
	}
	hasRules := len(ls.Rules) > 0
	def := explainEntry{Kind: "default", Text: defaultText(v, hasRules)}
	exception := func(effect string) explainEntry {
		return explainEntry{Kind: "exception", From: from.String(), To: to.String(), Effect: effect}
	}
	switch ve.Reason {
	case listset.ReasonDeny:
		if rs := ruleEntries(rules, from, to, v, listset.Deny); len(rs) > 0 {
			an.DecidedBy = rs[0]
			if exp.Exception != nil && exp.Exception.Effect == listset.ExceptionAllow {
				an.Overrides = append(an.Overrides, exception("allow"))
			}
			an.Overrides = append(an.Overrides, ruleEntries(rules, from, to, v, listset.Allow)...)
		} else {
			an.DecidedBy = exception("deny")
			an.Overrides = ruleEntries(rules, from, to, v, listset.Allow)
		}
		if len(an.Overrides) == 0 {
			an.Overrides = append(an.Overrides, def)
		}
	case listset.ReasonAllow:
		an.DecidedBy = exception("allow")
		an.Overrides = []explainEntry{def}
	case listset.ReasonRule:
		rs := ruleEntries(rules, from, to, v, listset.Allow)
		switch {
		case len(rs) > 0:
			an.DecidedBy, an.Overrides = rs[0], []explainEntry{def}
		case v == listset.Status || v == listset.Heartbeat: // the lowered rule is the default
			an.DecidedBy = def
		default:
			an.DecidedBy, an.Overrides = explainEntry{Kind: "rule", Text: ve.Detail}, []explainEntry{def}
		}
	case listset.ReasonOwnerLine:
		if hasRules && (v == listset.Status || v == listset.Heartbeat) {
			an.DecidedBy = def
		} else {
			an.DecidedBy = explainEntry{Kind: "owner_line", Text: ve.Detail}
		}
	default:
		an.DecidedBy = def
	}
	return an
}

// text is the entry in a sentence.
func (e explainEntry) text() string {
	switch e.Kind {
	case "rule":
		if e.From == "" {
			return "a rule: " + e.Text
		}
		eff := "allows " + strings.Join(e.Allows, ", ")
		if len(e.Denies) > 0 {
			eff = "denies " + strings.Join(e.Denies, ", ")
		}
		return fmt.Sprintf("rule %s -> %s (%s)", e.From, e.To, eff)
	case "exception":
		return fmt.Sprintf("exception %s -> %s (%s)", e.From, e.To, e.Effect)
	case "owner_line":
		return "the owner line: " + e.Text
	}
	return "the default: " + e.Text
}

func renderAnswer(an explainAnswer) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s: %s -> %s, %s\n  decided by %s\n", an.Verdict, an.From, an.To, an.Verb, an.DecidedBy.text())
	for _, o := range an.Overrides {
		suffix := ""
		if o.Kind != "default" && an.Verdict == "denied" {
			suffix = ": a denial always wins"
		}
		fmt.Fprintf(&b, "  over %s%s\n", o.text(), suffix)
	}
	return b.String()
}
