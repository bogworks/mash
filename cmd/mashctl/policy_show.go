//go:build policy

package main

import (
	"context"
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"

	"github.com/nats-io/jwt/v2"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/bogworks/mash/internal/cliframe"
	"github.com/bogworks/mash/internal/config"
	"github.com/bogworks/mash/internal/ctl"
	"github.com/bogworks/mash/internal/listset"
	"github.com/bogworks/mash/internal/policyapply"
	"github.com/bogworks/mash/internal/policydoc"
)

// showWidth is the longest line show prints (REQ-012: context lines are under 80 columns).
const showWidth = 79

// policyServerRecords is what the servers say about the account: which answer now, by the name each reports (the
// names the apply recorded), and the account JWT each applies (REQ-014).
type policyServerRecords struct {
	Answering map[string]bool
	// JWTs is the applied account JWT per server name; "" for a server that answered without one (it has not loaded the
	// account).
	JWTs map[string]string
}

// policyServersAnswering asks each server, through the system account, for the account record it applies
// ($SYS.REQ.SERVER.PING.ACCOUNTZ, policyapply.NATSCluster.AccountJWTs). A test replaces it. It fails when the system
// account credentials are not configured or the servers cannot be asked: show then says so and falls back on the
// ledger's last status.
var policyServersAnswering = func(ctx context.Context, cfg config.Config, env func(string) string, account string) (policyServerRecords, error) {
	nc, err := connectSys(cfg, "", env)
	if err != nil {
		return policyServerRecords{}, err
	}
	defer nc.Close()
	cl := policyapply.NATSCluster{Conn: nc, Inventory: len(strings.Split(cfg.URL, ","))}
	set, err := cl.Servers(ctx)
	if err != nil {
		return policyServerRecords{}, err
	}
	jwts, err := cl.AccountJWTs(ctx, account)
	if err != nil {
		return policyServerRecords{}, err
	}
	out := policyServerRecords{Answering: map[string]bool{}, JWTs: jwts}
	for _, n := range set.Names {
		out.Answering[n] = true
	}
	return out, nil
}

// policyShowServer is one server's row: the generation it holds, or, for a server that did not answer, the last one seen.
type policyShowServer struct {
	Server string `json:"server"`
	// Reachable is nil when the servers were not asked (no system account credentials): the generation is then the
	// one the last apply recorded.
	Reachable *bool   `json:"reachable"`
	Gen       *uint64 `json:"generation"`
	LastSeen  *uint64 `json:"last_seen_generation,omitempty"`
}

// policyShowEntry is a rule between groups or an exception between two endpoints, with the verbs it allows or denies.
type policyShowEntry struct {
	Kind  string   `json:"kind"`
	From  string   `json:"from"`
	To    string   `json:"to"`
	Reach string   `json:"reach"` // allowed or denied
	Verbs []string `json:"verbs"`
}

type policyShowSize struct {
	Bytes      int `json:"bytes"`
	LimitBytes int `json:"limit_bytes"`
	Endpoints  int `json:"endpoints"`
	Room       int `json:"room_endpoints"`
}

type policyShowWarning struct {
	Group     string   `json:"group"`
	Endpoints []string `json:"endpoints"`
}

type policyShowLatest struct {
	Generation uint64 `json:"generation"`
	State      string `json:"state"`
}

// policyShowJSON is the --json answer of show. Sizes are bytes. The detail fields are present only with --detail.
type policyShowJSON struct {
	Owner             string              `json:"owner"`
	InForce           bool                `json:"in_force"` // a generation is in force on every server
	Generation        uint64              `json:"generation"`
	PendingGeneration *uint64             `json:"pending_generation"`
	ServersOnTarget   int                 `json:"servers_on_generation"`
	ServersTotal      int                 `json:"servers_total"`
	ServersFrom       string              `json:"servers_from"`
	Servers           []policyShowServer  `json:"servers"`
	Defaults          map[string]string   `json:"defaults"`
	Rules             []policyShowEntry   `json:"rules"`
	Exceptions        []policyShowEntry   `json:"exceptions"`
	Size              *policyShowSize     `json:"size"`
	Warnings          []policyShowWarning `json:"warnings"`
	Endpoints         map[string][]string `json:"endpoints,omitempty"`
	Latest            *policyShowLatest   `json:"latest_attempt,omitempty"`
}

// ledgerCapture is the Reader of policydoc with a copy of what it read, so one read of the ledger feeds both
// policydoc.Show and the parts show needs beyond it (the list set itself and the pending record).
type ledgerCapture struct {
	*policyapply.KVLedger
	account    string
	ls         listset.ListSet
	pending    listset.Record
	hasPending bool
}

// Account is the account the ledger is for (policydoc.Reader).
func (c *ledgerCapture) Account() string { return c.account }

func (c *ledgerCapture) InForceViewAndStatus(ctx context.Context) (listset.Record, listset.ListSet, bool, listset.Record, bool, policyapply.Status, bool, error) {
	rec, ls, ok, pending, hasPending, st, statusOK, err := c.KVLedger.InForceViewAndStatus(ctx)
	c.ls, c.pending, c.hasPending = ls, pending, hasPending
	return rec, ls, ok, pending, hasPending, st, statusOK, err
}

// runPolicyShow is `mashctl policy show`: the policy in force, read from the account's ledger over the connection
// the admin credentials open, so mashctl may run on another machine than the servers. Exit 0 whenever the state could be
// read, partial or not; 1 when it could not; 2 for a wrong command line.
func runPolicyShow(args []string, g cliframe.Global, env func(string) string, lookup config.Lookup, stdout, stderr io.Writer) int {
	jsonOut, detail := g.JSON, g.Detail
	for _, a := range args {
		switch {
		case a == "-h" || a == "--help":
			fmt.Fprint(stdout, policyUsage)
			return 0
		case strings.HasPrefix(a, "-") && a != "-":
			return cliframe.Report(stdout, stderr, unknownFlag(a), jsonOut)
		default:
			return cliframe.Report(stdout, stderr, cliframe.Usagef("show takes no arguments").WithHint("mashctl policy show"), jsonOut)
		}
	}
	cfg, err := loadCtlConfig(env, lookup, true)
	if err != nil {
		return cliframe.Report(stdout, stderr, failErr(err), jsonOut)
	}
	bucket, err := policyapply.PolicyBucket(env(policyapply.PolicyBucketEnv), cfg.Owner)
	if err != nil {
		return cliframe.Report(stdout, stderr, cliframe.Failf("cannot read the policy state: %s", config.Clean(err.Error())).
			WithHint("export "+policyapply.PolicyBucketEnv+"=<prefix>_{owner}_policy"), jsonOut)
	}
	adm, ctx, closeAdmin, err := ctl.OpenAdminWith("mashctl policy", cfg, nats.NoReconnect(), nats.IgnoreDiscoveredServers(), nats.Timeout(statusDeadline))
	if err != nil {
		return cliframe.Report(stdout, stderr, cliframe.Failf("cannot read the policy state: %s", config.Clean(strings.TrimPrefix(err.Error(), "mashctl policy: "))), jsonOut)
	}
	defer closeAdmin()
	account, err := credsAccountKey(cfg.AdminCreds)
	if err != nil {
		return cliframe.Report(stdout, stderr, cliframe.Failf("cannot read the policy state: the admin credentials: %s", config.Clean(err.Error())), jsonOut)
	}
	js, err := jetstream.New(adm.Conn())
	if err != nil {
		return cliframe.Report(stdout, stderr, cliframe.Failf("cannot read the policy state: %s", config.Clean(err.Error())), jsonOut)
	}
	ledger, err := policyapply.NewKVLedger(ctx, js, account, policyapply.KVLedgerOptions{Bucket: bucket})
	if err != nil {
		return cliframe.Report(stdout, stderr, cliframe.Failf("cannot read the policy state: %s", config.Clean(err.Error())), jsonOut)
	}
	capt := &ledgerCapture{KVLedger: ledger, account: account}
	res, err := policydoc.Show(ctx, capt)
	if err != nil {
		return cliframe.Report(stdout, stderr, cliframe.Failf("cannot read the policy state: %s", config.Clean(err.Error())), jsonOut)
	}
	recs, probeErr := policyServersAnswering(ctx, cfg, env, account)
	var pendingJWT string
	if probeErr == nil && capt.hasPending {
		if pendingJWT, err = ledger.PendingJWT(); err != nil {
			return cliframe.Report(stdout, stderr, cliframe.Failf("cannot read the policy state: %s", config.Clean(err.Error())), jsonOut)
		}
	}
	var probed *policyServerRecords
	if probeErr == nil {
		probed = &recs
	}
	v, warns, err := buildPolicyShow(cfg, res, capt, probed, pendingJWT, detail)
	if err != nil {
		return cliframe.Report(stdout, stderr, cliframe.Failf("cannot read the policy state: %s", config.Clean(err.Error())), jsonOut)
	}
	v.ServersFrom = serversSource(cfg)
	if probeErr != nil && len(v.Servers) > 0 {
		warns = append(warns, "warning: the servers were not asked, so a silent one is not shown as such; the generations are those the last apply recorded")
	} else if probeErr != nil {
		warns = append(warns, "warning: the servers were not asked and the ledger records no server generations, so none are shown; this does not say the policy is not in force")
	}
	if jsonOut {
		writeJSON(stdout, v)
		for _, w := range warns {
			fmt.Fprintln(stderr, w)
		}
		return 0
	}
	fmt.Fprint(stdout, renderPolicyShow(v, detail))
	fmt.Fprintln(stderr, "info: asked the servers of "+v.ServersFrom)
	for _, w := range warns {
		fmt.Fprintln(stderr, w)
	}
	return 0
}

// serversSource says where the servers asked came from: "config.json", "--server", or the variable.
func serversSource(cfg config.Config) string {
	src := cfg.Source["servers"]
	switch {
	case strings.HasPrefix(src, "flag:"):
		return strings.TrimPrefix(src, "flag:")
	case src == "":
		return "config.json"
	}
	return src
}

// buildPolicyShow turns what the ledger holds into the view. recs is what the servers said when they were asked (nil
// when they were not: the generations are then those the last status recorded). pendingJWT is the account JWT pushed
// for the pending generation, when there is one. warns are the stderr lines, in order.
func buildPolicyShow(cfg config.Config, res policydoc.ShowResult, c *ledgerCapture, recs *policyServerRecords, pendingJWT string, detail bool) (policyShowJSON, []string, error) {
	h := res.Header
	v := policyShowJSON{Owner: cfg.Owner, Generation: h.InForceGeneration, Servers: []policyShowServer{}, Defaults: map[string]string{},
		Rules: []policyShowEntry{}, Exceptions: []policyShowEntry{}, Warnings: []policyShowWarning{}}
	target := h.InForceGeneration
	if c.hasPending && c.pending.Generation > target {
		p := c.pending.Generation
		v.PendingGeneration, target = &p, p
	}
	var comp *listset.Compiled
	if res.ListSetInForce {
		var err error
		if comp, err = listset.Compile(c.ls); err != nil {
			return v, nil, err
		}
	}
	lastSeen := map[string]*uint64{} // what the last status recorded, by server
	names := map[string]bool{}
	for _, s := range h.Servers {
		lastSeen[s.Server], names[s.Server] = s.Generation, true
	}
	var recGen map[string]*uint64
	if recs != nil {
		recGen = serverGenerations(recs, comp, h.InForceGeneration, v.PendingGeneration, pendingJWT)
		for n := range recs.Answering {
			names[n] = true
		}
		for n := range recs.JWTs {
			names[n] = true
		}
	}
	sorted := make([]string, 0, len(names))
	for n := range names {
		sorted = append(sorted, n)
	}
	sort.Strings(sorted)
	for _, n := range sorted {
		row := policyShowServer{Server: n}
		gen := lastSeen[n]
		if recs != nil {
			_, hasJWT := recs.JWTs[n]
			up := recs.Answering[n] || hasJWT
			row.Reachable = &up
			if up {
				gen = recGen[n] // what the server applies, not what the last status said
			}
		}
		if row.Reachable != nil && !*row.Reachable {
			row.LastSeen = gen
		} else {
			row.Gen = gen
		}
		v.Servers = append(v.Servers, row)
		if row.Gen != nil && *row.Gen == target && target != 0 {
			v.ServersOnTarget++
		}
	}
	v.ServersTotal = len(v.Servers)
	v.InForce = v.PendingGeneration == nil && h.InForceGeneration != 0 && v.ServersTotal > 0 && v.ServersOnTarget == v.ServersTotal
	if detail && h.Latest != nil {
		v.Latest = &policyShowLatest{Generation: h.Latest.Generation, State: h.Latest.State}
	}
	if !res.ListSetInForce {
		return v, nil, nil
	}
	v.Owner = res.View.Owner
	v.Defaults = map[string]string{"mail": "denied", "prompt": "denied", "status": "allowed", "heartbeat": "allowed"}
	v.Rules, v.Exceptions = policyShowEntries(res.View)
	sz, err := listset.MeasureEndpoints(comp, 0, 0)
	if err != nil {
		return v, nil, err
	}
	v.Size = &policyShowSize{Bytes: sz.AccountBytes, LimitBytes: sz.Limit, Endpoints: sz.Endpoints, Room: max(sz.Ceiling-sz.Endpoints, 0)}
	var warns []string
	var addrs []string
	groups := map[string][]string{}
	for _, s := range res.View.Senders {
		addrs = append(addrs, s.Sender)
		parts := strings.Split(s.Sender, ".")
		if len(parts) == 3 {
			groups[parts[1]] = append(groups[parts[1]], parts[2])
		}
	}
	for _, u := range listset.UncoveredGroups(fileOfView(res.View), addrs) {
		v.Warnings = append(v.Warnings, policyShowWarning{Group: u.Group, Endpoints: u.Endpoints})
		warns = append(warns, u.Warning())
		if detail {
			warns = append(warns, u.Detail()...)
		}
	}
	if detail {
		v.Endpoints = groups
	}
	return v, warns, nil
}

// serverGenerations maps the account JWT each server applies to a generation, the way the gate does: the JWT carries
// no marker, so it is matched against the candidates the ledger holds. The generation in force is a candidate built
// from its stored list set (policyapply.GenerationOf); the pending one is known by its pushed JWT, since the ledger
// keeps no list set for it. A server whose JWT is none of these, or that holds none, has no generation (nil).
func serverGenerations(recs *policyServerRecords, inForce *listset.Compiled, inForceGen uint64, pending *uint64, pendingJWT string) map[string]*uint64 {
	var pendingID string
	if pending != nil && pendingJWT != "" {
		if pc, err := jwt.DecodeAccountClaims(pendingJWT); err == nil {
			pendingID = pc.ID
		}
	}
	out := map[string]*uint64{}
	for n, tok := range recs.JWTs {
		if tok == "" {
			continue
		}
		claims, err := jwt.DecodeAccountClaims(tok)
		if err != nil {
			continue
		}
		var g uint64
		switch {
		case pendingID != "" && claims.ID == pendingID:
			g = *pending
		case inForce != nil:
			var ok bool
			if g, ok = policyapply.GenerationOf(tok, []policyapply.Candidate{{Generation: inForceGen, Compiled: inForce}}); !ok {
				continue
			}
		default:
			continue
		}
		out[n] = &g
	}
	return out
}

// groupRuleOne is one verb of one group rule with bare group names ("*" for every group).
type groupRuleOne struct {
	From, To string
	Verb     listset.Verb
	Effect   listset.RuleEffect
}

// collapseStarRules writes a file rule from "*" back as one rule. Lower expands it onto every group that has an
// endpoint and the list set keeps no marker of it, so a rule is taken as from "*" when a rule with the same To, verb
// and effect exists for every one of groups (two at least: with one group the two readings are the same rule). The
// expanded copies are dropped and one From "*" rule stands where the first was. A rule written out by hand for every
// group reads the same. Order is kept.
func collapseStarRules(rules []groupRuleOne, groups []string) []groupRuleOne {
	if len(groups) < 2 {
		return rules
	}
	type key struct {
		to     string
		verb   listset.Verb
		effect listset.RuleEffect
	}
	norm := func(e listset.RuleEffect) listset.RuleEffect {
		if e == "" {
			return listset.Allow
		}
		return e
	}
	from := map[key]map[string]bool{}
	for _, r := range rules {
		k := key{r.To, r.Verb, norm(r.Effect)}
		if from[k] == nil {
			from[k] = map[string]bool{}
		}
		from[k][r.From] = true
	}
	star := func(k key) bool {
		for _, g := range groups {
			if !from[k][g] {
				return false
			}
		}
		return true
	}
	var out []groupRuleOne
	done := map[key]bool{}
	for _, r := range rules {
		k := key{r.To, r.Verb, norm(r.Effect)}
		switch {
		case r.From == "*" || !star(k):
			out = append(out, r)
		case !done[k]:
			done[k] = true
			out = append(out, groupRuleOne{From: "*", To: r.To, Verb: r.Verb, Effect: r.Effect})
		}
	}
	return out
}

// groupsOfSenders is the groups of the sender addresses (owner.group.name), sorted and without repeats.
func groupsOfSenders(senders []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range senders {
		if parts := strings.Split(s, "."); len(parts) == 3 && !seen[parts[1]] {
			seen[parts[1]] = true
			out = append(out, parts[1])
		}
	}
	sort.Strings(out)
	return out
}

// fileOfView is the group file the list set in force says, enough for the coverage check: its rules with bare group
// names, and its exceptions.
func fileOfView(view *listset.View) listset.GroupFile {
	g := listset.GroupFile{Owner: view.Owner}
	bare := func(s string) string { return strings.TrimPrefix(s, view.Owner+".") }
	for _, r := range view.Rules {
		g.Rules = append(g.Rules, listset.FileRule{Verbs: []listset.Verb{r.Verb}, From: bare(r.From), To: bare(r.To), Effect: r.Effect})
	}
	for _, s := range view.Senders {
		for _, t := range s.Allow {
			g.Exceptions = append(g.Exceptions, listset.FileException{From: s.Sender, To: t, Effect: listset.ExceptionAllow})
		}
		for _, t := range s.Deny {
			g.Exceptions = append(g.Exceptions, listset.FileException{From: s.Sender, To: t, Effect: listset.ExceptionDeny})
		}
	}
	return g
}

// policyShowEntries is the rules (bare group names) and the exceptions of the view, one entry per pair and effect with its
// verbs. An allow of status or heartbeat is the default and is not an entry.
func policyShowEntries(view *listset.View) (rules, exceptions []policyShowEntry) {
	rules, exceptions = []policyShowEntry{}, []policyShowEntry{}
	type key struct{ from, to, effect string }
	verbs := map[key][]string{}
	var order []key
	var one []groupRuleOne
	for _, r := range view.Rules {
		if r.Effect != listset.Deny && r.Verb != listset.Mail && r.Verb != listset.Prompt {
			continue // an allow of status or heartbeat is the default
		}
		one = append(one, groupRuleOne{strings.TrimPrefix(r.From, view.Owner+"."), strings.TrimPrefix(r.To, view.Owner+"."), r.Verb, r.Effect})
	}
	var addrs []string
	for _, s := range view.Senders {
		addrs = append(addrs, s.Sender)
	}
	for _, r := range collapseStarRules(one, groupsOfSenders(addrs)) {
		eff := "allowed"
		if r.Effect == listset.Deny {
			eff = "denied"
		}
		k := key{r.From, r.To, eff}
		if _, ok := verbs[k]; !ok {
			order = append(order, k)
		}
		verbs[k] = append(verbs[k], string(r.Verb))
	}
	sort.SliceStable(order, func(i, j int) bool {
		a, b := order[i], order[j]
		if a.from != b.from {
			return a.from < b.from
		}
		if a.to != b.to {
			return a.to < b.to
		}
		return a.effect < b.effect
	})
	for _, k := range order {
		rules = append(rules, policyShowEntry{Kind: "rule", From: k.from, To: k.to, Reach: k.effect, Verbs: verbs[k]})
	}
	for _, s := range view.Senders {
		for _, t := range s.Allow {
			exceptions = append(exceptions, policyShowEntry{Kind: "exception", From: s.Sender, To: t, Reach: "allowed", Verbs: []string{"mail", "prompt"}})
		}
		for _, t := range s.Deny {
			exceptions = append(exceptions, policyShowEntry{Kind: "exception", From: s.Sender, To: t, Reach: "denied", Verbs: []string{"mail", "prompt"}})
		}
	}
	return rules, exceptions
}

// headline is the first line, built from the same numbers as the server table.
func (v policyShowJSON) headline() string {
	n := count(v.ServersTotal, "server")
	switch {
	case v.PendingGeneration != nil:
		was := "nothing was in force"
		if v.Generation != 0 {
			was = fmt.Sprintf("was generation %d", v.Generation)
		}
		return fmt.Sprintf("policy for owner %s: generation %d pending, on %d of %s (%s)", v.Owner, *v.PendingGeneration, v.ServersOnTarget, n, was)
	case v.Generation == 0:
		return fmt.Sprintf("no policy in force for owner %s", v.Owner)
	case v.ServersTotal == 0:
		return fmt.Sprintf("policy for owner %s: generation %d; no server generations are recorded", v.Owner, v.Generation)
	case v.InForce:
		return fmt.Sprintf("policy for owner %s: generation %d, in force on %d of %s", v.Owner, v.Generation, v.ServersTotal, n)
	}
	return fmt.Sprintf("policy for owner %s: generation %d, on %d of %s; not in force on every server", v.Owner, v.Generation, v.ServersOnTarget, n)
}

// renderPolicyShow is the plain text of the view; every line is under 80 columns.
func renderPolicyShow(v policyShowJSON, detail bool) string {
	var b strings.Builder
	line := func(s string) { b.WriteString(wrapLine(s) + "\n") }
	b.WriteString(v.headline() + "\n") // a headline is one line, however long (REQ-012)
	if v.Generation == 0 && v.PendingGeneration == nil && len(v.Servers) == 0 {
		return b.String()
	}
	for _, s := range v.Servers {
		line("  " + serverText(s, v))
	}
	if v.Size == nil {
		return b.String()
	}
	line("defaults: mail and prompt denied unless allowed")
	line("          status and heartbeat allowed unless a rule denies them")
	entries := append(append([]policyShowEntry{}, v.Rules...), v.Exceptions...)
	w := 0
	for _, e := range entries {
		w = max(w, len(e.From)+len(" -> ")+len(e.To))
	}
	for _, e := range entries {
		pair := e.From + " -> " + e.To
		verb := "allows"
		if e.Reach == "denied" {
			verb = "denies"
		}
		text := verb + " " + strings.Join(e.Verbs, ", ")
		if full := fmt.Sprintf("  %-10s %-*s   %s", e.Kind, w, pair, text); len(full) <= showWidth {
			b.WriteString(full + "\n")
			continue
		}
		line(fmt.Sprintf("  %-10s %s", e.Kind, pair))
		line("             " + text)
	}
	line(fmt.Sprintf("size: %s KiB of %s KiB; room for about %s more endpoints", thousands((v.Size.Bytes+1023)/1024), thousands(v.Size.LimitBytes/1024), thousands(v.Size.Room)))
	if detail {
		if v.Latest != nil {
			line(fmt.Sprintf("latest attempt: generation %d, %s", v.Latest.Generation, v.Latest.State))
		}
		groups := make([]string, 0, len(v.Endpoints))
		for gname := range v.Endpoints {
			groups = append(groups, gname)
		}
		sort.Strings(groups)
		line(fmt.Sprintf("endpoints: %d in %s", v.Size.Endpoints, count(len(groups), "group")))
		for _, gname := range groups {
			names := append([]string{}, v.Endpoints[gname]...)
			sort.Strings(names)
			line("  " + gname + ": " + strings.Join(names, ", "))
		}
	}
	return b.String()
}

// serverText is one row of the table: the generation the server holds, or the last seen of one that did not answer.
func serverText(s policyShowServer, v policyShowJSON) string {
	gen := func(g *uint64) string {
		if g == nil {
			return "unknown"
		}
		return strconv.FormatUint(*g, 10)
	}
	name := maskURL(s.Server)
	switch {
	case s.Reachable != nil && !*s.Reachable && s.LastSeen == nil:
		return name + "  unreachable (no generation seen)"
	case s.Reachable != nil && !*s.Reachable:
		return fmt.Sprintf("%s  unreachable (last seen at generation %s)", name, gen(s.LastSeen))
	case s.Gen == nil:
		return name + "  generation unknown"
	case v.PendingGeneration != nil && *s.Gen == *v.PendingGeneration:
		return fmt.Sprintf("%s  generation %d  enforces the new rules", name, *s.Gen)
	case v.PendingGeneration != nil:
		return fmt.Sprintf("%s  generation %d  still enforces the older rules", name, *s.Gen)
	}
	return fmt.Sprintf("%s  generation %d", name, *s.Gen)
}

// wrapLine breaks a line longer than showWidth at a space, the rest indented under it.
func wrapLine(s string) string {
	var out []string
	for len(s) > showWidth {
		i := strings.LastIndex(s[:showWidth], " ")
		if i <= 0 {
			break
		}
		out = append(out, s[:i])
		s = "    " + strings.TrimLeft(s[i:], " ")
	}
	return strings.Join(append(out, s), "\n")
}

// thousands writes n with commas: 1,024.
func thousands(n int) string {
	s := strconv.Itoa(n)
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return s
}
