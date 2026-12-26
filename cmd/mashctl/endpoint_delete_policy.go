//go:build policy

package main

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/bogworks/mash/internal/admin"
	"github.com/bogworks/mash/internal/cellwidth"
	"github.com/bogworks/mash/internal/cliframe"
	"github.com/bogworks/mash/internal/config"
	"github.com/bogworks/mash/internal/listset"
	"github.com/bogworks/mash/internal/policy/engine"
	"github.com/bogworks/mash/internal/policyapply"
	"github.com/bogworks/mash/internal/sap"
)

// deleteEngine is the part of engine.Session that a delete under a policy uses; a test replaces policyDeleteConnect.
type deleteEngine interface {
	LockPolicy(ctx context.Context) (release func(), err error)
	DeleteEndpoint(ctx context.Context, addr string, gen uint64, run func(ctx context.Context, write engine.DeleteWriteFunc) error) (engine.DeleteEndpointResult, error)
	CancelKeys(ctx context.Context, addr string, gen uint64, users []string, at time.Time, check func(context.Context) error) (engine.ReissueWritten, error)
	Close()
}

// policyDeleteConnect opens the engine for the administrator's configuration. A test replaces it.
var policyDeleteConnect = func(ctx context.Context, cfg config.Config) (deleteEngine, error) {
	s, err := engine.Connect(ctx, cfg)
	if err != nil {
		return nil, err
	}
	return s, nil
}

// policyDeleteStop is the stop of a delete under a policy without the operator key (REQ-010, 3b): nothing is asked and
// nothing is changed. nil when the key is in the store.
func policyDeleteStop(cfg config.Config, env func(string) string) error {
	ks, err := openKeys(cfg, env)
	if err != nil {
		return cliframe.Failf("cannot read the operator key: %s; nothing was changed", config.Clean(strings.TrimPrefix(err.Error(), "mashctl: "))).WithWrap()
	}
	return policyStop("delete", cfg, env, ks)
}

// policyDeleteHalfCreated is the stop of a delete that found nothing to remove while the policy record in force names
// the address: a create stopped before it wrote the directory record. nil otherwise, and when that cannot be read.
func policyDeleteHalfCreated(ctx context.Context, cfg config.Config, env func(string) string, adm *admin.Admin, addr sap.Address, create string) error {
	ledger, err := policyLedgerOf(ctx, cfg, env, adm)
	if err != nil || ledger == nil {
		return nil
	}
	ls, ok, err := ledger.InForceListSet()
	if err != nil || !ok {
		return nil
	}
	compiled, err := listset.Compile(ls)
	if err != nil || !slices.ContainsFunc(compiled.Endpoints, func(e listset.EndpointTemplate) bool { return e.Sender == addr.String() }) {
		return nil
	}
	msg := fmt.Sprintf("no endpoint %s: the policy record names it, so a create stopped before it finished", addr)
	if ks, err := openKeys(cfg, env); err == nil {
		var wrong *engine.CreateKeyError // the create cannot finish without the key the record names
		if errors.As(engine.CommittedKey(ledger, ks, addr.String()), &wrong) {
			msg += fmt.Sprintf("; restore endpoints/%s.nk of the key store from your backup first", addr)
		}
	}
	return cliframe.Failf("%s", msg).WithWrapAt(68).WithHint(create)
}

// policyDeleteRun removes the endpoint's keys from the account. eng holds the policy lock (policyHoldDelete), so a
// policy apply cannot put the key back before the directory record is gone. deprovision is the caller's guarded
// removal: it is handed the function that pushes the account record (the revoke hook of the removal calls it) and
// returns the removal's own error.
//
// out is what the write did (nil when it never succeeded); runErr is deprovision's error (nil when it did not run or
// succeeded); err is a failure that stopped before deprovision ran, already worded for the person.
func policyDeleteRun(ctx context.Context, eng deleteEngine, addr sap.Address, gen int, keyFile, again string,
	deprovision func(retirePush) error) (out *policyDeleted, runErr, err error) {
	name := addr.String()
	ran := false
	_, derr := eng.DeleteEndpoint(ctx, name, uint64(gen), func(ctx context.Context, write engine.DeleteWriteFunc) error {
		ran = true
		runErr = deprovision(func(ctx context.Context, users []string, at time.Time, check func(context.Context) error) error {
			r, err := write(ctx, users, at, check)
			if err != nil {
				return err
			}
			out = &policyDeleted{servers: r.Servers, wrote: !r.Done, proof: revokeProof{Applied: r.ByApplied, Stored: r.ByStored}, putBack: r.PutBack}
			return nil
		})
		return runErr
	})
	if ran {
		if out == nil && runErr == nil { // the removal found nothing to push: the key was already gone, no write happened
			out = &policyDeleted{}
		}
		return out, runErr, nil
	}
	if derr == nil { // the engine did not call the removal: nothing was removed
		return nil, nil, cliframe.Failf("%s: the account write did not finish; nothing was changed", name)
	}
	return nil, nil, policyDeleteError(addr, derr, 0, keyFile, again)
}

// policyCancelError words a failed write of a delete that cancels n keys of addr again: what names them. Nothing was
// deleted by it. A stop that changed nothing is worded as that of the delete's own write. only says that the cancellation
// was all this run had to do: once every server has it, the same command finds nothing more, and none is named.
func policyCancelError(addr sap.Address, err error, what string, n int, only bool, keyFile, again string) error {
	what += " of " + addr.String()
	var (
		pe *policyapply.PartialWriteError
		le *engine.LedgerUpdateError
	)
	switch {
	case errors.As(err, &pe) && pe.KeptPrevious:
		lines := []string{"error: " + rejectedHead, "  " + what + " " + plural(n, "was", "were") + " not cancelled; nothing was changed"}
		return rejectedStopped(lines, pe, keyFile, again+" --yes")
	case errors.As(err, &pe):
		return cliframe.Failf("%s %s not cancelled yet: %d of %d servers did not confirm %s", what, plural(n, "is", "are"),
			len(pe.NotTook), len(pe.Took)+len(pe.NotTook), plural(n, "it", "them")).WithWrapAt(68).WithHint(again + " --yes")
	case errors.As(err, &le) && only:
		// The servers hold one revocation more than the record in force, which every policy command accepts (ADR 0234).
		return cliframe.Failf("%s %s cancelled on every server but the policy record was not updated; the next change under the policy updates it",
			what, plural(n, "was", "were")).WithWrapAt(68)
	case errors.As(err, &le):
		return cliframe.Failf("%s %s cancelled on every server but the policy record was not updated", what, plural(n, "was", "were")).WithWrapAt(68).WithHint(again + " --yes")
	}
	return policyDeleteError(addr, err, 0, keyFile, again)
}

// recordKept is what a delete whose push no server applied says is left.
const recordKept = "the record before this write is still in force"

// policyDeleteError words a failed account write of a delete as 3b does: a stop that changed nothing prints as "not
// applied:", a write that reached only some servers as an error that names them and says the credential may still work there.
// earlier is the number of earlier keys the write was to cancel with it.
func policyDeleteError(addr sap.Address, err error, earlier int, keyFile, again string) error {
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
		return &epBare{lines: lines, hint: "undo that change with the tool that made it, check with\n  mashctl policy show, then run again:\n  " + again + " --yes"}
	case errors.As(err, &pe) && pe.KeptPrevious:
		lines := []string{"error: " + rejectedHead, "  " + name + ": not deleted", "  " + recordKept}
		return rejectedStopped(lines, pe, keyFile, again+" --yes")
	case errors.As(err, &ke):
		return &epBare{lines: []string{"not applied: " + name + ": " + ke.Error() + "; nothing was changed"},
			hint: "restore this file of the key store from your backup:\n  endpoints/" + name + ".nk\n  then run again:\n  " + again + " --yes"}
	case errors.As(err, &pe):
		row := func(n string) string { // the server URL when known, else its name
			if u := pe.URLs[n]; u != "" {
				return config.Clean(u)
			}
			return config.Clean(n)
		}
		missed := make([]string, 0, len(pe.NotTook))
		for n := range pe.NotTook {
			missed = append(missed, n)
		}
		slices.Sort(missed)
		unproved := make([]string, len(missed))
		for i, n := range missed {
			unproved[i] = row(n)
		}
		lines := []string{fmt.Sprintf("error: %s: deleted on %d of %d servers; its credential may still work on %s",
			name, len(pe.Took), len(pe.Took)+len(pe.NotTook), strings.Join(unproved, ", "))}
		if earlier > 0 { // the servers are in the rows, so that the headline stays short
			lines[0] = fmt.Sprintf("error: %s: its key and %s may still work on %d of %d servers",
				name, plural(earlier, "an earlier one", "earlier ones"), len(pe.NotTook), len(pe.Took)+len(pe.NotTook))
		}
		for _, n := range pe.Took {
			lines = append(lines, "  "+row(n)+"  deleted")
		}
		for _, n := range missed {
			lines = append(lines, "  "+row(n)+"  write failed: "+config.Clean(pe.NotTook[n]))
		}
		for i, n := range missed {
			missed[i] = config.Clean(n)
		}
		finish := again + " --yes"
		verb := "answers"
		if len(missed) > 1 {
			verb = "answer"
		}
		hint := "when " + strings.Join(missed, ", ") + " " + verb + ", finish it: " + finish
		if cellwidth.String("hint: "+hint) > cliframe.FoldWidth {
			// the sentence folds and the command to type stands whole on a line of its own
			prose := strings.TrimPrefix(cliframe.Fold("hint: when "+strings.Join(missed, ", ")+" "+verb+", finish it:"), "hint: ")
			hint = prose + "\n  " + finish
		}
		return &epBare{lines: lines, hint: hint}
	case errors.As(err, &se):
		stop := strings.Split(listset.StopMessage(se.Owner, se.Bytes, se.Limit, name), "\n")
		return &epBare{lines: stop, hint: "mashctl policy show"}
	case errors.Is(err, policyapply.ErrValueTooLarge):
		return &epBare{lines: []string{"not applied: " + name + ": the policy record would be too large to store; nothing was changed"}, hint: "mashctl policy show"}
	case errors.As(err, &mv):
		return &epBare{lines: []string{fmt.Sprintf("not applied: generation %d was applied by another run; nothing was changed", mv.Now)}, hint: again + " --yes"}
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
	return cliframe.Failf("%s: %s", name, config.Clean(err.Error())).WithWrap().WithHint(again + " --yes")
}
