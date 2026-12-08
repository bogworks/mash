//go:build policy

package main

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"strings"

	"github.com/bogworks/mash/internal/cliframe"
	"github.com/bogworks/mash/internal/config"
	"github.com/bogworks/mash/internal/listset"
	"github.com/bogworks/mash/internal/policycheck"
)

const (
	planOfflineWarning = "offline: nothing compared with the servers; nothing was changed"
	planSizeLine       = "size: not measured offline; plan without --offline prints the size and room left"
	planLastLine       = "nothing was changed"
)

// policyPlanJSON is the --json answer of plan --offline. The field names are provisional until REQ-012 is ratified.
type policyPlanJSON struct {
	File      string                      `json:"file"`
	Valid     bool                        `json:"valid"`
	Offline   bool                        `json:"offline"`
	Compared  bool                        `json:"compared_with_servers"`
	Warnings  []string                    `json:"warnings"`
	Groups    []policycheck.GroupLines    `json:"groups"`
	Endpoints []policycheck.EndpointLines `json:"endpoints"`
	Changed   bool                        `json:"changed"`
}

// runPolicyPlan is `mashctl policy plan FILE [--offline]`. It runs the checks of `check` first. Without --offline it
// would compare the file with the servers; this build cannot ask them yet, so it says so and exits 1. With --offline it
// prints what the file compiles to and changes nothing. Exit 0 ok, 1 invalid or not possible, 2 wrong command line.
func runPolicyPlan(args []string, g cliframe.Global, env func(string) string, lookup config.Lookup, stdout, stderr io.Writer) int {
	jsonOut, detail := g.JSON, g.Detail
	if len(args) > 0 && (args[0] == "-h" || args[0] == "--help") {
		fmt.Fprint(stdout, policyUsage)
		return 0
	}
	var files []string
	offline := false
	for _, a := range args {
		switch {
		case a == "--offline":
			offline = true
		case strings.HasPrefix(a, "-") && a != "-":
			return cliframe.Report(stdout, stderr, unknownFlag(a), jsonOut)
		default:
			files = append(files, a)
		}
	}
	switch {
	case g.Set["--server"]:
		return cliframe.Report(stdout, stderr, cliframe.Usagef("plan takes the servers from the configuration, not --server").WithHint("mashctl policy plan FILE"), jsonOut)
	case len(files) == 0:
		c0, _ := loadConfig(env, lookup) // only the owner, for the example
		return cliframe.Report(stdout, stderr, cliframe.Usagef("plan needs a policy file: mashctl policy plan FILE").WithHint(policyMinimalFile(c0.Owner)), jsonOut)
	case len(files) > 1:
		return cliframe.Report(stdout, stderr, cliframe.Usagef("plan takes one file").WithHint("mashctl policy plan FILE"), jsonOut)
	}
	file := files[0]
	src, err := os.ReadFile(file)
	if err != nil {
		var pe *fs.PathError
		if errors.As(err, &pe) {
			err = pe.Err
		}
		return cliframe.Report(stdout, stderr, cliframe.Failf("cannot read %s: %s", config.Clean(file), err), jsonOut)
	}
	cfg, err := loadConfig(env, lookup) // a configuration that does not load is refused, as check does
	if err != nil {
		return cliframe.Report(stdout, stderr, err, jsonOut)
	}
	res, low := policycheck.Lowered(src, policycheck.Options{File: file, Owner: cfg.Owner})
	if !res.Valid() || low == nil {
		// No plan: the diagnostics are check's, in its form.
		if jsonOut {
			out := policyCheckJSON{File: file, Errors: res.Errors, Warnings: res.Warnings, Diagnostics: []policycheck.Diag{}}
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

	if !offline {
		// The seam for the comparison with the servers: it comes here, before the offline output, and prints the
		// plan the contract shows. Until then there is nothing to ask.
		if !jsonOut {
			for _, l := range res.Lines(detail) {
				fmt.Fprintln(stderr, l)
			}
		}
		return cliframe.Report(stdout, stderr, cliframe.Failf("plan needs the servers, which this build cannot ask yet").
			WithHint("to see what the file compiles to: mashctl policy plan "+config.Clean(file)+" --offline"), jsonOut)
	}

	if jsonOut {
		out := policyPlanJSON{File: file, Valid: true, Offline: true, Warnings: []string{},
			Groups: low.Groups, Endpoints: low.Endpoints}
		for _, d := range res.Diags {
			if d.Severity == policycheck.Warning || (detail && d.Severity == policycheck.Info) {
				out.Warnings = append(out.Warnings, d.Headline())
			}
		}
		out.Warnings = append(out.Warnings, planOfflineWarning)
		for _, u := range low.Uncovered {
			out.Warnings = append(out.Warnings, strings.TrimPrefix(u.Warning(), "warning: "))
		}
		writeJSON(stdout, out)
		return 0
	}
	for _, l := range res.Lines(detail) {
		fmt.Fprintln(stderr, l)
	}
	fmt.Fprintln(stderr, "warning: "+planOfflineWarning)
	for _, l := range uncoveredLines(low.Uncovered, detail) {
		fmt.Fprintln(stderr, l)
	}
	fmt.Fprintf(stdout, "%s compiles to these lines (NATS form), besides each endpoint's fixed lines:\n", config.Clean(file))
	for _, l := range planTextLines(low) {
		fmt.Fprintln(stdout, l)
	}
	fmt.Fprintln(stdout, planSizeLine)
	fmt.Fprintln(stdout, planLastLine)
	return 0
}

// planTextLines is the body of the offline plan: the lines every endpoint of a group has under `each GROUP endpoint:`,
// then the lines only one endpoint has under its address. Stand-in endpoints are not listed.
func planTextLines(low *policycheck.Lowering) []string {
	type block struct {
		label string
		lines []policycheck.Line
	}
	var blocks []block
	for _, g := range low.Groups {
		blocks = append(blocks, block{"each " + g.Group + " endpoint:", g.Lines})
	}
	for _, e := range low.Endpoints {
		if !e.StandIn && len(e.Own) > 0 {
			blocks = append(blocks, block{e.Address + ":", e.Own})
		}
	}
	if len(blocks) == 0 {
		return []string{"  (none)"}
	}
	width := 0
	for _, b := range blocks {
		width = max(width, len(b.label))
	}
	var out []string
	for _, b := range blocks {
		for i, l := range b.lines {
			label := ""
			if i == 0 {
				label = b.label
			}
			out = append(out, fmt.Sprintf("  %-*s %-3s %-5s %s", width, label, l.Dir, l.Effect, l.Subject))
		}
	}
	return out
}

// uncoveredLines is the stderr text for uncovered groups, for tests of the wording without a file that has one.
func uncoveredLines(us []listset.Uncovered, detail bool) []string {
	var out []string
	for _, u := range us {
		out = append(out, u.Warning())
		if detail {
			out = append(out, fmt.Sprintf("in %s: %s", u.Group, strings.Join(u.Endpoints, ", ")))
		}
	}
	return out
}
