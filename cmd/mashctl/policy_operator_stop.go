//go:build policy

package main

import (
	"errors"
	"io"
	"strings"

	"github.com/bogworks/mash/internal/cellwidth"
	"github.com/bogworks/mash/internal/cliframe"
	"github.com/bogworks/mash/internal/config"
	"github.com/bogworks/mash/internal/ctlkeys"
	"github.com/bogworks/mash/internal/echo"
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
