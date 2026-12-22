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
	"github.com/bogworks/mash/internal/echo"
	"github.com/bogworks/mash/internal/features"
	"github.com/bogworks/mash/internal/policycheck"
)

// policyFeature is the experimental switch that puts `mashctl policy` on the command line (ADR 0214). With it off the
// verb does not exist: it is not dispatched, listed in help or described in the specification, and it answers as any
// name mashctl does not know.
const policyFeature = "policy"

// policySwitchOn reads the switch the way ADR 0214 says: MASH_FEATURES, else config.json "features". mashctl has no
// --feature flag. A configuration that does not load leaves the environment's answer, and then off.
func policySwitchOn(env func(string) string, lookup config.Lookup) bool {
	cfg, _ := loadConfig(env, lookup)
	if cfg.Features.Has(policyFeature) {
		return true
	}
	v, _ := lookup("MASH_FEATURES")
	return features.Resolve(nil, v, nil).Has(policyFeature)
}

const policyUsage = `Usage: mashctl policy check FILE [--json] [--detail]
       mashctl policy plan FILE [--offline] [--json] [--detail]
       mashctl policy apply FILE [--dry-run] [--block-recent-senders]
                             [--expect-generation N] [--server URL] [--json]
       mashctl policy apply --finish [--dry-run] [--server URL] [--json]
       mashctl policy show [--server URL] [--json] [--detail]
       mashctl policy explain FROM TO [--verb V] [--file FILE] [--json]
  FILE       the policy file; check reads only this file, no server
  --offline  plan: show what the file compiles to; ask no server
  --server   plan, apply and show ask these servers; without it, those of
             config.json
  --dry-run  apply: print the plan and change nothing
  --block-recent-senders
             apply: go on although mail of the last 7 days would be cut off
  --expect-generation N
             apply: push nothing unless generation N is in force (0: none)
  --finish   apply: finish the pending generation; no file needed
  --json     print the result as JSON
  --detail   check and plan also print what the file will do (info
             lines); show also prints the endpoints and the latest apply
Example:
  mashctl policy check policy.json
  mashctl policy plan policy.json --offline
  mashctl policy apply policy.json --dry-run
  mashctl policy show
  mashctl policy explain acme.ops.alice acme.dev.carol --verb mail
`

// policyMinimalFile is the hint of check with no file: a file to start from, for the configured owner or, when there
// is none, with <owner> to replace: that is not a valid name, so a copy that was not edited does not pass.
func policyMinimalFile(owner string) string {
	note := ""
	if owner == "" {
		owner = "<owner>"
		note = "\n  (replace <owner> with your owner, the first part of an address such as alice.dev.design)"
	}
	return fmt.Sprintf(`a minimal file to start from (verbs: mail, prompt, status, heartbeat):%[2]s
  { "schema": "mash.groups/1", "owner": %[1]q,
    "rules": [ { "verbs": ["mail", "prompt"], "from": "ops", "to": "dev" } ],
    "exceptions": [ { "from": "%[1]s.ops.alice", "to": "%[1]s.dev.carol",
                      "effect": "deny", "note": "why it exists" } ] }`, owner, note)
}

// policyCommand runs `mashctl policy` when it is on the command line: built with the policy tag (the engine is not
// linked into a release without it, the release guard) and with the switch on. ok is false otherwise.
func policyCommand(args []string, g cliframe.Global, env func(string) string, lookup config.Lookup, stdout, stderr io.Writer) (code int, ok bool) {
	if !policySwitchOn(env, lookup) {
		return 0, false
	}
	return runPolicy(args, g, env, lookup, stdout, stderr), true
}

// runPolicy is `mashctl policy`, reached only with the switch on.
func runPolicy(args []string, g cliframe.Global, env func(string) string, lookup config.Lookup, stdout, stderr io.Writer) int {
	g.JSON = g.JSON || jsonRequested(args) // --json=true is refused, and the refusal is in JSON (ADR 0242)
	jsonOut := g.JSON
	if len(args) > 0 && (args[0] == "-h" || args[0] == "--help" || args[0] == "help") {
		fmt.Fprint(stdout, policyUsage)
		return 0
	}
	if len(args) > 0 && args[0] == "plan" {
		return runPolicyPlan(args[1:], g, env, lookup, stdout, stderr)
	}
	if len(args) > 0 && args[0] == "apply" {
		return runPolicyApply(args[1:], g, env, lookup, stdout, stderr)
	}
	if len(args) > 0 && args[0] == "show" {
		return runPolicyShow(args[1:], g, env, lookup, stdout, stderr)
	}
	if len(args) > 0 && args[0] == "explain" {
		return runPolicyExplain(args[1:], g, env, lookup, stdout, stderr)
	}
	if len(args) == 0 {
		return cliframe.ReportFold(stdout, stderr, needsVerb("policy"), jsonOut)
	}
	if args[0] != "check" {
		if strings.HasPrefix(args[0], "-") && args[0] != "-" {
			return cliframe.ReportFold(stdout, stderr, unknownFlag(args[0]).WithHint(policyHint("")), jsonOut)
		}
		return cliframe.ReportFold(stdout, stderr, unknownCommand(args[0], policyHint("")), jsonOut)
	}
	return runPolicyCheck(args[1:], g, env, lookup, stdout, stderr)
}

// policyCheckJSON is the --json answer of check. The detail fields are present only with --detail.
type policyCheckJSON struct {
	File        string             `json:"file"`
	Valid       bool               `json:"valid"`
	Errors      int                `json:"errors"`
	Warnings    int                `json:"warnings"`
	Compared    bool               `json:"compared_with_servers"`
	Diagnostics []policycheck.Diag `json:"diagnostics"`
	Owner       *string            `json:"owner,omitempty"`
	Rules       *int               `json:"rules,omitempty"`
	Exceptions  *int               `json:"exceptions,omitempty"`
}

// runPolicyCheck is `mashctl policy check FILE`: it reads the file and nothing else. Exit 0 valid, 1 invalid, 2 wrong
// command line. Results go to stdout; error, warning, info and hint lines go to stderr.
func runPolicyCheck(args []string, g cliframe.Global, env func(string) string, lookup config.Lookup, stdout, stderr io.Writer) int {
	jsonOut, detail := g.JSON, g.Detail
	if len(args) > 0 && (args[0] == "-h" || args[0] == "--help") {
		fmt.Fprint(stdout, policyUsage)
		return 0
	}
	var files []string
	for _, a := range args {
		if strings.HasPrefix(a, "-") && a != "-" {
			return cliframe.ReportFold(stdout, stderr, unknownFlag(a).WithHint(policyHint("check")), jsonOut)
		}
		files = append(files, a)
	}
	switch {
	case g.Set["--server"]:
		return cliframe.ReportFold(stdout, stderr, cliframe.Usagef("check reads only the file and takes no --server").WithHint(policyHint("check")), jsonOut)
	case len(files) == 0:
		c0, _ := loadConfig(env, lookup) // only the owner, for the example
		owner := c0.Owner
		return cliframe.ReportFold(stdout, stderr, cliframe.Usagef("check needs a policy file: mashctl policy check FILE").WithHint(policyMinimalFile(owner)), jsonOut)
	case len(files) > 1:
		return cliframe.ReportFold(stdout, stderr, cliframe.Usagef("check takes one file").WithHint(policyHint("check")), jsonOut)
	}
	file := files[0]
	src, err := os.ReadFile(file)
	if err != nil {
		var pe *fs.PathError
		if errors.As(err, &pe) {
			err = pe.Err
		}
		return cliframe.Report(stdout, stderr, cliframe.Failf("cannot read %s: %s", echo.Path(config.Clean(file)), echo.PathError(file, err)), jsonOut)
	}
	cfg, err := loadConfig(env, lookup) // only the owner is wanted, but a configuration that does not load is refused: no owner would pass any file
	if err != nil {
		return cliframe.Report(stdout, stderr, err, jsonOut)
	}
	res := policycheck.Check(src, policycheck.Options{File: echo.Path(file), Owner: cfg.Owner})
	code := 0
	if !res.Valid() {
		code = 1
	}
	if jsonOut {
		out := policyCheckJSON{File: echo.Path(file), Valid: res.Valid(), Errors: res.Errors, Warnings: res.Warnings, Diagnostics: []policycheck.Diag{}}
		for _, d := range res.Diags {
			if d.Severity != policycheck.Info || detail {
				out.Diagnostics = append(out.Diagnostics, d)
			}
		}
		if detail && res.Decoded {
			out.Owner, out.Rules, out.Exceptions = &res.Owner, &res.Rules, &res.Exceptions
		}
		writeJSON(stdout, out)
		return code
	}
	for _, l := range res.Lines(detail) {
		fmt.Fprintln(stderr, l)
	}
	fmt.Fprintln(stdout, res.Summary())
	if detail && res.Decoded {
		fmt.Fprintf(stdout, "owner: %s\nrules: %d\nexceptions: %d\n", config.Clean(res.Owner), res.Rules, res.Exceptions)
	}
	return code
}

// policyHint is the hint of a usage error of `mashctl policy`: the help of the verb the person was in, or of the group
// when verb is empty (ADR 0242).
func policyHint(verb string) string {
	if verb == "" {
		return "mashctl policy --help"
	}
	return "mashctl policy " + verb + " --help"
}
