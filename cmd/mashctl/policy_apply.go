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
	"strconv"
	"strings"

	"github.com/bogworks/mash/internal/apply"
	"github.com/bogworks/mash/internal/cliframe"
	"github.com/bogworks/mash/internal/config"
	"github.com/bogworks/mash/internal/ctlkeys"
	"github.com/bogworks/mash/internal/echo"
	"github.com/bogworks/mash/internal/listset"
	"github.com/bogworks/mash/internal/policy/engine"
	"github.com/bogworks/mash/internal/policyapply"
	"github.com/bogworks/mash/internal/policycheck"
	"github.com/bogworks/mash/internal/policycutoff"
	"github.com/bogworks/mash/internal/policydoc"
)

// The outcomes of `apply --json` (REQ-012). The first four are the fixed ones; dry-run is the plan of --dry-run, in
// which nothing was pushed.
const (
	outcomeApplied  = "applied"
	outcomePartial  = "partial"
	outcomeRefused  = "refused"
	outcomeConflict = "conflict"
	outcomeDryRun   = "dry-run"
)

// applyEngine is the part of engine.Session that apply uses; a test replaces policyConnect with a fake.
type applyEngine interface {
	Apply(ctx context.Context, in engine.ApplyInput) (policyapply.Status, error)
	Finish(ctx context.Context, in engine.FinishInput) (policyapply.Status, error)
	Close()
}

// policyConnect opens the engine for the configuration the plan was made against: the servers, the credentials and the
// key store are the administrator's, so mashctl may run on another machine than the servers. A test replaces it.
var policyConnect = func(ctx context.Context, cfg config.Config) (applyEngine, error) {
	s, err := engine.Connect(ctx, cfg)
	if err != nil {
		return nil, err
	}
	return s, nil
}

type applyServerJSON struct {
	Server     string  `json:"server"`
	Generation *uint64 `json:"generation"`
	Proved     bool    `json:"proved"`
}

// policyApplyJSON is the --json answer of apply. outcome is fixed; the other names are provisional until REQ-012 is
// ratified. Changed is true only when this run pushed a new generation.
type policyApplyJSON struct {
	File           string                `json:"file"`
	Outcome        string                `json:"outcome"`
	NothingToApply bool                  `json:"nothing_to_apply"`
	Changed        bool                  `json:"changed"`
	Generation     uint64                `json:"generation"`
	WasGeneration  uint64                `json:"was_generation"`
	Servers        []applyServerJSON     `json:"servers"`
	CutOff         []planCutoff          `json:"cut_off"`
	Refusals       []listset.Refusal     `json:"refusals"`
	Failing        []policyapply.Failure `json:"failing"`
	Warnings       []string              `json:"warnings"`
	Unbound        []string              `json:"unbound,omitempty"`
	Message        string                `json:"message"`
}

// applyInvalidJSON is the --json answer of apply for a file that does not pass check: check's own answer, and outcome.
type applyInvalidJSON struct {
	Outcome string `json:"outcome"`
	policyCheckJSON
}

// runPolicyApply is `mashctl policy apply FILE [--dry-run] [--block-recent-senders] [--expect-generation N]`. It runs
// the checks of `check`, prints the plan of `plan`, stops on mail the file would cut off unless --block-recent-senders,
// and has the engine apply the file. Exit 0: applied, nothing to apply, or the dry run printed. Exit 1: refused, someone
// else moved the generation, not every server was proved (partial: the generation is pending; --json says
// outcome "partial"), or anything failed. Exit 2: wrong command line (REQ-012: no distinct code for partial).
func runPolicyApply(args []string, g cliframe.Global, env func(string) string, lookup config.Lookup, stdout, stderr io.Writer) int {
	jsonOut, detail := g.JSON, g.Detail
	if len(args) > 0 && (args[0] == "-h" || args[0] == "--help") {
		fmt.Fprint(stdout, policyUsage)
		return 0
	}
	var files []string
	var dry, block, finish bool
	var expect *uint64
	for i := 0; i < len(args); i++ {
		a := args[i]
		name, val, hasVal := strings.Cut(a, "=")
		switch {
		case a == "--dry-run":
			dry = true
		case a == "--block-recent-senders":
			block = true
		case a == "--finish":
			finish = true
		case name == "--expect-generation":
			if !hasVal {
				if i+1 >= len(args) {
					return cliframe.ReportFold(stdout, stderr, cliframe.Usagef("--expect-generation needs a generation number").WithHint(policyHint("apply")), jsonOut)
				}
				i++
				val = args[i]
			}
			n, err := strconv.ParseUint(val, 10, 64)
			if err != nil {
				return cliframe.ReportFold(stdout, stderr, cliframe.Usagef("--expect-generation takes a generation number, not %s", echo.Quote(val)).WithHint(policyHint("apply")), jsonOut)
			}
			expect = &n
		case strings.HasPrefix(a, "-") && a != "-":
			return cliframe.ReportFold(stdout, stderr, unknownFlag(a).WithHint(policyHint("apply")), jsonOut)
		default:
			files = append(files, a)
		}
	}
	if finish {
		for _, bad := range []struct {
			given bool
			what  string
		}{{len(files) > 0, "file"}, {expect != nil, "--expect-generation"}, {block, "--block-recent-senders"}} {
			if bad.given {
				return cliframe.ReportFold(stdout, stderr, cliframe.Usagef("apply --finish takes no %s: it finishes the pending generation without a file", bad.what).WithHint(policyHint("apply")), jsonOut)
			}
		}
		return runPolicyFinish(dry, g, env, lookup, stdout, stderr)
	}
	switch {
	case len(files) == 0:
		c0, _ := loadConfig(env, lookup) // only the owner, for the example
		return cliframe.ReportFold(stdout, stderr, cliframe.Usagef("apply needs a policy file: mashctl policy apply FILE").WithHint(policyMinimalFile(c0.Owner)), jsonOut)
	case len(files) > 1:
		return cliframe.ReportFold(stdout, stderr, cliframe.Usagef("apply takes one file").WithHint(policyHint("apply")), jsonOut)
	}
	file := files[0]
	readFile := func() ([]byte, error) {
		src, err := os.ReadFile(file)
		if err != nil {
			var pe *fs.PathError
			if errors.As(err, &pe) {
				err = pe.Err
			}
			return nil, cliframe.Failf("cannot read %s: %s", echo.Path(config.Clean(file)), echo.PathError(file, err))
		}
		return src, nil
	}
	var src []byte
	var cfg config.Config
	var err error
	ap := &applyRun{dry: dry}
	if cfg, err = loadConfig(env, lookup); err != nil {
		return cliframe.ReportFold(stdout, stderr, err, jsonOut)
	}
	// REQ-013: no operator key stops the run before the file is read, a plan is made or a server is asked.
	if code := policyApplyStop(file, cfg, env, jsonOut, stdout, stderr); code != 0 {
		return code
	}
	if expect == nil {
		if src, err = readFile(); err != nil {
			return cliframe.ReportFold(stdout, stderr, err, jsonOut)
		}
	}
	if expect != nil {
		// ADR 0232: a stale --expect-generation is answered before anything else is judged, the file included,
		// even a file that cannot be read.
		st, err := openPlanState(file, env, lookup)
		if err != nil {
			return cliframe.ReportFold(stdout, stderr, err, jsonOut)
		}
		defer st.close()
		ap.state = st
		if inForce := st.res.Header.InForceGeneration; inForce != *expect {
			v := &applyView{file: file, clean: echo.Path(config.Clean(file)), jsonOut: jsonOut, was: inForce, stdout: stdout, stderr: stderr}
			return v.outcome(policyapply.Status{}, &policyapply.ExpectGenerationError{Expected: *expect, InForce: inForce}, ap, expect, nil)
		}
		if src, err = readFile(); err != nil {
			return cliframe.ReportFold(stdout, stderr, err, jsonOut)
		}
	}
	res, low := policycheck.Lowered(src, policycheck.Options{File: echo.Path(file), Owner: cfg.Owner})
	if !res.Valid() || low == nil {
		// Nothing was asked of any server: the diagnostics are check's, in its form.
		if jsonOut {
			out := applyInvalidJSON{Outcome: outcomeRefused, policyCheckJSON: policyCheckJSON{File: echo.Path(file), Errors: res.Errors,
				Warnings: res.Warnings, Diagnostics: []policycheck.Diag{}}}
			for _, d := range res.Diags {
				if d.Severity != policycheck.Info || detail {
					out.Diagnostics = append(out.Diagnostics, d)
				}
			}
			writeJSON(stdout, out)
			return 1
		}
		for _, l := range res.Lines(detail) {
			fmt.Fprintln(stderr, l)
		}
		fmt.Fprintln(stdout, res.Summary())
		return 1
	}

	if code := planServers(file, res, low, g, env, lookup, stdout, stderr, ap); code != planGoOn {
		return code
	}
	v := &applyView{file: file, clean: echo.Path(config.Clean(file)), jsonOut: jsonOut, was: ap.inForceGen, next: ap.next, loc: ap.loc, block: block,
		expect: expect, warnings: ap.warnings, unbound: ap.unbound, unchanged: !ap.different, keyFile: operatorKeyFile(cfg, env), global: g, dry: dry, stdout: stdout, stderr: stderr}

	// A run that finishes a pending generation does not stop on the cutoff again (REQ-008): the stop was met when the
	// generation was made. When the pending one is another file's, the engine refuses it below.
	// A caller whose --expect-generation is not the one in force gets the generation conflict from the engine
	// (ADR 0232), not a plan or cutoff refusal, so the stops below wait for a matching generation.
	expectMoved := expect != nil && *expect != ap.inForceGen
	if !dry && ap.pendingGen == 0 && ap.different && !expectMoved {
		if len(ap.cuts) > 0 && !block {
			return v.cutStop(ap.cuts)
		}
	}

	ctx := context.Background()
	eng, err := policyConnect(ctx, ap.cfg)
	if err != nil {
		if f := serverAddrNote(err, unchangedNote(dry)); f != nil {
			return cliframe.ReportFold(stdout, stderr, f, jsonOut)
		}
		return cliframe.ReportFold(stdout, stderr, cliframe.Failf("cannot open the policy engine: %s; nothing was changed", config.Clean(err.Error())), jsonOut)
	}
	defer eng.Close()
	// The stops above were judged against the generation this run planned from. Without --expect-generation, a
	// changing apply holds the engine to that generation: a newer one is a conflict, not a file applied unchecked.
	if expect == nil && !dry && ap.pendingGen == 0 {
		planned := ap.inForceGen
		expect = &planned
		v.autoExpect = true
	}
	st, aerr := eng.Apply(ctx, engine.ApplyInput{ListSet: ap.next, Received: src, ExpectGeneration: expect, DryRun: dry})

	var cut []policycutoff.Cut
	if block && ap.different {
		cut = ap.cuts
	}
	return v.outcome(st, aerr, ap, expect, cut)
}

// applyView prints the answer of apply, in text or JSON.
type applyView struct {
	file, clean string
	jsonOut     bool
	block       bool     // --block-recent-senders was given
	expect      *uint64  // --expect-generation as the person gave it
	finish      bool     // apply --finish: no file
	autoExpect  bool     // the run expects the planned generation; the person gave no --expect-generation
	warnings    []string // the plan's warnings, for --json
	unbound     []string // the endpoints the policy does not bind, for --json
	was         uint64
	unchanged   bool            // the file is what is in force
	next        listset.ListSet // the file as lowered, for the hints
	loc         *entryLocator   // where the file entries are, for the hints
	keyFile     string          // the operator key file, for the repair hint
	global      cliframe.Global // the global flags given, for the repair hint
	dry         bool            // --dry-run was given
	stdout      io.Writer
	stderr      io.Writer
}

func cutoffsJSON(cuts []policycutoff.Cut) []planCutoff {
	out := []planCutoff{}
	for _, c := range cuts {
		out = append(out, planCutoff{From: c.From.String(), To: c.To.String(), Messages: c.Count, Reason: c.Reason})
	}
	return out
}

func (v *applyView) base(outcome string, gen uint64, msg string) policyApplyJSON {
	return policyApplyJSON{File: echo.Path(v.file), Outcome: outcome, Generation: gen, WasGeneration: v.was, Servers: []applyServerJSON{},
		CutOff: []planCutoff{}, Refusals: []listset.Refusal{}, Failing: []policyapply.Failure{},
		Warnings: append([]string{}, v.warnings...), Unbound: v.unbound, Message: msg}
}

// notApplied prints a stop that pushed nothing: the headline, any detail lines, the hints. Exit 1.
func (v *applyView) notApplied(j policyApplyJSON, head string, lines, hints []string) int {
	j.Message = head
	if v.jsonOut {
		writeJSON(v.stdout, j)
		return 1
	}
	fmt.Fprintln(v.stderr, "not applied: "+head)
	for _, l := range lines {
		fmt.Fprintln(v.stderr, l)
	}
	for _, h := range hints {
		fmt.Fprintln(v.stderr, "hint: "+h)
	}
	return 1
}

// applyCmd is this command again, with --block-recent-senders and --expect-generation when the person gave them.
func (v *applyView) applyCmd() string {
	if v.finish {
		return "mashctl policy apply --finish"
	}
	cmd := "mashctl policy apply " + v.clean
	if v.block {
		cmd += " --block-recent-senders"
	}
	if v.expect != nil {
		cmd += " --expect-generation " + strconv.FormatUint(*v.expect, 10)
	}
	return cmd
}

// againUnits is this command again with every flag the person gave (runAgain).
func (v *applyView) againUnits() []string {
	words := []string{"mashctl policy apply"}
	if v.finish {
		words = append(words, "--finish")
	} else {
		words = append(words, againWord(v.file, "FILE"))
	}
	if v.block {
		words = append(words, "--block-recent-senders")
	}
	if v.expect != nil {
		words = append(words, "--expect-generation "+strconv.FormatUint(*v.expect, 10))
	}
	if v.dry {
		words = append(words, "--dry-run")
	}
	return runAgain(v.global, v.jsonOut, words...)
}

// cutStop is REQ-008: the file would stop mail that flowed in the last 7 days; nothing was pushed.
func (v *applyView) cutStop(cuts []policycutoff.Cut) int {
	j := v.base(outcomeRefused, v.was, "")
	j.CutOff = cutoffsJSON(cuts)
	head := fmt.Sprintf("%s mailed within 7 days would lose mail; nothing was changed", count(len(cuts), "pair"))
	var lines []string
	for _, l := range policycutoff.Lines(cuts) {
		lines = append(lines, wrapLine("  "+l))
	}
	return v.notApplied(j, head, lines, cutHintsText(cutoffHints(v.clean, cuts, v.next, v.loc)))
}

// cutHintsText turns plan's hint lines ("hint: x" and indented lines that follow) into the hints apply prints: the
// indented lines stay with their hint.
func cutHintsText(lines []string) []string {
	var out []string
	for _, l := range lines {
		if rest, ok := strings.CutPrefix(l, "hint: "); ok {
			out = append(out, rest)
		} else if len(out) > 0 {
			out[len(out)-1] += "\n" + l
		}
	}
	return out
}

func provedBy(p *policyapply.Proof, server string) string {
	if p == nil {
		return ""
	}
	if slices.Contains(p.ByApplied, server) {
		return "proved by the record it applies"
	}
	if slices.Contains(p.ByStored, server) {
		return "proved by the record it stores"
	}
	return ""
}

func (v *applyView) serversJSON(st policyapply.Status) []applyServerJSON {
	out := []applyServerJSON{}
	for _, s := range st.Servers {
		out = append(out, applyServerJSON{Server: s.Server, Generation: s.Generation, Proved: provedBy(st.Proof, s.Server) != ""})
	}
	return out
}

// onServers is "S of S servers": those at generation gen, of those the status names.
func onServers(st policyapply.Status, gen uint64) (on, total int) {
	for _, s := range st.Servers {
		if s.Generation != nil && *s.Generation == gen {
			on++
		}
	}
	return on, len(st.Servers)
}

func serverRows(st policyapply.Status, gen uint64, partial bool) []string {
	width := 0
	for _, s := range st.Servers {
		width = max(width, len(s.Server))
	}
	var rows []string
	used := map[int]bool{}
	for _, s := range st.Servers {
		var text string
		switch {
		case s.Generation == nil:
			text = "no generation known (it did not answer)"
		case *s.Generation == gen && partial:
			text = fmt.Sprintf("generation %d  enforces the new rules", gen)
		case *s.Generation == gen:
			text = fmt.Sprintf("generation %d", gen)
			if p := provedBy(st.Proof, s.Server); p != "" {
				text += "  " + p
			}
		default:
			text = fmt.Sprintf("generation %d  still on the old rules", *s.Generation)
		}
		rows = append(rows, wrapLine(fmt.Sprintf("  %-*s  %s", width, s.Server, text)))
		for i, f := range st.Failing {
			if f.Server == s.Server {
				used[i] = true
				rows = append(rows, wrapLine(fmt.Sprintf("  %*s  %s: %s", width, "", f.Check, config.Clean(f.Detail))))
			}
		}
	}
	for i, f := range st.Failing {
		if !used[i] {
			who := ""
			if f.Server != "" {
				who = f.Server + "  "
			}
			if f.Sender != "" {
				who += f.Sender + ": "
			}
			rows = append(rows, wrapLine(fmt.Sprintf("  %s%s: %s", who, f.Check, config.Clean(f.Detail))))
		}
	}
	return rows
}

// outcome turns what the engine answered into the text or JSON, and the exit code.
func (v *applyView) outcome(st policyapply.Status, aerr error, ap *applyRun, expect *uint64, cut []policycutoff.Cut) int {
	var ee *policyapply.ExpectGenerationError
	var gm *policyapply.GenerationMovedError
	var rf *engine.Refusals
	var sl *engine.StaleListingError
	planHint := "see what changed: mashctl policy plan " + v.clean
	// The engine joins the failure to revoke its probes onto the result of any apply, so the credentials that stay
	// live are named whatever the state. Take that error out first, so the other errors are judged as they always were.
	if pe, rest, ok := splitProbesNotRevoked(aerr); ok {
		w := probesWarning(pe)
		v.warnings = append(v.warnings, w)
		fmt.Fprintln(v.stderr, wrapLine("warning: "+w))
		// Alone on an applied run it is only the warning; alone on any other run it is still the failure.
		if st.State == policyapply.StateApplied || rest != nil {
			aerr = rest
		}
	}
	switch {
	case errors.As(aerr, &ee) && v.finish:
		v.was = ee.Expected // the engine expected the generation before the pending one
		return v.finishedElsewhere(ee.InForce)
	case errors.As(aerr, &gm) && v.finish && !gm.Rewritten:
		return v.finishedElsewhere(gm.InForce)
	case errors.As(aerr, &ee):
		head := fmt.Sprintf("generation %d is in force, expected %d; nothing was changed", ee.InForce, ee.Expected)
		if ee.InForce == 0 {
			head = fmt.Sprintf("no policy is in force, expected %d; nothing was changed", ee.Expected)
		}
		hint := planHint
		if v.autoExpect {
			hint = "mashctl policy plan " + v.clean
			head = fmt.Sprintf("generation %d is in force, not the planned %d; nothing was changed", ee.InForce, ee.Expected)
			if ee.InForce == 0 {
				head = fmt.Sprintf("no policy is in force, not the planned %d; nothing was changed", ee.Expected)
			}
		}
		j := v.base(outcomeConflict, ee.InForce, "")
		return v.notApplied(j, head, nil, []string{hint})
	case errors.As(aerr, &gm) && gm.Rewritten:
		j := v.base(outcomeConflict, gm.InForce, "")
		head := fmt.Sprintf("generation %d changed during this apply; nothing was changed", gm.InForce)
		return v.notApplied(j, head, nil, []string{v.applyCmd()})
	case errors.As(aerr, &gm):
		j := v.base(outcomeConflict, gm.InForce, "")
		return v.notApplied(j, fmt.Sprintf("generation %d was applied by another run; nothing was changed", gm.InForce), nil, []string{planHint})
	case errors.Is(aerr, ctlkeys.ErrLocked): // the key directory lock was not taken: nothing was pushed
		head := "another command is writing the account; nothing was changed"
		if errors.Is(aerr, ctlkeys.ErrApplyRunning) {
			head = ctlkeys.ErrApplyRunning.Error() + "; nothing was changed"
		}
		return v.notApplied(v.base(outcomeConflict, v.was, ""), head, nil, []string{v.applyCmd()})
	case errors.As(aerr, &sl):
		j := v.base(outcomeConflict, v.was, "")
		head := config.Clean(sl.Error())
		if !v.jsonOut { // the addresses make the line long (REQ-012: 80 columns)
			head = strings.TrimPrefix(wrapLine("not applied: "+head), "not applied: ")
		}
		return v.notApplied(j, head, nil, []string{v.applyCmd()})
	case errors.Is(aerr, policyapply.ErrPendingGeneration):
		head := "a generation is pending from another file; nothing was changed"
		if ap.pendingGen != 0 {
			head = fmt.Sprintf("generation %d is pending from another file; nothing was changed", ap.pendingGen)
		}
		j := v.base(outcomeConflict, ap.pendingGen, "")
		return v.notApplied(j, head, nil, []string{"finish it first: mashctl policy apply --finish"})
	case errors.Is(aerr, engine.ErrPending) || (aerr != nil && st.State == policyapply.StatePartial):
		return v.partial(st)
	case errors.As(aerr, &rf):
		return v.refusals(rf.List, st)
	case errors.Is(aerr, apply.ErrIssuerNotAccepted): // the issuer check: nothing was pushed
		return issuerRefused("apply failed: "+config.Clean(aerr.Error()), v.keyFile, v.againUnits(), v.jsonOut, v.stdout, v.stderr)
	case errors.Is(aerr, policyapply.ErrRevocationsLost):
		f := cliframe.Failf("apply failed: %s", config.Clean(aerr.Error()))
		// A reissue and a delete put them back only under a policy in force, and refuse while a generation is pending (#3041).
		if !v.finish && ap.inForceGen > 0 && ap.pendingGen == 0 {
			f = f.WithHint(putBackHint(v.applyCmd()))
		}
		return cliframe.ReportFold(v.stdout, v.stderr, f, v.jsonOut)
	case aerr != nil:
		return cliframe.ReportFold(v.stdout, v.stderr, cliframe.Failf("apply failed: %s", config.Clean(aerr.Error())), v.jsonOut)
	}
	switch st.State {
	case policyapply.StateDryRun:
		if v.jsonOut {
			pj := ap.planJSON
			if pj == nil {
				pj = &policyPlanServersJSON{File: echo.Path(v.file)}
			}
			writeJSON(v.stdout, struct {
				Outcome string `json:"outcome"`
				DryRun  bool   `json:"dry_run"`
				policyPlanServersJSON
			}{outcomeDryRun, true, *pj})
			return 0
		}
		fmt.Fprintln(v.stdout, planLastLine)
		return 0
	case policyapply.StateUnchanged:
		return v.nothingToApply(st)
	case policyapply.StateApplied:
		return v.applied(st, cut)
	}
	return cliframe.ReportFold(v.stdout, v.stderr, cliframe.Failf("apply ended in state %q; run: mashctl policy show", string(st.State)), v.jsonOut)
}

func (v *applyView) applied(st policyapply.Status, cut []policycutoff.Cut) int {
	if v.jsonOut {
		j := v.base(outcomeApplied, st.Generation, "")
		j.Changed, j.Servers, j.CutOff = true, v.serversJSON(st), cutoffsJSON(cut)
		j.Message = v.appliedLine(st)
		writeJSON(v.stdout, j)
		return 0
	}
	for _, c := range cut {
		n := fmt.Sprintf("%d messages", c.Count)
		if c.Count == 1 {
			n = "1 message"
		}
		fmt.Fprintln(v.stdout, wrapLine(fmt.Sprintf("cut off: %s -> %s, mail; its %s stay", c.From, c.To, n)))
		fmt.Fprintf(v.stdout, "  in %s's mailbox\n", c.To)
	}
	for _, l := range serverRows(st, st.Generation, false) {
		fmt.Fprintln(v.stdout, l)
	}
	fmt.Fprintln(v.stdout, v.appliedLine(st))
	return 0
}

func (v *applyView) appliedLine(st policyapply.Status) string {
	line := fmt.Sprintf("applied: generation %d is in force", st.Generation)
	if on, total := onServers(st, st.Generation); total > 0 {
		line += fmt.Sprintf(" on %d of %d servers", on, total)
	}
	if v.was > 0 {
		line += fmt.Sprintf(" (was generation %d)", v.was)
	}
	return wrapLine(line)
}

func (v *applyView) nothingToApply(st policyapply.Status) int {
	gen := v.was
	line := fmt.Sprintf("nothing to apply: generation %d is in force", gen)
	tail := ""
	if !v.finish {
		tail = " and matches " + v.clean
	}
	if on, total := onServers(st, gen); total > 0 {
		// the count goes only where the headline still fits 80 columns (REQ-012)
		if with := fmt.Sprintf(" on %d of %d servers", on, total); len([]rune(line+with+tail)) <= 80 {
			line += with
		}
	}
	line += tail
	if v.jsonOut {
		j := v.base(outcomeApplied, gen, line)
		j.NothingToApply, j.Servers = true, v.serversJSON(st)
		writeJSON(v.stdout, j)
		return 0
	}
	fmt.Fprintln(v.stdout, wrapLine(line))
	return 0
}

// rejectedJSON is the servers and the failures of a push no server applied, from the proof that says so: what the gate
// saw before it (st.Servers, st.Proof, st.Failing) can say otherwise.
func rejectedJSON(st policyapply.Status) ([]applyServerJSON, []policyapply.Failure) {
	servers, failing := []applyServerJSON{}, []policyapply.Failure{}
	for _, n := range st.Rejected.Took { // proved by the record it stores
		servers = append(servers, applyServerJSON{Server: n, Generation: &st.Generation, Proved: true})
	}
	for n, why := range st.Rejected.NotTook {
		row := applyServerJSON{Server: n}
		if strings.HasPrefix(why, "applies another record") {
			row.Generation = st.Rejected.KeptGeneration
		}
		servers = append(servers, row)
		failing = append(failing, policyapply.Failure{Server: n, Check: policyapply.CheckProof, Detail: why})
	}
	slices.SortFunc(servers, func(a, b applyServerJSON) int { return strings.Compare(a.Server, b.Server) })
	slices.SortFunc(failing, func(a, b policyapply.Failure) int { return strings.Compare(a.Server, b.Server) })
	return servers, failing
}

// rejected is a push no server applied (REQ-011): the repair, and no restart before it.
func (v *applyView) rejected(st policyapply.Status) int {
	if v.jsonOut {
		parts := []string{rejectedHead}
		for _, l := range rejectedCause {
			parts = append(parts, strings.TrimSpace(l))
		}
		parts = append(parts, repairSentence(v.keyFile)+", then run the same command again: "+strings.Join(v.againUnits(), " "))
		j := v.base(outcomePartial, st.Generation, strings.Join(parts, " "))
		j.Servers, j.Failing = rejectedJSON(st)
		writeJSON(v.stdout, j)
		return 1
	}
	fmt.Fprintln(v.stderr, "error: "+rejectedHead)
	for _, l := range rejectedLines(st.Rejected, func(n string) string { return n }) {
		fmt.Fprintln(v.stderr, wrapLine(l))
	}
	for _, l := range rejectedRepair(v.keyFile) {
		fmt.Fprintln(v.stderr, l)
	}
	// "hint:" is laid out with the command so the first line leaves room for it.
	fmt.Fprintln(v.stderr, "hint: "+strings.TrimPrefix(commandLines(append([]string{"hint:"}, v.againUnits()...)), "  hint: "))
	return 1
}

// partial is a generation pushed and not proved on every server: pending, not failed, and said per server.
func (v *applyView) partial(st policyapply.Status) int {
	if st.Rejected != nil {
		return v.rejected(st)
	}
	on, total := onServers(st, st.Generation)
	head := fmt.Sprintf("generation %d reached %d of %d servers; it is pending", st.Generation, on, total)
	reproof := !v.finish && v.unchanged && v.was != 0 && st.Generation == v.was
	if reproof {
		// The file is what is in force: no generation was made. The proof of the one in force failed on some servers.
		// The engine's re-proof carries the failures and the proof, not a server list: count from the failures.
		bad := map[string]bool{}
		for _, f := range st.Failing {
			if f.Server != "" {
				bad[f.Server] = true
			}
		}
		head = fmt.Sprintf("generation %d is in force, but its proof failed", st.Generation)
		if n := len(bad); n > 0 {
			head = fmt.Sprintf("generation %d is in force, but %d %s did not prove it", st.Generation, n, plural(n, "server", "servers"))
		}
	}
	if v.jsonOut {
		j := v.base(outcomePartial, st.Generation, head)
		j.Servers, j.Failing = v.serversJSON(st), append(j.Failing, st.Failing...)
		writeJSON(v.stdout, j)
		return 1
	}
	fmt.Fprintln(v.stderr, "error: "+head)
	for _, l := range serverRows(st, st.Generation, true) {
		fmt.Fprintln(v.stderr, l)
	}
	fmt.Fprintln(v.stderr, "hint: see each server: mashctl policy show")
	if reproof {
		fmt.Fprintln(v.stderr, "hint: prove it again: "+v.applyCmd())
		return 1
	}
	fmt.Fprintln(v.stderr, "hint: when every server answers, finish it: "+v.applyCmd())
	if !v.finish {
		fmt.Fprintln(v.stderr, "      or without the file: mashctl policy apply --finish")
	}
	return 1
}

// refusals is a file the engine refused: "unchanged" is nothing to apply (exit 0), any other is a stop that pushed
// nothing.
func (v *applyView) refusals(list []listset.Refusal, st policyapply.Status) int {
	if slices.ContainsFunc(list, func(r listset.Refusal) bool { return r.Stage == policyapply.StageUnchanged }) {
		return v.nothingToApply(st)
	}
	j := v.base(outcomeRefused, v.was, "")
	j.Refusals = list
	var lines []string
	for _, r := range list {
		lines = append(lines, wrapLine(fmt.Sprintf("  [%s] %s: %s", r.Stage, r.Entry, config.Clean(r.Reason))))
	}
	if v.finish {
		// There is no file to check, so no hint.
		return v.notApplied(j, "the pending generation is refused; nothing was changed", lines, nil)
	}
	return v.notApplied(j, fmt.Sprintf("%s refused; nothing was changed", v.clean), lines, []string{"check the file: mashctl policy check " + v.clean})
}

// finishedElsewhere is apply --finish losing the race: another run moved the generation while this one finished it.
func (v *applyView) finishedElsewhere(inForce uint64) int {
	head := "someone else changed the pending generation; nothing was changed"
	if inForce != 0 {
		head = fmt.Sprintf("generation %d was finished by someone else; nothing was changed", inForce)
	}
	return v.notApplied(v.base(outcomeConflict, inForce, ""), head, nil, []string{"see what is in force: mashctl policy show"})
}

// finishJSON is the --json answer of apply --finish --dry-run: the plan the engine gave, and nothing was pushed.
type finishJSON struct {
	Outcome  string        `json:"outcome"`
	DryRun   bool          `json:"dry_run"`
	Changed  bool          `json:"changed"`
	Plan     *listset.Plan `json:"plan"`
	Warnings []string      `json:"warnings"`
	Unbound  []string      `json:"unbound,omitempty"`
}

// runPolicyFinish is `mashctl policy apply --finish [--dry-run]`: it has the engine finish the pending generation
// without its file (REQ-011). The engine builds that generation's templates onto the newest account record, pushes
// and proves them. Exit codes and outcomes are those of apply; nothing pending, or no stored list set, is exit 1 and
// outcome "refused".
func runPolicyFinish(dry bool, g cliframe.Global, env func(string) string, lookup config.Lookup, stdout, stderr io.Writer) int {
	jsonOut := g.JSON
	cfg, err := loadCtlConfig(env, lookup, true)
	if err != nil {
		return cliframe.ReportFold(stdout, stderr, failErr(err), jsonOut)
	}
	if code := policyApplyStop("", cfg, env, jsonOut, stdout, stderr); code != 0 {
		return code
	}
	ctx := context.Background()
	eng, err := policyConnect(ctx, cfg)
	if err != nil {
		if f := serverAddrNote(err, unchangedNote(dry)); f != nil {
			return cliframe.ReportFold(stdout, stderr, f, jsonOut)
		}
		return cliframe.ReportFold(stdout, stderr, cliframe.Failf("cannot open the policy engine: %s; nothing was changed", config.Clean(err.Error())), jsonOut)
	}
	defer eng.Close()
	var plan *listset.Plan
	st, ferr := eng.Finish(ctx, engine.FinishInput{DryRun: dry, OnPlan: func(p listset.Plan) {
		plan = &p
		if !jsonOut {
			fmt.Fprint(stdout, policydoc.RenderPlan(policydoc.DiffPlan{Plan: p, SizeLimits: policydoc.SizeLimitsDefault}))
		}
	}})
	// Read after the engine: a finished generation is then on every server.
	warnLines, warnings, unbound := finishUnbound(env, lookup, g.Detail)
	for _, l := range warnLines {
		fmt.Fprintln(stderr, l)
	}
	v := &applyView{jsonOut: jsonOut, finish: true, warnings: append([]string{}, warnings...), unbound: unbound, keyFile: operatorKeyFile(cfg, env), global: g, dry: dry, stdout: stdout, stderr: stderr}
	if st.Generation > 0 {
		// The engine finishes the pending generation as the successor of the one in force (it expects Generation-1).
		v.was = st.Generation - 1
	}
	switch {
	case errors.Is(ferr, policyapply.ErrNothingPending):
		return v.notApplied(v.base(outcomeRefused, 0, ""), "no generation is pending; nothing to finish", nil, nil)
	case errors.Is(ferr, policyapply.ErrPendingChanged):
		return v.notApplied(v.base(outcomeConflict, 0, ""), policyapply.ErrPendingChanged.Error()+"; nothing was changed", nil, nil)
	case errors.Is(ferr, policyapply.ErrPendingNotStored):
		return v.notApplied(v.base(outcomeRefused, 0, ""), "the pending generation's file is not stored; nothing was changed", nil,
			[]string{"apply the file that made it: mashctl policy apply FILE"})
	}
	if ferr == nil && st.State == policyapply.StateDryRun && jsonOut {
		writeJSON(stdout, finishJSON{Outcome: outcomeDryRun, DryRun: true, Plan: plan, Warnings: v.warnings, Unbound: v.unbound})
		return 0
	}
	return v.outcome(st, ferr, &applyRun{}, nil, nil)
}

// splitProbesNotRevoked takes the probe-revocation error out of err, which is that error alone or joined with others.
// It returns the error, what is left (nil when nothing is), and whether it was there.
func splitProbesNotRevoked(err error) (pe *engine.ProbesNotRevokedError, rest error, found bool) {
	if err == nil {
		return nil, nil, false
	}
	if p, ok := err.(*engine.ProbesNotRevokedError); ok {
		return p, nil, true
	}
	if w, ok := err.(interface{ Unwrap() error }); ok {
		// A single wrapper: the probes error under it takes the whole chain with it.
		if p, _, ok := splitProbesNotRevoked(w.Unwrap()); ok {
			return p, nil, true
		}
		return nil, err, false
	}
	j, ok := err.(interface{ Unwrap() []error })
	if !ok {
		return nil, err, false
	}
	var left []error
	for _, e := range j.Unwrap() {
		if p, r, ok := splitProbesNotRevoked(e); ok {
			pe, found = p, true
			if r != nil {
				left = append(left, r)
			}
			continue
		}
		left = append(left, e)
	}
	if !found {
		return nil, err, false
	}
	return pe, errors.Join(left...), true
}

// probesWarning is the warning for credentials the gate minted and could not revoke: it names them.
func probesWarning(pe *engine.ProbesNotRevokedError) string {
	if len(pe.Credentials) == 0 && len(pe.NotRecorded) > 0 {
		keys := make([]string, len(pe.NotRecorded))
		for i, k := range pe.NotRecorded {
			keys[i] = config.Clean(k)
		}
		return "the probe credentials are revoked, but the issue record could not be updated: " + config.Clean(pe.Err.Error()) +
			"; not recorded: " + strings.Join(keys, ", ")
	}
	w := "could not revoke the probe credentials: " + config.Clean(pe.Err.Error())
	if len(pe.Credentials) > 0 {
		creds := make([]string, len(pe.Credentials))
		for i, c := range pe.Credentials {
			creds[i] = config.Clean(c)
		}
		w += "; still live: " + strings.Join(creds, ", ")
	}
	return w
}
