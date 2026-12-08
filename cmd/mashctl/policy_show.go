//go:build policy

package main

import (
	"context"
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"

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

// policyServersAnswering asks the system account which servers answer now, by the name each reports (the names the
// apply recorded). A test replaces it. It fails when the system account credentials are not configured: show then
// says the servers were not asked.
var policyServersAnswering = func(ctx context.Context, cfg config.Config, env func(string) string) (map[string]bool, error) {
	nc, err := connectSys(cfg, "", env)
	if err != nil {
		return nil, err
	}
	defer nc.Close()
	set, err := policyapply.NATSCluster{Conn: nc, Inventory: len(strings.Split(cfg.URL, ","))}.Servers(ctx)
	if err != nil {
		return nil, err
	}
	out := map[string]bool{}
	for _, n := range set.Names {
		out[n] = true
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
	answering, probeErr := policyServersAnswering(ctx, cfg, env)
	v, warns, err := buildPolicyShow(cfg, res, capt, answering, probeErr == nil, detail)
	if err != nil {
		return cliframe.Report(stdout, stderr, cliframe.Failf("cannot read the policy state: %s", config.Clean(err.Error())), jsonOut)
	}
	v.ServersFrom = serversSource(cfg)
	if probeErr != nil && len(v.Servers) > 0 {
		warns = append(warns, "warning: the servers were not asked, so a silent one is not shown as such; the generations are those the last apply recorded")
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

// buildPolicyShow turns what the ledger holds into the view. answering is the set of server names that answered
// (valid when probed). warns are the stderr lines, in order.
func buildPolicyShow(cfg config.Config, res policydoc.ShowResult, c *ledgerCapture, answering map[string]bool, probed, detail bool) (policyShowJSON, []string, error) {
	h := res.Header
	v := policyShowJSON{Owner: cfg.Owner, Generation: h.InForceGeneration, Servers: []policyShowServer{}, Defaults: map[string]string{},
		Rules: []policyShowEntry{}, Exceptions: []policyShowEntry{}, Warnings: []policyShowWarning{}}
	target := h.InForceGeneration
	if c.hasPending && c.pending.Generation > target {
		p := c.pending.Generation
		v.PendingGeneration, target = &p, p
	}
	for _, s := range h.Servers {
		row := policyShowServer{Server: s.Server}
		if probed {
			up := answering[s.Server]
			row.Reachable = &up
		}
		if probed && !answering[s.Server] {
			row.LastSeen = s.Generation
		} else {
			row.Gen = s.Generation
		}
		v.Servers = append(v.Servers, row)
		if probed && !answering[s.Server] {
			continue
		}
		if s.Generation != nil && *s.Generation == target && target != 0 {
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
	comp, err := listset.Compile(c.ls)
	if err != nil {
		return v, nil, err
	}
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
	for _, r := range view.Rules {
		eff := "allowed"
		if r.Effect == listset.Deny {
			eff = "denied"
		} else if r.Verb != listset.Mail && r.Verb != listset.Prompt {
			continue
		}
		k := key{strings.TrimPrefix(r.From, view.Owner+"."), strings.TrimPrefix(r.To, view.Owner+"."), eff}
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
