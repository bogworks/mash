//go:build policy

package main

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/nats-io/nkeys"

	"github.com/bogworks/mash/internal/admin"
	"github.com/bogworks/mash/internal/cellwidth"
	"github.com/bogworks/mash/internal/cliframe"
	"github.com/bogworks/mash/internal/config"
	"github.com/bogworks/mash/internal/ctlkeys"
	"github.com/bogworks/mash/internal/listset"
	"github.com/bogworks/mash/internal/policy/engine"
	"github.com/bogworks/mash/internal/policyapply"
	"github.com/bogworks/mash/internal/sap"
)

// createEngine is the part of engine.Session that a create under a policy uses; a test replaces policyCreateConnect.
type createEngine interface {
	CreateEndpoint(ctx context.Context, addr string, gen uint64, finish func(context.Context, engine.CreateEndpointResult) error) (engine.CreateEndpointResult, error)
	Close()
}

// policyCreateConnect opens the engine for the administrator's configuration. A test replaces it.
var policyCreateConnect = func(ctx context.Context, cfg config.Config) (createEngine, error) {
	s, err := engine.Connect(ctx, cfg)
	if err != nil {
		return nil, err
	}
	return s, nil
}

// policyCreateStop is the stop of a create under a policy without the operator key (REQ-010, 3b): nothing is staged
// and nothing is pushed. nil when the key is in the store.
func policyCreateStop(cfg config.Config, env func(string) string, ks *ctlkeys.Authority) error {
	return policyStop("create", cfg, env, ks)
}

// policyStop is the stop of verb (create or delete) under a policy without the operator key. nil when the key is in the
// store.
func policyStop(verb string, cfg config.Config, env func(string) string, ks *ctlkeys.Authority) error {
	kp, _, err := ks.Operator()
	if err == nil {
		kp.Wipe()
		return nil
	}
	if !errors.Is(err, ctlkeys.ErrNoOperatorKey) {
		return cliframe.Failf("cannot read the operator key: %s; nothing was changed", config.Clean(strings.TrimPrefix(err.Error(), "mashctl: "))).WithWrap()
	}
	dir, derr := ctlkeys.DirFor(cfg, env)
	if derr != nil {
		dir = "the key store"
	}
	lines := []string{"not applied: under a policy, " + verb + " needs the operator key; nothing was changed"}
	if where := "  no operator key in " + config.Clean(dir); cellwidth.String(where) > cliframe.FoldWidth {
		lines = append(lines, "  no operator key in", "  "+config.Clean(dir))
	} else {
		lines = append(lines, where)
	}
	lines = append(lines,
		`  on your own servers, add "operator_key" to your setup file`,
		"  (a hosted account has no policy: the provider holds that key)")
	return &epBare{lines: lines, hint: "mashctl init --config FILE"}
}

// policyCreateWrite writes the endpoint's scoped key and template to the account on every server (engine.CreateEndpoint)
// and, once that is proved and the record in force replaced, calls finish with what the credential is signed with and
// what to print. The engine holds the policy lock until finish returns, so the credential and the directory record
// exist before a policy apply can run. keep is true when the write may be on some servers, so that a key staged by this
// call is kept for the rerun. A returned error is what the command prints. finished is true when finish was called: its
// error, if any, is then finish's own (the caller already holds it), and the *policyCreated is returned so that the
// caller calls release on it. When finish was not called, the *policyCreated is nil.
func policyCreateWrite(ctx context.Context, cfg config.Config, env func(string) string, addr sap.Address, gen int, again string, way lostKeyWay,
	finish func(context.Context, *policyCreated) error) (pc *policyCreated, keep, finished bool, err error) {
	name := addr.String()
	eng, err := policyCreateConnect(ctx, cfg)
	if err != nil {
		return nil, false, false, epErrOf(addr, "server", admin.RewordUnavailable(config.Clean(err.Error()))+"; nothing was changed").WithWrap()
	}
	var loaded []nkeys.KeyPair
	_, err = eng.CreateEndpoint(ctx, name, uint64(gen), func(ctx context.Context, res engine.CreateEndpointResult) error {
		finished = true
		pc = &policyCreated{
			scoped: func(ctx context.Context) (nkeys.KeyPair, error) {
				kp, err := res.Scoped(ctx)
				if err == nil {
					loaded = append(loaded, kp)
				}
				return kp, err
			},
			head:     fmt.Sprintf("created %s on %d of %d servers", name, res.Proved, res.Servers),
			warnings: res.Warnings,
			rows:     proofRowsByServer(res.ByApplied, res.ByStored),
			proof:    revokeProof{Applied: res.ByApplied, Stored: res.ByStored},
			release: func() {
				for _, kp := range loaded {
					kp.Wipe()
				}
				loaded = nil
				eng.Close()
			},
		}
		return finish(ctx, pc)
	})
	if finished {
		return pc, false, true, err
	}
	eng.Close()
	var pe *policyapply.PartialWriteError
	if errors.As(err, &pe) && pe.KeptPrevious {
		return nil, true, false, createRejected(addr, pe, operatorKeyFile(cfg, env), again)
	}
	if err == nil { // the engine did not call finish: nothing was issued
		return nil, false, false, cliframe.Failf("%s: the account write did not finish; nothing was changed", name)
	}
	keep = createWriteKeep(err)
	shown := createWriteError(addr, err, again, way)
	if !keep { // nothing was pushed
		shown = markIssuerStop(err, shown)
	}
	return nil, keep, false, shown
}

// proofRowsByServer is one row for each proved server, by name, saying how it was proved, in the words of policy
// apply (REQ-011).
func proofRowsByServer(applied, stored []string) []string {
	p := &policyapply.Proof{ByApplied: applied, ByStored: stored}
	names := slices.Concat(applied, stored)
	slices.Sort(names)
	width := 0
	for _, n := range names {
		width = max(width, cellwidth.String(config.Clean(n)))
	}
	var rows []string
	for _, n := range names {
		rows = append(rows, wrapLine("  "+config.Clean(n)+strings.Repeat(" ", width-cellwidth.String(config.Clean(n)))+"  "+provedBy(p, n)))
	}
	return rows
}

// createRejected is the stop of a create whose record no server applied (REQ-011): the repair, and no restart before
// it. No credential was issued; the rerun finds the staged key.
func createRejected(addr sap.Address, pe *policyapply.PartialWriteError, keyFile, again string) error {
	lines := []string{"error: " + rejectedHead, "  " + addr.String() + ": no credential issued"}
	return rejectedStopped(lines, pe, keyFile, again)
}

// rejectedStopped adds to lines (the headline and what did not happen) the server rows and the cause, and gives the
// repair with the command to run again. A server is named by its URL when known.
func rejectedStopped(lines []string, pe *policyapply.PartialWriteError, keyFile, again string) error {
	lines = append(lines, rejectedLines(pe, func(n string) string {
		if u := pe.URLs[n]; u != "" {
			return u
		}
		return n
	})...)
	return &epBare{lines: append(lines, rejectedRepair(keyFile)...), hint: again}
}

// createWriteKeep is true for an error that may leave the key on some servers: the rerun must find the staged user
// key again.
func createWriteKeep(err error) bool {
	var pe *policyapply.PartialWriteError
	var me *engine.CreateMayBeWrittenError
	return errors.As(err, &pe) || errors.As(err, &me)
}

// putBackHint is the way out when all an account record lost is revocations: a create and an apply write on top of it,
// so they refuse, and a reissue or a delete puts them back (#3029). again is the refused command.
func putBackHint(again string) string {
	return "a reissue or delete of any endpoint under the policy puts them back, e.g.\n" +
		"  mashctl endpoint reissue ADDRESS\n  then run again:\n  " + again
}

// createWriteError words a failed write as 3b does: a stop that changed nothing prints as "not applied:", a write that
// reached only some servers as an error that names them and says no credential was issued.
func createWriteError(addr sap.Address, err error, again string, way lostKeyWay) error {
	name := addr.String()
	var (
		pe *policyapply.PartialWriteError
		se *engine.CreateSizeError
		mv *engine.CreateMovedError
		pd *engine.CreatePendingError
		tc *listset.TemplateChangeError
		ke *engine.CreateKeyError
		re *engine.CreateRecordError
	)
	switch {
	case errors.As(err, &re):
		lines := []string{"not applied: " + name, "  the servers' account record is not as mash left it",
			"  nothing was changed"}
		for _, d := range re.Differs {
			lines = append(lines, "  "+config.Clean(d))
		}
		if re.OnlyRevocations {
			return &epBare{lines: lines, hint: putBackHint(again)}
		}
		return &epBare{lines: lines, hint: "undo that change with the tool that made it, check with\n  mashctl policy show, then run again:\n  " + again}
	case errors.As(err, &ke):
		// Restoring the file keeps the address: that of a deleted endpoint cannot be used again.
		// Without the directory record nothing repairs a lost key but the restore: delete answers "no endpoint", and
		// an apply cannot probe an endpoint of the record in force without its key.
		repair := ""
		if way.recorded {
			repair = "\n  With no backup, delete it (its name cannot be used again), then apply:\n  " + way.delete +
				"\n  " + way.apply
		}
		return &epBare{lines: []string{"not applied: " + name + ": " + ke.Error() + "; nothing was changed"},
			hint: "restore this file of the key store from your backup:\n  endpoints/" + name + ".nk\n  then run again:\n  " + again + repair}
	case errors.As(err, &pe):
		lines := []string{fmt.Sprintf("%s: %s; no credential issued, so it cannot connect yet", name, pe.Error())}
		row := func(n string) string { // the server URL when known, else its name
			if u := pe.URLs[n]; u != "" {
				return config.Clean(u)
			}
			return config.Clean(n)
		}
		for _, n := range pe.Took {
			lines = append(lines, "  "+row(n)+"  written")
		}
		missed := make([]string, 0, len(pe.NotTook))
		for n := range pe.NotTook {
			missed = append(missed, n)
		}
		slices.Sort(missed)
		for _, n := range missed {
			lines = append(lines, "  "+row(n)+"  write failed: "+config.Clean(pe.NotTook[n]))
		}
		if len(pe.Took) > 0 {
			on := make([]string, len(pe.Took))
			for i, n := range pe.Took {
				on[i] = config.Clean(n)
			}
			lines = append(lines, "  its key takes room on "+strings.Join(on, ", ")+" until the create is finished or deleted")
		}
		for i, n := range missed {
			missed[i] = config.Clean(n)
		}
		lines[0] = "error: " + lines[0]
		verb := "answers"
		if len(missed) > 1 {
			verb = "answer"
		}
		hint := "when " + strings.Join(missed, ", ") + " " + verb + ", finish it: " + again
		if cellwidth.String("hint: "+hint) > cliframe.FoldWidth {
			// the sentence folds and the command to type stands whole on a line of its own
			prose := strings.TrimPrefix(cliframe.Fold("hint: when "+strings.Join(missed, ", ")+" "+verb+", finish it:"), "hint: ")
			hint = prose + "\n  " + again
		}
		return &epBare{lines: lines, hint: hint}
	case errors.As(err, &se):
		stop := strings.Split(listset.StopMessage(se.Owner, se.Bytes, se.Limit, name), "\n")
		return &epBare{lines: stop, hint: strings.TrimPrefix(listset.StopHint("create"), "hint: ")}
	case errors.Is(err, policyapply.ErrValueTooLarge):
		return &epBare{lines: []string{"not applied: " + name + ": the policy record would be too large to store; nothing was changed"}, hint: "mashctl policy show"}
	case errors.As(err, &mv):
		return &epBare{lines: []string{fmt.Sprintf("not applied: generation %d was applied by another run; nothing was changed", mv.Now)}, hint: again}
	case errors.As(err, &pd):
		return &epBare{lines: []string{fmt.Sprintf("not applied: %s: generation %d is pending, not on every server; nothing was changed", name, pd.Generation)},
			hint: "mashctl policy apply --finish"}
	case errors.Is(err, policyapply.ErrNoReceivedInForce):
		return &epBare{lines: []string{"not applied: " + name + ": the policy file in force is not kept; nothing was changed"},
			hint: "apply the policy file again: mashctl policy apply FILE"}
	case errors.As(err, &tc):
		return &epBare{lines: []string{"not applied: " + name + ": " + config.Clean(tc.Error()) + "; nothing was changed"}, hint: "mashctl policy apply FILE"}
	}
	// The servers disagree, the account moved, a push or a proof failed: the text says what was and was not pushed.
	return cliframe.Failf("%s: %s", name, config.Clean(err.Error())).WithWrap().WithHint(again)
}
