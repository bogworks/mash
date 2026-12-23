//go:build policy

package main

import (
	"errors"
	"io"
	"maps"
	"path/filepath"
	"slices"
	"strings"

	"github.com/bogworks/mash/internal/apply"
	"github.com/bogworks/mash/internal/cellwidth"
	"github.com/bogworks/mash/internal/cliframe"
	"github.com/bogworks/mash/internal/config"
	"github.com/bogworks/mash/internal/ctlkeys"
	"github.com/bogworks/mash/internal/echo"
	"github.com/bogworks/mash/internal/policyapply"
)

// policyApplyStop is REQ-013: apply (and apply --finish) needs the operator key, and says so first, before the file is
// read, a plan is made or a server is asked. It returns 0 when the key is there, else the exit code after printing the
// stop (--json: outcome "refused", the same message). file is the file the person named, "" for --finish.
func policyApplyStop(file string, cfg config.Config, env func(string) string, jsonOut bool, stdout, stderr io.Writer) int {
	dir, err := operatorKeyProbe(cfg, env)
	if err == nil {
		return 0
	}
	if !errors.Is(err, ctlkeys.ErrNoOperatorKey) {
		return cliframe.Report(stdout, stderr, cliframe.Failf("cannot read the operator key: %s; nothing was changed", config.Clean(err.Error())), jsonOut)
	}
	head := foldNoOperatorHead("not applied: ", "; nothing was changed", dir, "\n  nothing was changed")
	v := &applyView{jsonOut: jsonOut, finish: file == "", file: file, clean: echo.Path(config.Clean(file)), warnings: []string{}, stdout: stdout, stderr: stderr}
	return v.notApplied(v.base(outcomeRefused, 0, ""), head, noOperatorLines, []string{"mashctl init --config FILE"})
}

var noOperatorLines = []string{
	"  on your own servers, add \"operator_key\" to your setup file",
	"  (a hosted account has no policy: the provider holds that key)",
}

// operatorKeyProbe looks for the operator key in the key store; it returns the folder (cleaned for display) and the
// error, which wraps ctlkeys.ErrNoOperatorKey when the store has no operator key.
func operatorKeyProbe(cfg config.Config, env func(string) string) (string, error) {
	dir, err := ctlkeys.DirFor(cfg, env)
	if err == nil {
		var ks *ctlkeys.Authority
		if ks, err = ctlkeys.Open(dir, cfg.SigningKeyPub); err == nil {
			_, _, err = ks.Operator()
		}
	}
	return config.Clean(dir), err
}

// foldNoOperatorHead is "no operator key in DIR<tail>" under prefix, folded to 80 columns: the folder moves to its own
// line when the line is too long, and a long tail (tail2) moves below it when the folder line is still too long.
func foldNoOperatorHead(prefix, tail, d, tail2 string) string {
	head := "no operator key in " + d + tail
	if cellwidth.String(prefix+head) > cliframe.FoldWidth {
		head = "no operator key in\n  " + d + tail
		if cellwidth.String("  "+d+tail) > cliframe.FoldWidth {
			head = "no operator key in\n  " + d + tail2
		}
	}
	return head
}

// policyReadStop is the stop of plan (with servers) and show, which verify the account JWT with the operator trust: a
// key store with no operator key is said plainly, before any server is asked. It returns nil when the key is there or
// when the probe fails some other way (the command's own error says that).
func policyReadStop(cfg config.Config, env func(string) string) error {
	dir, err := operatorKeyProbe(cfg, env)
	if !errors.Is(err, ctlkeys.ErrNoOperatorKey) {
		return nil
	}
	head := foldNoOperatorHead("error: ", "", dir, "")
	return cliframe.Failf("%s\n%s", head, strings.Join(noOperatorLines, "\n")).WithHint("mashctl init --config FILE")
}

// The words of a write whose record the servers did not apply (REQ-011; docs/policy-enforcement.md, "A wrong key").
const rejectedHead = "no server applied the account record mashctl pushed; it is not in force"

var rejectedCause = []string{
	"  the likely cause: the key in the key store is not the operator key",
	"  do not restart a server before the repair: it would load that record",
	"  and refuse every endpoint of the account",
}

// rejectedLines is one row per server, then the likely cause and the warning. row names a server.
func rejectedLines(pe *policyapply.PartialWriteError, row func(string) string) []string {
	text := map[string]string{}
	for _, n := range pe.Took { // proved by the stored record only: no loaded server applies the pushed one
		text[n] = "has not loaded the account; it stores that record"
	}
	for n, why := range pe.NotTook {
		if strings.HasPrefix(why, "applies another record") {
			why = "still applies the record before this write"
		}
		text[n] = why
	}
	var lines []string
	for _, n := range slices.Sorted(maps.Keys(text)) {
		lines = append(lines, "  "+config.Clean(row(n))+"  "+config.Clean(text[n]))
	}
	return append(lines, rejectedCause...)
}

// operatorKeyFile is the operator key file of the key store, as shown to the person.
func operatorKeyFile(cfg config.Config, env func(string) string) string {
	dir, err := ctlkeys.DirFor(cfg, env)
	if err != nil {
		return "the key store"
	}
	return config.Clean(filepath.Join(dir, "operator.nk"))
}

// rejectedRepair is the way back, up to the command to run again.
func rejectedRepair(keyFile string) string {
	head := "replace the key in " + keyFile
	if cellwidth.String("hint: "+head) > cliframe.FoldWidth {
		head = "replace the key in\n  " + keyFile
	}
	return head + "\n  with the operator key, then run the same command again"
}

// runAgain is the command the person ran, as units that are not split over lines: words are the command and its own
// arguments, and the global flags the person gave follow. A value that must not be shown is a placeholder.
func runAgain(g cliframe.Global, jsonOut bool, words ...string) []string {
	add := func(flag, value, placeholder string) {
		words = append(words, flagWord(flag, value, placeholder))
	}
	if g.Set["--config-dir"] {
		add("--config-dir", g.ConfigDir, "PATH")
	}
	for _, s := range g.Servers {
		if strings.Contains(s, "@") { // a user, and maybe a password, before the host
			s = ""
		}
		add("--server", s, "URL")
	}
	if g.Set["--creds"] {
		add("--creds", g.Creds, "PATH")
	}
	if g.Set["--ca"] {
		add("--ca", g.CA, "PATH")
	}
	if g.Set["--endpoint"] {
		add("--endpoint", g.Endpoint, "ADDRESS")
	}
	if g.Detail {
		words = append(words, cliframe.DetailFlag)
	}
	if jsonOut {
		words = append(words, "--json")
	}
	if g.Set["--no-color"] {
		words = append(words, "--no-color")
	}
	return words
}

// flagWord is flag and its value as one unit of the command. A value that begins with a dash is joined with "=": the
// parser takes it in no other form.
func flagWord(flag, value, placeholder string) string {
	sep := " "
	if strings.HasPrefix(value, "-") {
		sep = "="
	}
	return flag + sep + againWord(value, placeholder)
}

// againWord is value as one word of a shell command, or placeholder when it is empty or must not be shown.
func againWord(value, placeholder string) string {
	v := config.Escape(value) // not cut: the command is run again as printed
	if v == "" || echo.Path(v) != v {
		return placeholder
	}
	return shellQuote(v)
}

// commandLines lays units out as a command in lines of 80 columns, each but the last ending in a backslash.
func commandLines(units []string) string {
	line, out := " ", ""
	for _, u := range units {
		if line != " " && cellwidth.String(line+" "+u+" \\") > cliframe.FoldWidth {
			out += line + " \\\n"
			line = "   "
		}
		line += " " + u
	}
	return out + line
}

// issuerRefused prints mashctl's refusal of an account record whose issuer it does not accept
// (apply.ErrIssuerNotAccepted), made before anything was pushed: msg, and the repair with the command to run again.
func issuerRefused(msg, keyFile string, again []string, jsonOut bool, stdout, stderr io.Writer) int {
	hint := rejectedRepair(keyFile) + ":\n" + commandLines(again)
	if jsonOut {
		hint = strings.ReplaceAll(rejectedRepair(keyFile), "\n  ", " ") + ": " + strings.Join(again, " ")
	}
	return cliframe.Report(stdout, stderr, cliframe.Failf("%s", msg).WithWrap().WithHint(hint), jsonOut)
}

// issuerStop marks the error of a create that the issuer check stopped before anything was pushed.
type issuerStop struct{ err error }

func (e *issuerStop) Error() string { return e.err.Error() }
func (e *issuerStop) Unwrap() error { return e.err }

// markIssuerStop is shown, marked when cause is the issuer check's refusal.
func markIssuerStop(cause, shown error) error {
	if !errors.Is(cause, apply.ErrIssuerNotAccepted) {
		return shown
	}
	return &issuerStop{shown}
}

// reportIssuerStop prints a marked create error with the repair. done is false for any other error.
func reportIssuerStop(err error, in *epInput, g cliframe.Global, cfg config.Config, env func(string) string,
	paths []string, stdout, stderr io.Writer) (code int, done bool) {
	var stop *issuerStop
	var ce *cliframe.Error
	if !errors.As(err, &stop) || !errors.As(headlined(stop.err, paths...), &ce) {
		return 0, false
	}
	words := []string{"mashctl endpoint create", in.addr.String()}
	for _, f := range []string{"--out", "--public-key"} {
		if v := in.values[f]; v != "" {
			words = append(words, flagWord(f, v, "PATH"))
		}
	}
	if in.flags["--dry-run"] {
		words = append(words, "--dry-run")
	}
	return issuerRefused(ce.Msg, operatorKeyFile(cfg, env), runAgain(g, in.json, words...), in.json, stdout, stderr), true
}
