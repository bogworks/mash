//go:build policy

package main

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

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

// reissueEngine is the part of engine.Session that a reissue under a policy uses; a test replaces policyReissueConnect.
type reissueEngine interface {
	ReissueEndpoint(ctx context.Context, addr string, gen uint64, run func(ctx context.Context, scoped func(context.Context) (nkeys.KeyPair, error), write engine.ReissueWriteFunc) error) (engine.ReissueEndpointResult, error)
	Close()
}

// policyReissueConnect opens the engine for the administrator's configuration. A test replaces it.
var policyReissueConnect = func(ctx context.Context, cfg config.Config) (reissueEngine, error) {
	s, err := engine.Connect(ctx, cfg)
	if err != nil {
		return nil, err
	}
	return s, nil
}

// policyReissueStop is the stop of a reissue under a policy without the operator key: nothing is staged and nothing is
// pushed. nil when the key is in the store.
func policyReissueStop(cfg config.Config, env func(string) string, ks *ctlkeys.Authority) error {
	return policyStop("reissue", cfg, env, ks)
}

// policyReissueRun connects to the engine and calls enrollRun under its ledger lock, with the loader of the endpoint's
// scoped key (the credential is signed with it) and the function that revokes user keys in the account on every
// server. Every key the loader returned is wiped when enrollRun returns. The lock is held until then.
//
// out is what the write did (nil when it never succeeded); runErr is enrollRun's error (nil when it did not run or
// succeeded); err is a failure that stopped before enrollRun ran, already worded for the person.
func policyReissueRun(ctx context.Context, cfg config.Config, env func(string) string, addr sap.Address, gen int, again string,
	enrollRun func(scoped func(context.Context) (nkeys.KeyPair, error), push reissuePush) error) (out *policyReissued, runErr, err error) {
	name := addr.String()
	eng, cerr := policyReissueConnect(ctx, cfg)
	if cerr != nil {
		return nil, nil, cliframe.Failf("%s: %s; nothing was changed", name, admin.RewordUnavailable(config.Clean(cerr.Error()))).WithWrap()
	}
	defer eng.Close()
	ran := false
	_, derr := eng.ReissueEndpoint(ctx, name, uint64(gen), func(ctx context.Context, scoped func(context.Context) (nkeys.KeyPair, error), write engine.ReissueWriteFunc) error {
		ran = true
		var loaded []nkeys.KeyPair
		defer func() {
			for _, kp := range loaded {
				kp.Wipe()
			}
		}()
		runErr = enrollRun(func(ctx context.Context) (nkeys.KeyPair, error) {
			kp, err := scoped(ctx)
			if err == nil {
				loaded = append(loaded, kp)
			}
			return kp, err
		}, func(ctx context.Context, users []string, at time.Time, record func(context.Context) error) error {
			w, err := write(ctx, users, at, record)
			if err != nil {
				return err
			}
			putBack := w.PutBack
			if out != nil { // a second write of this run
				putBack += out.putBack
			}
			out = &policyReissued{proved: w.Proved, servers: w.Servers, wrote: !w.Done,
				proof: revokeProof{Applied: w.ByApplied, Stored: w.ByStored}, putBack: putBack}
			return nil
		})
		return runErr
	})
	if ran {
		if out == nil && runErr == nil { // the rotation needed no push: the directory key was already the new one
			out = &policyReissued{}
		}
		return out, runErr, nil
	}
	if derr == nil { // the engine did not call the rotation: nothing was reissued
		return nil, nil, cliframe.Failf("%s: the account write did not finish; nothing was changed", name)
	}
	return nil, nil, policyReissueError(addr, derr, 0, 0, operatorKeyFile(cfg, env), again)
}

// policyReissueNothingPushed is true for a write failure that pushed nothing to any server, so a rotation marker or a
// key staged by this run is not needed by a rerun. The engine marks every failure that came after the push began
// (PartialWriteError, PushError) and the one after the proof (LedgerUpdateError); any other failure of the write
// came before the push.
func policyReissueNothingPushed(err error) bool {
	var (
		pe *policyapply.PartialWriteError
		pu *engine.PushError
		le *engine.LedgerUpdateError
	)
	return !errors.As(err, &pe) && !errors.As(err, &pu) && !errors.As(err, &le)
}

// policyReissueError words a failed account write of a reissue as 3b words the others: a stop that changed nothing
// prints as "not applied:", a write that reached only some servers as an error that names them and says the old key
// still works there. earlier is the number of earlier keys the write was for, 0 when it was for the old key of a rotation;
// also is then the number of earlier keys it was to cancel with that one.
func policyReissueError(addr sap.Address, err error, earlier, also int, keyFile, again string) error {
	name := addr.String()
	what, works, kept := "old key", "it still works", "not reissued; the endpoint keeps the key it had"
	if earlier > 0 {
		what = plural(earlier, "earlier key", "earlier keys")
		works = plural(earlier, "it still works", "they still work")
		kept = what + " not cancelled; the endpoint keeps its key"
	}
	var (
		pe *policyapply.PartialWriteError
		se *engine.CreateSizeError
		mv *engine.CreateMovedError
		pd *engine.CreatePendingError
		tc *listset.TemplateChangeError
		np *engine.NotUnderPolicyError
		le *engine.LedgerUpdateError
		re *engine.CreateRecordError
	)
	switch {
	case errors.As(err, &re):
		lines := []string{"not applied: " + name, "  the servers' account record is not as mash left it",
			"  nothing was changed"}
		for _, d := range re.Differs {
			lines = append(lines, "  "+config.Clean(d))
		}
		return &epBare{lines: lines, hint: "undo that change with the tool that made it, check with\n  mashctl policy show, then run again:\n  " + again}
	case errors.As(err, &pe) && pe.KeptPrevious:
		lines := []string{"error: " + rejectedHead, "  " + name + ": " + kept}
		return rejectedStopped(lines, pe, keyFile, again)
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
		// The headline is one line of at most 80 columns whatever the URLs are; the servers are in the rows.
		lines := []string{fmt.Sprintf("error: %s: %s revoked on %d of %d servers; %s on the others", name, what, len(pe.Took), len(pe.Took)+len(pe.NotTook), works)}
		if also > 0 {
			lines[0] = fmt.Sprintf("error: %s: cancelling the old key and %s is not confirmed on %d of %d servers",
				name, plural(also, "an earlier one", "earlier ones"), len(pe.NotTook), len(pe.Took)+len(pe.NotTook))
		}
		for _, n := range pe.Took {
			lines = append(lines, "  "+row(n)+"  revoked")
		}
		for _, n := range missed {
			lines = append(lines, "  "+row(n)+"  write failed: "+config.Clean(pe.NotTook[n]))
		}
		for i, n := range missed {
			missed[i] = config.Clean(n)
		}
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
	case errors.As(err, &le):
		return cliframe.Failf("%s: the %s %s revoked on every server but the policy record was not updated; run the command again", name, what, plural(max(earlier, 1), "is", "are")).WithWrap().WithHint(again)
	case errors.As(err, &np):
		return &epBare{lines: []string{"not applied: " + name + " is not under the policy in force: it has no scoped key; nothing was changed"}, hint: "mashctl policy show"}
	case errors.As(err, &se):
		stop := strings.Split(listset.StopMessage(se.Owner, se.Bytes, se.Limit, name), "\n")
		return &epBare{lines: stop, hint: "mashctl policy show"}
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
	// Not under the policy in force, the servers disagree, a push or a proof failed: the text says what was and was not pushed.
	return cliframe.Failf("%s: %s", name, config.Clean(err.Error())).WithWrap().WithHint(again)
}
