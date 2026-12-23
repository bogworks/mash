//go:build policy

package main

import (
	"errors"
	"fmt"
	"io"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/nats-io/jwt/v2"

	"github.com/bogworks/mash/internal/cliframe"
	"github.com/bogworks/mash/internal/config"
	"github.com/bogworks/mash/internal/echo"
	"github.com/bogworks/mash/internal/listset"
	"github.com/bogworks/mash/internal/natsauth"
	"github.com/bogworks/mash/internal/policy/engine"
	"github.com/bogworks/mash/internal/policycheck"
	"github.com/bogworks/mash/internal/policycutoff"
	"github.com/bogworks/mash/internal/policylookback"
	"github.com/bogworks/mash/internal/policyserve"
	"github.com/bogworks/mash/internal/sap"
)

// planChange is one entry of the file that is added, changed or removed against the policy in force.
type planChange struct {
	Action string   `json:"action"` // add, change or remove
	Kind   string   `json:"kind"`   // rule or exception
	From   string   `json:"from"`
	To     string   `json:"to"`
	Reach  string   `json:"reach"` // allowed or denied
	Verbs  []string `json:"verbs"`
	Was    []string `json:"was_verbs,omitempty"` // for a change: the verbs of the entry in force
	// Line, Col and Note place an added or changed entry in the file: where it starts and why it is there. A removed
	// entry is not in the file, so it has none.
	Line int    `json:"line,omitempty"`
	Col  int    `json:"col,omitempty"`
	Note string `json:"note,omitempty"`
}

// planReach is the pairs that gain or lose one verb, for one group pair (or for one pair of endpoints).
type planReach struct {
	From  string `json:"from"`
	To    string `json:"to"`
	Verb  string `json:"verb"`
	Pairs int    `json:"pairs"`
	Of    int    `json:"of_pairs,omitempty"` // every pair the two groups hold, when the pairs are some of them
}

type planCutoff struct {
	From     string `json:"from"`
	To       string `json:"to"`
	Messages int    `json:"messages"`
	Reason   string `json:"reason"`
}

type planSummary struct {
	Add        int `json:"add"`
	Change     int `json:"change"`
	Remove     int `json:"remove"`
	PairsGain  int `json:"pairs_gain"`
	PairsLose  int `json:"pairs_lose"`
	Reconnects int `json:"reconnects"`
}

// policyPlanServersJSON is the --json answer of plan against the servers. Sizes are bytes. The field names are
// provisional until REQ-012 is ratified. Changed is always false: plan changes nothing.
type policyPlanServersJSON struct {
	File               string             `json:"file"`
	Valid              bool               `json:"valid"`
	Offline            bool               `json:"offline"`
	Compared           bool               `json:"compared_with_servers"`
	Owner              string             `json:"owner"`
	GenerationInForce  uint64             `json:"generation_in_force"` // 0: no policy is in force
	GenerationNext     uint64             `json:"generation_next"`
	ServersFrom        string             `json:"servers_from"`
	ServersAsked       bool               `json:"servers_asked"`
	ServersInForce     bool               `json:"in_force_on_every_server"`
	Servers            []policyShowServer `json:"servers"`
	Different          bool               `json:"different"` // the file differs from what is in force
	Changes            []planChange       `json:"changes"`
	ReachGained        []planReach        `json:"reach_gained"`
	ReachLost          []planReach        `json:"reach_lost"`
	Cutoffs            []planCutoff       `json:"cutoffs"`
	ApplyWillStop      bool               `json:"apply_will_stop"`
	Reconnects         []planReconnect    `json:"reconnects"`
	Size               *policyShowSize    `json:"size"`
	Warnings           []string           `json:"warnings"`
	Unbound            []string           `json:"unbound,omitempty"` // endpoints issued before the policy that it does not bind
	Summary            planSummary        `json:"summary"`
	Changed            bool               `json:"changed"`
	LookBackIncomplete bool               `json:"look_back_incomplete"`
}

// planReconnect is one group's endpoints whose template changes, and so reconnect once.
type planReconnect struct {
	Group     string   `json:"group"`
	Endpoints []string `json:"endpoints"`
}

// planAgainstServers is plan FILE without --offline, for a file that checked clean: what applying it would change
// against the policy in force, read from the ledger the admin credentials open. It writes nothing. Exit 0 when there
// is a plan to show (with nothing different, with changes, and when apply would stop), 1 when no plan can be made.
func planAgainstServers(file string, res policycheck.Result, low *policycheck.Lowering, g cliframe.Global, env func(string) string, lookup config.Lookup, stdout, stderr io.Writer) int {
	return planServers(file, res, low, g, env, lookup, stdout, stderr, nil)
}

// policyLookBack reads the stored mail of the receivers; a test replaces it.
var policyLookBack = policylookback.Read

// planGoOn is what planServers returns to `apply` when the plan is printed and apply goes on: no exit code.
const planGoOn = -1

// applyRun carries what `apply` takes from the plan it prints (policy_apply.go): the lowered file, the account the
// plan was made against, the pending generation and the mail the file would cut off. A nil *applyRun is `plan`.
type applyRun struct {
	dry         bool // --dry-run: the plan prints as plan does, its stop warnings and last line included
	cfg         config.Config
	next        listset.ListSet
	inForceGen  uint64
	pendingGen  uint64 // 0: none pending
	pendingSame bool   // the pending generation holds this file's content
	different   bool
	cuts        []policycutoff.Cut
	incomplete  bool                   // the look-back could not read all stored mail
	warnings    []string               // the plan's warnings, for --json
	unbound     []string               // the endpoints the policy does not bind, for --json
	planJSON    *policyPlanServersJSON // dry-run with --json: the plan, not written yet
	state       *policyState           // the ledger apply already read for --expect-generation; apply closes it
	loc         *entryLocator          // where the file's entries are, for the cutoff hints
}

// planBaseRecord is the account JWT apply would build on: the one the servers that have loaded the account agree on, or
// after a partial apply the pending one. Another tenant may have changed its revocations since the ledger's was
// committed (#2739). Where the servers were not all asked, one gave no answer about its record, or they do not agree,
// it is the ledger's.
func planBaseRecord(probed *policyServerRecords, jwts appliedJWTs) string {
	if probed == nil || !probed.Complete {
		return jwts.InForce
	}
	held := map[string]bool{}
	for _, sv := range probed.Servers {
		if sv.JWT != "" {
			held[sv.JWT] = true
		} else if !sv.NotLoaded {
			return jwts.InForce
		}
	}
	if len(held) == 1 {
		for tok := range held {
			return tok
		}
	}
	if len(held) == 2 && held[jwts.InForce] && held[jwts.Pending] {
		return jwts.Pending
	}
	return jwts.InForce
}

// openPlanState reads the state of the policy the way plan does: the generation in force, the pending one and the
// servers' answers. `apply` reads it first when --expect-generation is given (ADR 0232), and plans from the same state.
func openPlanState(file string, env func(string) string, lookup config.Lookup) (*policyState, error) {
	offlineHint := "to see what it compiles to: mashctl policy plan " + echo.Path(config.Clean(file)) + " --offline"
	return openPolicyState(env, lookup, func(cfg config.Config, err error) error {
		if !errors.As(err, new(*natsauth.ServerSilentError)) {
			if f := serverFailErr(err); f != nil { // refused or unreadable admin credentials read as in every verb
				return f
			}
			return cliframe.Failf("cannot read the policy state: %s", config.Clean(strings.TrimPrefix(err.Error(), "mashctl policy: ")))
		}
		return cliframe.Failf("no server reachable for %s: tried %s\n  servers from %s", cfg.Owner, triedServers(cfg), serversSource(cfg)).
			WithHint(offlineHint)
	})
}

// planServers is planAgainstServers for plan (ap nil) and for apply (ap set). For apply it prints the plan without its
// last line and without the stop warnings (apply says them as `not applied:`), writes no JSON, and returns planGoOn.
// A plan that is refused is printed as plan prints it, with its exit code: apply stops there.
func planServers(file string, res policycheck.Result, low *policycheck.Lowering, g cliframe.Global, env func(string) string, lookup config.Lookup, stdout, stderr io.Writer, ap *applyRun) int {
	jsonOut, detail := g.JSON, g.Detail
	offlineHint := "to see what it compiles to: mashctl policy plan " + echo.Path(config.Clean(file)) + " --offline"
	var st *policyState
	if ap != nil && ap.state != nil {
		st = ap.state // apply read the ledger first, for --expect-generation; it closes it
	} else {
		var err error
		if st, err = openPlanState(file, env, lookup); err != nil {
			return cliframe.ReportFold(stdout, stderr, err, jsonOut)
		}
		defer st.close()
	}
	cfg := st.cfg

	// The endpoints the account has, from its directory: the file is lowered against these, as apply will.
	recs, bad, err := st.adm.List(st.ctx)
	if err != nil {
		return cliframe.ReportFold(stdout, stderr, cliframe.Failf("cannot read the endpoints: %s", config.Clean(err.Error())), jsonOut)
	}
	var warns []string // the text after "warning: ", in order
	var addrs []string
	var receivers []sap.Address
	for _, r := range recs {
		if r.Owner != cfg.Owner {
			continue
		}
		if a, err := r.Address(); err == nil {
			addrs = append(addrs, a.String())
			receivers = append(receivers, a)
		}
	}
	for _, b := range bad {
		warns = append(warns, fmt.Sprintf("skipping directory record %s: %s", config.Clean(b.Key), config.Clean(b.Error)))
	}
	next, _, err := listset.LowerWithNotes(low.File, addrs)
	if err != nil {
		return cliframe.ReportFold(stdout, stderr, cliframe.Failf("%s does not fit the endpoints of owner %s: %s", echo.Path(config.Clean(file)), cfg.Owner, config.Clean(problemText(err))).
			WithHint(offlineHint), jsonOut)
	}
	nextC, err := listset.Compile(next)
	if err != nil {
		return cliframe.ReportFold(stdout, stderr, cliframe.Failf("cannot compile %s: %s", echo.Path(config.Clean(file)), config.Clean(err.Error())), jsonOut)
	}

	inForceGen := st.res.Header.InForceGeneration
	var inForce *listset.ListSet
	if st.res.ListSetInForce {
		inForce = &st.capt.ls
	}
	// The size check runs against the limits the servers report, as the engine's does; only when the servers were
	// not asked, or did not all report, are the nats-server defaults used, and the plan says so.
	limits, limitsWarn := planLimits(st)
	warns = append(warns, limitsWarn...)
	acctLimit := accountLimit(limits)
	// The revocations the account JWT carries now: apply counts them in its size check, so the plan does too.
	revs := 0
	if base := planBaseRecord(st.probed, st.jwts); base != "" {
		if c, err := jwt.DecodeAccountClaims(base); err == nil {
			revs = len(c.Revocations)
		}
	}
	var prevC *listset.Compiled
	if inForce != nil {
		if prevC, err = listset.Compile(*inForce); err != nil {
			return cliframe.ReportFold(stdout, stderr, cliframe.Failf("cannot read the policy in force: %s", config.Clean(err.Error())), jsonOut)
		}
	}
	// A file with the content in force is not a change: apply proves the generation again and writes no JWT
	// (REQ-011), so no size limit applies to it, even one that has fallen below the estimate since (#2363).
	unchanged := prevC != nil && listset.DigestCompiled(prevC) == listset.DigestCompiled(nextC)
	var plan listset.Plan
	if unchanged {
		plan = listset.DryRunUnchanged(inForce, next)
	} else {
		// the size check counts the revocations in force, once
		plan = listset.DryRunRevoking(inForce, next, limits, revs)
	}
	loc := newEntryLocator(low)
	if ap != nil {
		ap.cfg, ap.next, ap.inForceGen, ap.loc = cfg, next, inForceGen, loc
	}
	if !plan.Refused {
		// The two checks apply makes before it pushes anything, with the revocations and the inboxes as they are
		// now. A file with the content in force is not a change: apply proves the generation again and writes no
		// JWT (REQ-011), so the checks do not apply to it; the test is apply's own.
		if !unchanged {
			refs, err := policyserve.FailClosed(st.ctx, prevC, nextC, st.adm, true)
			if err != nil {
				return cliframe.ReportFold(stdout, stderr, cliframe.Failf("%s", config.Clean(err.Error())), jsonOut)
			}
			plan.Refusals = append(plan.Refusals, refs...)
			plan.Refused = len(plan.Refusals) > 0
		}
	}
	if plan.Refused {
		return planRefused(file, cfg.Owner, plan, nextC, acctLimit, revs, jsonOut, stdout, stderr, ap, warns)
	}

	// What is different: the entries, the reach they give, and the templates that change.
	var oldRules, oldExc []policyShowEntry
	if st.res.View != nil {
		oldRules, oldExc = policyShowEntries(st.res.View)
	}
	nv, err := listset.Show(next, nextC, inForceGen+1)
	if err != nil {
		return cliframe.ReportFold(stdout, stderr, cliframe.Failf("cannot read the plan: %s", config.Clean(err.Error())), jsonOut)
	}
	newRules, newExc := policyShowEntries(&nv)
	changes := diffEntries(append(oldRules, oldExc...), append(newRules, newExc...))
	loc.place(changes)
	gained, lost := reachLines(plan.Receivers, inForce != nil, groupSizes(addrs, inForce))
	if inForce == nil {
		// Nothing in force: every same-owner pair is open for every verb today (the 0.5.x baseline, REQ-006), so a
		// first policy only takes reach away, and the first apply changes every endpoint's template.
		var err error
		if lost, err = firstPolicyLost(nextC, addrs); err != nil {
			return cliframe.ReportFold(stdout, stderr, cliframe.Failf("cannot read the plan: %s", config.Clean(err.Error())), jsonOut)
		}
		gained = []planReach{} // the file cannot grant more than open
	}
	reconnects := reconnectGroups(plan.Endpoints, inForce == nil)

	v, _, err := buildPolicyShow(cfg, st.res, st.capt, st.probed, st.jwts, false)
	if err != nil {
		return cliframe.ReportFold(stdout, stderr, cliframe.Failf("cannot read the policy state: %s", config.Clean(err.Error())), jsonOut)
	}
	v.ServersFrom = serversSource(cfg)

	// The size of the account JWT the plan would write, with the revocations counted above.
	es, err := listset.MeasureEndpoints(nextC, revs, acctLimit)
	if err != nil {
		return cliframe.ReportFold(stdout, stderr, cliframe.Failf("cannot measure the account: %s", config.Clean(err.Error())), jsonOut)
	}

	// Mail that would be cut off: the look-back reads the stored mail of the receivers.
	look, lerr := policyLookBack(st.ctx, st.adm, receivers, time.Now())
	var cuts []policycutoff.Cut
	var stop []string
	if lerr != nil {
		warns = append(warns, "look-back incomplete: "+config.Clean(lerr.Error()))
	} else if cuts, err = policycutoff.Compute(next, nextC, look); err != nil {
		return cliframe.ReportFold(stdout, stderr, cliframe.Failf("cannot read the plan: %s", config.Clean(err.Error())), jsonOut)
	} else if cuts, err = cutsFromInForce(cuts, inForce); err != nil {
		return cliframe.ReportFold(stdout, stderr, cliframe.Failf("cannot read the policy in force: %s", config.Clean(err.Error())), jsonOut)
	}
	for _, w := range policycutoff.IncompleteWarnings(look) {
		warns = append(warns, config.Clean(strings.TrimPrefix(w, "warning: ")))
	}
	incomplete := lerr != nil || len(look.Unreadable) > 0 || look.Capped
	cleanFile := echo.Path(config.Clean(file))
	var cutHints []string
	if len(cuts) > 0 {
		n := count(len(cuts), "pair")
		stop = append(stop, fmt.Sprintf("apply will stop: %s mailed in the last 7 days and would lose mail", n))
		for _, l := range policycutoff.Lines(cuts) {
			stop = append(stop, "  "+l)
		}
		cutHints = cutoffHints(cleanFile, cuts, next, loc)
	}

	// The comparison apply makes: a file that compiles to the policy in force is proven in force and applies nothing.
	var inForceC *listset.Compiled
	if inForce != nil {
		if inForceC, err = listset.Compile(*inForce); err != nil {
			return cliframe.ReportFold(stdout, stderr, cliframe.Failf("cannot read the policy in force: %s", config.Clean(err.Error())), jsonOut)
		}
	}
	sameAsInForce := listset.DigestCompiled(inForceC) == listset.DigestCompiled(nextC)

	// Whether apply would be stopped by a pending generation made from another file. Apply proves an identical file in
	// force before it looks at a pending generation, so only a file that differs is stopped.
	pendingOther := false
	if c := st.capt; c.hasPending && c.pending.Generation == inForceGen+1 {
		same := c.pending.Content == pendingDigest(next, inForceGen)
		if ap != nil {
			ap.pendingGen, ap.pendingSame = c.pending.Generation, same
		}
		if !sameAsInForce && !same {
			pendingOther = true
			if ap == nil {
				stop = append(stop, fmt.Sprintf("apply will stop: generation %d is pending from another file", c.pending.Generation))
				cutHints = append(cutHints, "hint: finish it first: mashctl policy apply --finish")
			}
		}
	}

	for _, u := range listset.UncoveredGroups(low.File, addrs) {
		warns = append(warns, strings.TrimPrefix(u.Warning(), "warning: "))
		if detail {
			warns = append(warns, u.Detail()...)
		}
	}
	if w, ok := es.FullWarning(cfg.Owner); ok {
		warns = append(warns, strings.TrimPrefix(w, "warning: "))
	}
	unbound, uerr := engine.Unbound(st.ctx, newUnboundSource(st), cfg.Owner)
	var unboundRows []string // the names and the hint: text only, JSON has the unbound field
	if uerr != nil {
		warns = append(warns, unboundCouldNot(uerr))
	} else if ul := unboundWarning(unbound, detail, false, false); len(ul) > 0 {
		warns = append(warns, ul...)
		unboundRows = ul[1:]
	}
	warns = append(warns, serverWarnings(v, st.probeErr, st.probed, inForceGen)...)

	sum := planSummary{}
	for _, c := range changes {
		switch c.Action {
		case "add":
			sum.Add++
		case "change":
			sum.Change++
		case "remove":
			sum.Remove++
		}
	}
	for _, r := range gained {
		sum.PairsGain += r.Pairs
	}
	for _, r := range lost {
		sum.PairsLose += r.Pairs
	}
	for _, r := range reconnects {
		sum.Reconnects += len(r.Endpoints)
	}
	// A different compiled policy is a difference even when no entry, reach or reconnect shows it (an endpoint added
	// after the first policy): it is the comparison apply makes.
	different := len(changes) > 0 || len(gained) > 0 || len(lost) > 0 || len(reconnects) > 0 || !sameAsInForce
	showStop := ap == nil || ap.dry
	if ap != nil {
		ap.different, ap.cuts, ap.incomplete = different, cuts, incomplete
	}

	if jsonOut {
		out := policyPlanServersJSON{File: echo.Path(file), Valid: true, Compared: true, Owner: cfg.Owner,
			GenerationInForce: inForceGen, GenerationNext: inForceGen + 1, ServersFrom: v.ServersFrom, ServersAsked: v.ServersAsked,
			ServersInForce: v.InForce, Servers: v.Servers, Different: different, Changes: changes, ReachGained: gained,
			ReachLost: lost, Cutoffs: []planCutoff{}, ApplyWillStop: len(cuts) > 0 || pendingOther, Reconnects: reconnects,
			Size:     &policyShowSize{Bytes: es.AccountBytes, LimitBytes: es.Limit, Endpoints: es.Endpoints, Room: es.Room(), Estimate: true},
			Warnings: []string{}, Summary: sum, LookBackIncomplete: incomplete}
		for _, c := range cuts {
			out.Cutoffs = append(out.Cutoffs, planCutoff{From: c.From.String(), To: c.To.String(), Messages: c.Count, Reason: c.Reason})
		}
		for _, d := range res.Diags {
			if d.Severity == policycheck.Warning || (detail && d.Severity == policycheck.Info) {
				out.Warnings = append(out.Warnings, d.Headline())
			}
		}
		if showStop {
			out.Warnings = append(out.Warnings, stop...)
		}
		for _, w := range warns {
			if !slices.Contains(unboundRows, w) {
				out.Warnings = append(out.Warnings, w)
			}
		}
		out.Unbound = unbound
		if ap != nil {
			ap.unbound = unbound
			ap.warnings = out.Warnings
			ap.planJSON = &out
			return planGoOn
		}
		writeJSON(stdout, out)
		return 0
	}

	for _, l := range res.Lines(detail) {
		fmt.Fprintln(stderr, l)
	}
	if inForce == nil {
		fmt.Fprintln(stderr, "info: nothing in force: every pair is open today; planned against that, so the plan shows the reach the file takes away")
	}
	for _, l := range stop {
		if !showStop {
			break
		}
		if strings.HasPrefix(l, " ") {
			fmt.Fprintln(stderr, wrapLine(l))
			continue
		}
		fmt.Fprintln(stderr, "warning: "+l)
	}
	for _, h := range cutHints {
		if showStop {
			fmt.Fprintln(stderr, h)
		}
	}
	for _, w := range warns {
		if strings.HasPrefix(w, " ") || strings.HasPrefix(w, "in ") || strings.HasPrefix(w, "hint: ") {
			fmt.Fprintln(stderr, w)
			continue
		}
		if strings.HasPrefix(w, unboundCouldNotHead) {
			fmt.Fprintln(stderr, unboundCouldNotLine(w))
			continue
		}
		fmt.Fprintln(stderr, "warning: "+w)
	}

	if inForceGen == 0 {
		fmt.Fprintf(stdout, "plan for owner %s: nothing in force; this would be generation 1\n", cfg.Owner)
	} else {
		fmt.Fprintf(stdout, "plan for owner %s: generation %d in force; this would be generation %d\n", cfg.Owner, inForceGen, inForceGen+1)
	}
	if urls := serverURLs(cfg); len(urls) > 0 {
		fmt.Fprintln(stdout, wrapLine("servers: "+strings.Join(urls, ", ")+" (from "+v.ServersFrom+")"))
	}
	for _, c := range changes {
		for _, l := range changeLines(c, cleanFile) {
			fmt.Fprintln(stdout, l)
		}
	}
	for _, r := range gained {
		fmt.Fprintln(stdout, wrapLine("reach gained: "+reachText(r)))
	}
	for _, r := range lost {
		fmt.Fprintln(stdout, wrapLine("reach lost:   "+reachText(r)))
	}
	if n := sum.Reconnects; n > 0 {
		var per []string
		for _, r := range reconnects {
			per = append(per, fmt.Sprintf("%s: %d", r.Group, len(r.Endpoints)))
		}
		fmt.Fprintln(stdout, wrapLine(fmt.Sprintf("reconnects: %s get new rules (%s)", count(n, "endpoint"), strings.Join(per, ", "))))
		fmt.Fprintln(stdout, "  each reconnects once by itself; stored mail is kept")
		if detail {
			for _, r := range reconnects {
				fmt.Fprintln(stdout, wrapLine("  "+r.Group+": "+strings.Join(r.Endpoints, ", ")))
			}
			fmt.Fprintln(stdout, "  a send at the moment of a reconnect may end as delivery unknown;")
			fmt.Fprintln(stdout, "  sending it again with the same id does not deliver it twice")
		}
	}
	fmt.Fprintln(stdout, wrapLine(es.SizeLine()))
	if different {
		fmt.Fprintf(stdout, "plan: %d to add, %d to change, %d to remove; %s gain reach, %d lose it\n",
			sum.Add, sum.Change, sum.Remove, count(sum.PairsGain, "pair"), sum.PairsLose)
	} else if inForceGen == 0 {
		fmt.Fprintf(stdout, "plan: nothing to change; %s compiles to no rule and no exception\n", cleanFile)
	} else {
		fmt.Fprintf(stdout, "plan: nothing differs; generation %d in force matches %s\n", inForceGen, cleanFile)
	}
	if ap != nil {
		return planGoOn
	}
	fmt.Fprintln(stdout, planLastLine)
	return 0
}

// planRefused prints a plan the engine refuses: the account is over its limit (the stop of REQ-019), or an entry is
// refused. Nothing was changed, and the exit is 1.
func planRefused(file, owner string, plan listset.Plan, c *listset.Compiled, limit, revs int, jsonOut bool, stdout, stderr io.Writer, ap *applyRun, warns []string) int {
	var lines []string
	for _, r := range plan.Refusals {
		lines = append(lines, wrapLine(fmt.Sprintf("  [%s] %s: %s", r.Stage, r.Entry, r.Reason)))
	}
	var head, more string
	var hint error
	sized := slices.IndexFunc(plan.Refusals, func(r listset.Refusal) bool { return r.Stage == listset.StageSize }) >= 0
	if sized {
		if es, err := listset.MeasureEndpoints(c, revs, limit); err == nil && es.AccountBytes > es.Limit {
			// StopMessage is two lines: the head, then an indented line that goes on from it.
			head, more, _ = strings.Cut(strings.TrimPrefix(listset.StopMessage(owner, es.AccountBytes, es.Limit, echo.Path(config.Clean(file))), "not applied: "), "\n")
		}
	}
	if head == "" {
		head = fmt.Sprintf("%s is refused; nothing was changed", echo.Path(config.Clean(file)))
	}
	err := cliframe.Failf("%s", head)
	// The hint is the size stop's advice (fewer exceptions or endpoints); another refusal, such as an inbox, says its own fix.
	if h := listset.StopHint("plan"); h != "" && sized {
		hint = err.WithHint(strings.TrimPrefix(h, "hint: "))
	} else {
		hint = err
	}
	if jsonOut && ap != nil {
		// apply answers in its own form: outcome "refused", and the refusals as the engine's refusals are told.
		v := &applyView{file: file, was: ap.inForceGen, warnings: warns}
		msg := head
		if more != "" {
			msg += "; " + strings.TrimSpace(more)
		}
		j := v.base(outcomeRefused, ap.inForceGen, msg)
		j.Refusals = plan.Refusals
		writeJSON(stdout, j)
		return 1
	}
	if jsonOut {
		writeJSON(stdout, struct {
			File     string            `json:"file"`
			Valid    bool              `json:"valid"`
			Compared bool              `json:"compared_with_servers"`
			Refused  bool              `json:"refused"`
			Refusals []listset.Refusal `json:"refusals"`
			Changed  bool              `json:"changed"`
		}{file, true, true, true, plan.Refusals, false})
		return 1
	}
	for _, l := range lines {
		fmt.Fprintln(stderr, l)
	}
	if more == "" {
		return cliframe.ReportFold(stdout, stderr, hint, false)
	}
	// the head, its second line, then the hint: Report would put the hint straight after the head.
	code := cliframe.ReportFold(stdout, stderr, err, false)
	fmt.Fprintln(stderr, more)
	if h := listset.StopHint("plan"); h != "" {
		fmt.Fprintln(stderr, h)
	}
	return code
}

// triedServers is "A and B" or "A, B and C": the servers asked, with any password hidden.
func triedServers(cfg config.Config) string {
	urls := serverURLs(cfg)
	switch len(urls) {
	case 0:
		return "none"
	case 1:
		return urls[0]
	}
	return strings.Join(urls[:len(urls)-1], ", ") + " and " + urls[len(urls)-1]
}

func serverURLs(cfg config.Config) []string {
	var out []string
	for _, u := range strings.Split(maskURL(cfg.URL), ",") { // mask, then split: a password may hold a comma
		if u = strings.TrimSpace(u); u != "" {
			out = append(out, u)
		}
	}
	return out
}

// problemText is a validation error's problems on one line, or the error's own text.
func problemText(err error) string {
	var ve *listset.ValidationError
	if errors.As(err, &ve) {
		var parts []string
		for _, p := range ve.Problems {
			parts = append(parts, p.Entry+": "+p.Reason)
		}
		return strings.Join(parts, "; ")
	}
	return err.Error()
}

// diffEntries compares the entries in force with those of the plan. An entry is the same when its kind, ends and
// effect are: a rule that gains or loses verbs is a change.
func diffEntries(old, next []policyShowEntry) []planChange {
	key := func(e policyShowEntry) string { return e.Kind + "|" + e.From + "|" + e.To + "|" + e.Reach }
	oldBy := map[string]policyShowEntry{}
	for _, e := range old {
		oldBy[key(e)] = e
	}
	newBy := map[string]bool{}
	out := []planChange{}
	for _, e := range next {
		newBy[key(e)] = true
		o, had := oldBy[key(e)]
		switch {
		case !had:
			out = append(out, planChange{Action: "add", Kind: e.Kind, From: e.From, To: e.To, Reach: e.Reach, Verbs: e.Verbs})
		case !slices.Equal(o.Verbs, e.Verbs):
			out = append(out, planChange{Action: "change", Kind: e.Kind, From: e.From, To: e.To, Reach: e.Reach, Verbs: e.Verbs, Was: o.Verbs})
		}
	}
	for _, e := range old {
		if !newBy[key(e)] {
			out = append(out, planChange{Action: "remove", Kind: e.Kind, From: e.From, To: e.To, Reach: e.Reach, Verbs: e.Verbs})
		}
	}
	return out
}

func reachWord(reach string) string {
	if reach == "denied" {
		return "denies "
	}
	return ""
}

// changeLines is the text of one change: a rule on one line, an exception on two (its ends, then its verbs).
// An entry that is in the file carries its position (FILE:LINE:COL) after its ends, and its note on a line of its own.
func changeLines(c planChange, file string) []string {
	head := fmt.Sprintf("  %-7s %s %s -> %s", c.Action, c.Kind, c.From, c.To)
	verbs := reachWord(c.Reach) + strings.Join(c.Verbs, ", ")
	at := ""
	if c.Line > 0 {
		at = fmt.Sprintf(" (%s:%d:%d)", file, c.Line, c.Col)
	}
	var out []string
	switch {
	case c.Kind == "exception":
		out = []string{wrapLine(head + at), "          " + verbs}
	case c.Action == "change":
		out = []string{wrapLine(fmt.Sprintf("%s%s: now %s (was %s)", head, at, verbs, reachWord(c.Reach)+strings.Join(c.Was, ", ")))}
	default:
		out = []string{wrapLine(head + at + ": " + verbs)}
	}
	if c.Note != "" {
		out = append(out, wrapLine("          note: "+strconv.Quote(c.Note)))
	}
	return out
}

// entryLocator finds the entries of the file a plan line is about, by their ends and effect, for their position.
type entryLocator struct {
	file       listset.GroupFile
	rules, exc []policycheck.EntryPos
}

// newEntryLocator is nil when there is no lowering; every method then finds nothing.
func newEntryLocator(low *policycheck.Lowering) *entryLocator {
	if low == nil || len(low.Rules) != len(low.File.Rules) || len(low.Exceptions) != len(low.File.Exceptions) {
		return nil
	}
	return &entryLocator{file: low.File, rules: low.Rules, exc: low.Exceptions}
}

// place sets the position and note of each added or changed entry. A removed one is not in the file.
func (l *entryLocator) place(changes []planChange) {
	if l == nil {
		return
	}
	for i := range changes {
		c := &changes[i]
		if c.Action == "remove" {
			continue
		}
		var p policycheck.EntryPos
		var ok bool
		if c.Kind == "exception" {
			p, ok = l.findException(c.From, c.To, c.Reach == "denied")
		} else {
			var added []string
			for _, v := range c.Verbs {
				if !slices.Contains(c.Was, v) {
					added = append(added, v)
				}
			}
			p, ok = l.findRule(c.From, c.To, c.Reach == "denied", added)
		}
		if ok {
			c.Line, c.Col, c.Note = p.Line, p.Col, p.Note
		}
	}
}

// findRule is the file rule a view entry stands for: the rule that names the group pair with the effect. Rules that
// share their ends and effect merge into one view entry, so one that holds an added verb is preferred to the first.
// When none names the pair, a rule with "*" for from is found (the view collapses it to "*" on that side only).
func (l *entryLocator) findRule(from, to string, deny bool, added []string) (policycheck.EntryPos, bool) {
	holds := func(r listset.FileRule) bool {
		for _, v := range r.Verbs {
			if slices.Contains(added, string(v)) {
				return true
			}
		}
		return false
	}
	best, bestScore := -1, 0
	for i, r := range l.file.Rules {
		if (r.Effect == listset.Deny) != deny || r.To != to {
			continue
		}
		score := 0
		switch r.From {
		case from:
			score = 3
		case "*":
			score = 1
		default:
			continue
		}
		if holds(r) {
			score += 4 // the rule that supplies the added verb beats an exact match that does not
		}
		if score > bestScore {
			best, bestScore = i, score
		}
	}
	if best >= 0 {
		return l.rules[best], true
	}
	return policycheck.EntryPos{}, false
}

func (l *entryLocator) findException(from, to string, deny bool) (policycheck.EntryPos, bool) {
	for i, e := range l.file.Exceptions {
		if e.From == from && e.To == to && (e.Effect == listset.ExceptionDeny) == deny {
			return l.exc[i], true
		}
	}
	return policycheck.EntryPos{}, false
}

// denyEntry is an entry of the file that denies mail: what it is ("deny exception" or "deny rule") and where.
type denyEntry struct {
	what string
	p    policycheck.EntryPos
}

// denier is every entry of the file that denies mail for the pair, in file order: all of them must go to keep the mail.
func (l *entryLocator) denier(from, to sap.Address) []denyEntry {
	if l == nil {
		return nil
	}
	var out []denyEntry
	for i, e := range l.file.Exceptions {
		if e.From == from.String() && e.To == to.String() && e.Effect == listset.ExceptionDeny {
			out = append(out, denyEntry{"deny exception", l.exc[i]})
		}
	}
	for i, r := range l.file.Rules {
		if r.Effect == listset.Deny && slices.Contains(r.Verbs, listset.Mail) &&
			(r.From == "*" || r.From == from.Group) && (r.To == "*" || r.To == to.Group) {
			out = append(out, denyEntry{"deny rule", l.rules[i]})
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].p.Line != out[j].p.Line {
			return out[i].p.Line < out[j].p.Line
		}
		return out[i].p.Col < out[j].p.Col
	})
	return out
}

// groupSizes is how many endpoints each group holds, counting those the policy in force names as well.
func groupSizes(addrs []string, inForce *listset.ListSet) map[string]int {
	seen := map[string]bool{}
	out := map[string]int{}
	add := func(a string) {
		if seen[a] {
			return
		}
		seen[a] = true
		if g := groupOfAddress(a); g != "" {
			out[g]++
		}
	}
	for _, a := range addrs {
		add(a)
	}
	if inForce != nil {
		for _, s := range inForce.Senders {
			add(s.Sender)
		}
	}
	return out
}

func groupOfAddress(a string) string {
	if p := strings.Split(a, "."); len(p) == 3 {
		return p[1]
	}
	return ""
}

// reachLines turns the receivers that gain and lose into lines: one per group pair and verb, or per pair of
// endpoints when only one pair changes. Status and heartbeat are the defaults, so they show only against a policy.
func reachLines(changes []listset.ReceiverChange, haveInForce bool, sizes map[string]int) ([]planReach, []planReach) {
	type key struct{ from, to, verb string }
	type acc struct {
		n      int
		fa, ta string // the addresses of the first pair
	}
	gain, lose := map[key]*acc{}, map[key]*acc{}
	bump := func(m map[key]*acc, from, to string, verb listset.Verb) {
		k := key{groupOfAddress(from), groupOfAddress(to), string(verb)}
		if m[k] == nil {
			m[k] = &acc{fa: from, ta: to}
		}
		m[k].n++
	}
	for _, c := range changes {
		if !haveInForce && c.Verb != listset.Mail && c.Verb != listset.Prompt {
			continue
		}
		for _, to := range c.Added {
			bump(gain, c.Sender, to, c.Verb)
		}
		for _, to := range c.Removed {
			bump(lose, c.Sender, to, c.Verb)
		}
	}
	build := func(m map[key]*acc) []planReach {
		out := []planReach{}
		for k, a := range m {
			r := planReach{From: k.from, To: k.to, Verb: k.verb, Pairs: a.n}
			switch {
			case a.n == 1:
				r.From, r.To = a.fa, a.ta
			case k.from != k.to:
				if of := sizes[k.from] * sizes[k.to]; of > a.n {
					r.Of = of
				}
			}
			out = append(out, r)
		}
		sort.Slice(out, func(i, j int) bool {
			a, b := out[i], out[j]
			if a.From != b.From {
				return a.From < b.From
			}
			if a.To != b.To {
				return a.To < b.To
			}
			return a.Verb < b.Verb
		})
		return out
	}
	return build(gain), build(lose)
}

func reachText(r planReach) string {
	s := fmt.Sprintf("%s -> %s, %s", r.From, r.To, r.Verb)
	switch {
	case r.Of > 0:
		s += fmt.Sprintf(" (%d of %d pairs)", r.Pairs, r.Of)
	case r.Pairs > 1:
		s += fmt.Sprintf(" (%d pairs)", r.Pairs)
	}
	return s
}

// reconnectGroups lists, per group, the endpoints whose template changes: each is closed once and reconnects.
// With nothing in force (first) every endpoint is added, and each reconnects: the first policy changes every template.
func reconnectGroups(eps []listset.EndpointChange, first bool) []planReconnect {
	by := map[string][]string{}
	for _, e := range eps {
		if (e.Change == listset.EndpointChanged && e.Disconnects) || (first && e.Change == listset.EndpointAdded) {
			by[groupOfAddress(e.Sender)] = append(by[groupOfAddress(e.Sender)], e.Sender)
		}
	}
	out := []planReconnect{}
	for g, list := range by {
		sort.Strings(list)
		out = append(out, planReconnect{Group: g, Endpoints: list})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Group < out[j].Group })
	return out
}

// cutoffHints are the two hints after the pairs apply would stop on: how to keep the mail, and how to go on. An allow
// exception is offered only where it works; a pair a deny entry denies is told so instead (REQ-008).
func cutoffHints(file string, cuts []policycutoff.Cut, next listset.ListSet, loc *entryLocator) []string {
	var keep []string
	var denied []string // pairs whose deciding entry is not found in the file
	type decider struct {
		by    []denyEntry
		pairs []string
	}
	var deciding []*decider // one hint for each set of entries that deny
	for _, c := range cuts {
		if deniedByEntry(next, c.From, c.To) {
			pair := fmt.Sprintf("%s -> %s", c.From, c.To)
			by := loc.denier(c.From, c.To)
			if len(by) == 0 {
				denied = append(denied, pair)
				continue
			}
			if i := slices.IndexFunc(deciding, func(d *decider) bool { return slices.Equal(d.by, by) }); i >= 0 {
				deciding[i].pairs = append(deciding[i].pairs, pair)
			} else {
				deciding = append(deciding, &decider{by, []string{pair}})
			}
			continue
		}
		keep = append(keep, fmt.Sprintf(`  { "from": %q, "to": %q, "effect": "allow" }`, c.From.String(), c.To.String()))
	}
	var out []string
	if len(keep) > 0 {
		out = append(out, wrapLine(`hint: to keep that mail, add this to "exceptions" in `+file+":"))
		out = append(out, keep...)
	}
	for _, d := range deciding {
		var names []string
		for _, e := range d.by {
			at := fmt.Sprintf("%s:%d:%d", file, e.p.Line, e.p.Col)
			if e.p.Note != "" {
				at += " (" + config.Clean(e.p.Note) + ")"
			}
			names = append(names, "the "+e.what+" at "+at)
		}
		who, stops, these := names[0], "stops", "that deny"
		if n := len(names); n > 1 {
			who, stops, these = strings.Join(names[:n-1], ", ")+" and "+names[n-1], "stop", "those denies"
		}
		out = append(out, wrapLine("hint: "+who+" "+stops+" "+strings.Join(d.pairs, ", ")+"; an allow exception would not help, remove "+these+" to keep the mail"))
	}
	if len(denied) > 0 {
		out = append(out, wrapLine("hint: a deny in "+file+" stops "+strings.Join(denied, ", ")+"; an allow exception would not help, remove that deny to keep the mail"))
	}
	return append(out, "hint: to cut it off anyway, run:", "  mashctl policy apply "+file+" --block-recent-senders")
}

// deniedByEntry is true when a deny exception, or a deny rule on mail, covers the pair.
func deniedByEntry(ls listset.ListSet, from, to sap.Address) bool {
	for _, s := range ls.Senders {
		if s.Sender == from.String() && slices.Contains(s.Deny, to.String()) {
			return true
		}
	}
	for _, r := range ls.Rules {
		if r.Effect == listset.Deny && slices.Contains(r.Verbs, listset.Mail) &&
			r.From == from.Owner+"."+from.Group && (r.To == to.Owner+"."+to.Group || r.To == "*") {
			return true
		}
	}
	return false
}

// serverWarnings say when the servers could not all be asked, or do not all apply the generation in force. Each is
// the text after "warning: "; rows of the table follow indented.
func serverWarnings(v policyShowJSON, probeErr error, probed *policyServerRecords, inForceGen uint64) []string {
	var out []string
	if probeErr != nil {
		return append(out, "the servers were not asked, so which of them apply generation "+fmt.Sprint(inForceGen)+" is not known")
	}
	// A known mismatch and an incomplete set are two facts, said independently: a server that answered on another
	// generation is shown whether or not every server answered.
	// With an incomplete set, a server kept from the ledger that never answered has no generation: that is unknown,
	// not a mismatch, so only a server that answered (on another generation, or with a record the ledger does not
	// know) proves one.
	incomplete := probed != nil && !probed.Complete
	var behind []policyShowServer
	proven := false
	for _, s := range v.Servers {
		if s.Gen == nil || *s.Gen != inForceGen {
			behind = append(behind, s)
			if s.Reachable == nil || *s.Reachable { // it answered, and not on this generation
				proven = true
			}
		}
	}
	if inForceGen != 0 && !v.InForce && (!incomplete || proven) {
		out = append(out, fmt.Sprintf("generation %d is not in force on every server (on %d of %s)", inForceGen, v.ServersOnTarget, count(v.ServersTotal, "server")))
		dup := map[string]int{}
		for _, s := range v.Servers {
			dup[s.Server]++
		}
		for _, s := range behind {
			out = append(out, "  "+serverText(s, v, dup[s.Server] > 1))
		}
	}
	if incomplete && inForceGen != 0 {
		out = append(out, "the servers that answered may not be all the cluster has; a server that never answered is not shown")
	}
	return out
}

// firstPolicyLost is the reach a first policy takes away: against the open baseline (every same-owner pair, for
// mail and prompt), each pair the compiled file does not let the sender reach is lost.
func firstPolicyLost(c *listset.Compiled, addrs []string) ([]planReach, error) {
	var changes []listset.ReceiverChange
	for _, from := range addrs {
		reach, err := listset.ReachOf(c, from, addrs)
		if err != nil {
			return nil, err
		}
		for _, v := range []listset.Verb{listset.Mail, listset.Prompt} {
			var removed []string
			for _, to := range addrs {
				if !slices.Contains(reach[v], to) {
					removed = append(removed, to)
				}
			}
			if len(removed) > 0 {
				changes = append(changes, listset.ReceiverChange{Sender: from, Verb: v, Removed: removed})
			}
		}
	}
	_, lost := reachLines(changes, false, groupSizes(addrs, nil))
	return lost, nil
}

// planLimits are the servers' real limits when the servers were asked and all reported them, as the engine reads
// them; nil (the nats-server defaults) and a warning otherwise. The warning is a headline under 80 columns and the
// indented lines that say what the size check uses instead.
func planLimits(st *policyState) ([]listset.ServerLimits, []string) {
	defaults := []string{"  the size check uses the nats-server defaults, not your servers' limits:", "  a 4096-byte connect line and a 1 MiB account JWT"}
	partial := []string{"  the size check uses only those; a silent server may have smaller ones"}
	switch {
	case st.probed == nil:
		return nil, append([]string{"the servers were not asked for their limits"}, defaults...)
	case st.probed.LimitsErr != nil && len(st.probed.Limits) > 0:
		return st.probed.Limits, append([]string{"not every server's limits were read (" + config.Clean(st.probed.LimitsErr.Error()) + ")"}, partial...)
	case st.probed.LimitsErr != nil:
		return nil, append([]string{"the servers' limits were not read (" + config.Clean(st.probed.LimitsErr.Error()) + ")"}, defaults...)
	case len(st.probed.Limits) == 0:
		return nil, append([]string{"the servers reported no limits"}, defaults...)
	case !st.probed.Complete:
		return st.probed.Limits, append([]string{"not every server answered"}, partial...)
	}
	return st.probed.Limits, nil
}

// accountLimit is the smallest account JWT limit of the servers, as MeasureEndpoints takes it (0: the default). A
// limit above the default is the default: a server cannot decode a larger token.
func accountLimit(servers []listset.ServerLimits) int {
	lim := 0
	for _, s := range servers {
		l := s.MaxAccountJWT
		if l <= 0 || l > listset.DefaultMaxAccountJWT {
			l = listset.DefaultMaxAccountJWT
		}
		if lim == 0 || l < lim {
			lim = l
		}
	}
	return lim
}

// cutsFromInForce keeps the cuts of pairs that have mail reach in the policy in force: a pair an earlier apply already
// denied loses nothing more. With nothing in force every pair is open (REQ-008), so every cut stays; a sender the
// policy in force has no template for is open as well.
func cutsFromInForce(cuts []policycutoff.Cut, inForce *listset.ListSet) ([]policycutoff.Cut, error) {
	if inForce == nil || len(cuts) == 0 {
		return cuts, nil
	}
	c, err := listset.Compile(*inForce)
	if err != nil {
		return nil, err
	}
	var kept []policycutoff.Cut
	for _, cut := range cuts {
		from, to := cut.From.String(), cut.To.String()
		if !slices.ContainsFunc(c.Endpoints, func(e listset.EndpointTemplate) bool { return e.Sender == from }) {
			kept = append(kept, cut)
			continue
		}
		reach, err := listset.ReachOf(c, from, []string{to})
		if err != nil {
			return nil, err
		}
		if slices.Contains(reach[listset.Mail], to) {
			kept = append(kept, cut)
		}
	}
	return kept, nil
}

// pendingDigest is the content digest the pending record of generation inForceGen+1 holds for ls: the apply hashes
// the list set with the generation in force as its base. ls is not changed.
func pendingDigest(ls listset.ListSet, inForceGen uint64) listset.Digest {
	ls.Base = inForceGen
	return listset.DigestListSet(ls)
}
