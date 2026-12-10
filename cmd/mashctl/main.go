// Command mashctl administers a mash deployment: it creates the directory and lease buckets, sets endpoint metadata,
// and prints limits and the NATS permissions an endpoint user needs.
// It needs admin credentials (MASH_ADMIN_CREDS); the endpoint CLI is mash.
package main

import (
	"fmt"
	"io"
	"os"
	"regexp"
	"slices"
	"strings"

	"github.com/bogworks/mash/internal/cliframe"
	"github.com/bogworks/mash/internal/cmdcore"
	"github.com/bogworks/mash/internal/config"
	"github.com/bogworks/mash/internal/ctl"
)

// helpFrame is the global options `mashctl --help` lists. The descriptions are the specification's.
var helpFrame = cmdcore.Frame{Tool: "mashctl", Globals: []cmdcore.HelpOption{
	{Flag: "--server", Value: "url", Desc: "The server address. May be given more than once."},
	{Flag: "--creds", Value: "path", Desc: "The administrator's creds file."},
	{Flag: "--ca", Value: "path", Desc: "The certificate authority's certificate, when the server uses its own."},
	{Flag: "--config-dir", Value: "path", Desc: "The configuration folder. Default: ~/.config/mash."},
	{Flag: cliframe.DetailFlag, Desc: "Print the fuller answer: after the usual line, more as 'label: value' lines; with --json, the fuller object."},
	{Flag: "--json", Desc: "Print the result as JSON."},
	{Flag: "--no-color", Desc: "Never use color."},
	{Flag: "--help", Short: "-h", Desc: "Show help for the command."},
}}

func main() {
	os.Exit(run(os.Args[1:], os.Getenv, os.LookupEnv, os.Stdout, os.Stderr))
}

// run is main with its environment injected, for tests. The encryption override is checked once, here, before any
// command dispatches: a removed name or a bad value is refused for every command (exit 1, help and version included),
// and while the override is on every command prints the warning on stderr, once.
func run(args []string, env func(string) string, lookup config.Lookup, stdout, stderr io.Writer) int {
	return runVerbs(args, env, lookup, stdout, stderr)
}

func runVerbs(args []string, env func(string) string, lookup config.Lookup, stdout, stderr io.Writer) int {
	// The encryption override is the very first thing checked, before any argument is read (bare `mashctl`, a removed
	// command, a bad flag): a removed name or a bad value is refused (exit 1), and while the override is on every
	// invocation prints the warning on stderr, once.
	config.WarnSkipEncryption(lookup, stderr)
	if skipErr := config.CheckSkipEncryption(lookup, config.HomeDir(env)); skipErr != nil {
		return cliframe.ReportFold(stdout, stderr, cliframe.Failf("%s", skipErr.Msg()).WithHint(skipErr.Hint()), slices.Contains(args, "--json"))
	}
	if len(args) == 0 {
		return cliframe.ReportFold(stdout, stderr, cliframe.Usagef("mashctl needs a verb").WithHint("mashctl --help"), false)
	}
	if replacement, ok := removedCommands[args[0]]; ok { // before any flag, config or dispatch: nothing runs
		return cliframe.ReportFold(stdout, stderr, cliframe.Usagef("%s was removed", args[0]).WithHint(replacement), jsonRequested(args[1:]))
	}
	if args[0] == "--version" { // `mashctl --version` is `mashctl version`
		args = append([]string{"version"}, args[1:]...)
	}
	// The global options are taken out of the arguments wherever they stand; a flag shadows its environment variable.
	spec := cliframe.Spec{Tool: "mashctl", CredsEnv: "MASH_ADMIN_CREDS", CredsKey: "admin_creds"}
	global, rest0, gerr := cliframe.ExtractOwning(spec, args, map[string][]string{"endpoint": {"--json"}, "doctor": {"--json"}, "version": {"--json"}, "init": {"--json"}, "status": {"--json"}, "limits": {"--json"}}) // these parse their own
	if gerr != nil {                                                                                                                                                                                                    // a global flag without its value: the same error shape as every other usage error
		return cliframe.ReportFold(stdout, stderr, cliframe.Usagef("%s", gerr.Error()).WithHint(verbHint(args)), jsonRequested(args))
	}
	if len(rest0) == 0 {
		return cliframe.ReportFold(stdout, stderr, cliframe.Usagef("mashctl needs a verb").WithHint("mashctl --help"), global.JSON)
	}
	args = rest0
	env, lookup = global.Shadow(spec, env, lookup)
	if skipErr := config.CheckSkipEncryption(lookup, config.HomeDir(env)); skipErr != nil { // a --config-dir flag may point at a file with the removed key: refusal only, the warning is out
		return cliframe.ReportFold(stdout, stderr, cliframe.Failf("%s", skipErr.Msg()).WithHint(skipErr.Hint()), jsonRequested(args[1:]) || global.JSON)
	}
	switch args[0] {
	case "version":
		return runVersion(args[1:], stdout, stderr)
	case "help", "-h", "--help":
		fmt.Fprint(stdout, ctl.TopHelp("mashctl", cmdcore.Glossary, cmdcore.GlobalOptionsUnder(helpFrame, "Global options (before or after the verb):")+"\n\nRun mashctl <command> --help for a command's options."))
		return 0
	}
	if args[0] == "policy" { // experimental (ADR 0214, 0231): built with the policy tag and switched on, else an unknown command
		if code, ok := policyCommand(args[1:], global, env, lookup, stdout, stderr); ok {
			return code
		}
	}
	if args[0] == "doctor" && (helpRequested(args[0], args[1:]) || helpAsked(args[1:])) { // its usage is its own text; its words are flags, so help anywhere
		fmt.Fprint(stdout, doctorUsage)
		return 0
	}
	if isVerb(args[0]) && args[0] != "endpoint" && (helpRequested(args[0], args[1:]) || args[0] == "status" && helpAsked(args[1:])) { // before any dispatch or config load: help changes nothing
		fmt.Fprint(stdout, verbUsage(args))
		return 0
	}
	if isVerb(args[0]) && args[0] != "doctor" && args[0] != "endpoint" && !helpAsked(args[1:]) { // doctor reports a bad setting as a row; for endpoint --endpoint is the owner selector; help changes nothing
		if e := badEndpointValue(lookup, args); e != nil {
			return cliframe.ReportFold(stdout, stderr, e, jsonRequested(args[1:]) || global.JSON)
		}
	}
	switch args[0] {
	case "init": // takes over a server you already run, from a setup file
		return runInit(args[1:], global, env, lookup, stdout, stderr)
	case "status":
		return runStatus(args[1:], global, env, lookup, stdout, stderr)
	case "limits":
		return runLimits(args[1:], global, env, lookup, stdout, stderr)
	case "doctor": // read-only: checks the server, the storage, the records and the connected keys; changes nothing
		return runDoctor(args[1:], global, env, lookup, stdout, stderr)
	case "endpoint":
		return runEndpoint(args[1:], global, env, lookup, stdout, stderr)
	default:
		// Every usage error is `error: <what>` and the help of the verb the person was in (ADR 0242).
		if strings.HasPrefix(args[0], "-") && args[0] != "-" { // a flag that does not exist: its name only, never a value after `=`
			return cliframe.ReportFold(stdout, stderr, unknownFlag(args[0]).WithHint(verbHint(args)), jsonRequested(args[1:]) || global.JSON)
		}
		return cliframe.ReportFold(stdout, stderr, unknownCommand(args[0], "mashctl --help"), jsonRequested(args[1:]) || global.JSON)
	}
}

// usageShown is an argument as a usage error names it: through config.Clean, and cut at 40 characters so that the
// error line fits 80 columns however long the argument is.
func usageShown(s string) string {
	s = config.Clean(s)
	if r := []rune(s); len(r) > 40 {
		return string(r[:40]) + "..."
	}
	return s
}

// secretShaped matches what a person may have pasted into the wrong place: an NKey seed, a JWT, a URL with a user.
var secretShaped = regexp.MustCompile(`^S[A-Z]{3}[A-Z0-9]{20,}|^eyJ|://[^/]*@`)

// unknownWord is a word the person typed that is not an argument or a command, as an error names it: not at all when
// it is longer than 40 characters or looks like a secret, else through usageShown.
func unknownWord(kind, w string) *cliframe.Error {
	if len([]rune(w)) > 40 || secretShaped.MatchString(w) {
		return cliframe.Usagef("unknown %s", kind)
	}
	return cliframe.Usagef("unknown %s %q", kind, usageShown(w))
}

// unknownArgument is the one error for a stray argument.
func unknownArgument(a string) *cliframe.Error { return unknownWord("argument", a) }

// unknownFlag is the one error for a flag that does not exist, wherever it stands: its name only, never a value after
// `=`. `--` is not supported, `-` (stdin to some tools) is an argument none of the commands takes, and a flag that
// exists and takes no value is told so. The caller adds the hint, the help of the verb the person was in.
func unknownFlag(a string) *cliframe.Error {
	name, _, hasValue := strings.Cut(a, "=")
	switch {
	case a == "--":
		return cliframe.Usagef("-- is not supported")
	case a == "-":
		return unknownArgument(a)
	case hasValue && (name == "--json" || name == cliframe.DetailFlag || name == "--no-color"):
		return noValueFlag(name)
	}
	return cliframe.Usagef("unknown flag %s", usageShown(name))
}

// noValueFlag is the error of a flag that takes no value, given one (--detail=x).
func noValueFlag(name string) *cliframe.Error { return cliframe.Usagef("%s takes no value", name) }

// unknownCommand is the one error for a word that is not a verb of the tool or of a group, with the group's help as
// its hint.
func unknownCommand(word, hint string) *cliframe.Error {
	if word == "-" {
		return unknownArgument(word).WithHint(hint)
	}
	return unknownWord("command", word).WithHint(hint)
}

// needsVerb is the one error for a verb group run with nothing after it.
func needsVerb(group string) *cliframe.Error {
	return cliframe.Usagef("%s needs a verb", group).WithHint("mashctl " + group + " --help")
}

// verbHint is the hint of a usage error found before the verb is known to the code that found it: the help of the
// first verb among args, with its sub-verb when it has one (`mashctl endpoint show --help`), else the help of mashctl.
func verbHint(args []string) string {
	for i, a := range args {
		if i > 0 && globalTakesValue(args[i-1]) {
			continue // the value of a global option, not a verb
		}
		if !isVerb(a) && a != "version" {
			continue
		}
		words := a
		if i+1 < len(args) {
			next := args[i+1]
			if a == "limits" && (next == "show" || next == "apply") || a == "endpoint" && isEndpointVerb(next) {
				words += " " + next
			}
		}
		return "mashctl " + words + " --help"
	}
	return "mashctl --help"
}

// groupArgs reads the arguments of a verb group (endpoint, limits). A --json written between the group and its verb
// is a global option like any other: it moves to just after the verb, where the verb parses it, so that a flag that
// needs a value and has none at the end of the line is the one named, not --json. With nothing after it the group has
// no verb, and the answer is JSON.
func groupArgs(args []string, g cliframe.Global) ([]string, cliframe.Global) {
	n := 0
	for n < len(args) && args[n] == "--json" {
		n++
	}
	switch {
	case n == 0:
		return args, g
	case n == len(args):
		g.JSON = true
		return nil, g
	}
	rest := args[n:]
	if len(rest) > 1 && (rest[1] == "-h" || rest[1] == "--help") { // help is read from the first word after the verb
		return append(append([]string{}, rest...), "--json"), g
	}
	out := append([]string{rest[0], "--json"}, rest[1:]...)
	return out, g
}

// isEndpointVerb reports whether name is a verb of `mashctl endpoint`.
func isEndpointVerb(name string) bool {
	for _, v := range endpointVerbTable {
		if v.name == name {
			return true
		}
	}
	return false
}

// helpRequested reports whether -h or --help is the first argument after the verb, or, for a verb with sub-verbs
// (`limits show`), the first argument after the sub-verb. Text further along is never read for help:
// a value, a note or a message may contain the words.
func helpRequested(verb string, args []string) bool {
	isHelp := func(a string) bool { return a == "-h" || a == "--help" }
	if len(args) > 0 && isHelp(args[0]) {
		return true
	}
	if verb == "limits" && len(args) > 1 && !strings.HasPrefix(args[0], "-") && isHelp(args[1]) {
		return true
	}
	return false
}

// verbUsage is the lines of the mashctl usage for the verb in args (with the wrapped lines under them): those that begin with its first two words
// when some do (`limits show`), else with its first word; the whole usage when none does (a verb
// whose usage lives in its own file).
func verbUsage(args []string) string {
	words := []string{args[0]}
	if len(args) > 1 && !strings.HasPrefix(args[1], "-") {
		words = append(words, args[1])
	}
	for n := len(words); n > 0; n-- {
		prefix := "  mashctl " + strings.Join(words[:n], " ")
		var b strings.Builder
		own := false // the lines under a command line (a wrapped option list, the description) belong to it
		for _, l := range strings.SplitAfter(ctl.Usage("mashctl"), "\n") {
			if strings.HasPrefix(l, "  mashctl ") {
				rest, ok := strings.CutPrefix(l, prefix)
				own = ok && (rest == "" || rest[0] == ' ' || rest[0] == '\n')
			} else if !strings.HasPrefix(l, "    ") {
				own = false
			}
			if own {
				b.WriteString(l)
			}
		}
		if b.Len() > 0 {
			return "Usage:\n" + b.String()
		}
	}
	return ctl.Usage("mashctl")
}

// isVerb reports whether name is a verb run dispatches.
func isVerb(name string) bool {
	switch name {
	case "doctor", "endpoint", "init", "limits", "status":
		return true
	}
	return false
}

// removedCommands are the verbs `endpoint` replaced. They run nothing and name the replacement; they are not aliases.
// The value is the command that replaces each, the hint of the usage error.
var removedCommands = map[string]string{
	"add":     "mashctl endpoint create <address>",
	"reissue": "mashctl endpoint reissue <address>",
	"retire":  "mashctl endpoint delete <address>",
}

// globalTakesValue reports whether a is a global option that is followed by its value as a separate word.
func globalTakesValue(a string) bool {
	switch a {
	case "--endpoint", "--creds", "--server", "--ca", "--config-dir":
		return true
	}
	return false
}
