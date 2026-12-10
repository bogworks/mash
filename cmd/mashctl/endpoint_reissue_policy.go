//go:build policy

package main

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/nats-io/nkeys"

	"github.com/bogworks/mash/internal/admin"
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
// scoped key (the credential is signed with it) and the function that revokes the old user key in the account on every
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
		}, func(ctx context.Context, user string, at time.Time) error {
			w, err := write(ctx, user, at)
			if err != nil {
				return err
			}
			out = &policyReissued{proved: w.Proved, servers: w.Servers, wrote: !w.Done}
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
	return nil, nil, policyReissueError(addr, derr, again)
}

// policyReissueNothingPushed is true for a failure that pushed nothing to any server, so a rotation marker or a key
// staged by this run is not needed by a rerun.
func policyReissueNothingPushed(err error) bool {
	var (
		pe *policyapply.PartialWriteError
		se *engine.CreateSizeError
		mv *engine.CreateMovedError
		pd *engine.CreatePendingError
		tc *listset.TemplateChangeError
	)
	switch {
	case errors.As(err, &pe):
		return false
	case errors.As(err, &se), errors.Is(err, policyapply.ErrValueTooLarge), errors.As(err, &mv), errors.As(err, &pd),
		errors.Is(err, policyapply.ErrNoReceivedInForce), errors.As(err, &tc):
		return true
	}
	return false
}

// policyReissueError words a failed account write of a reissue as 3b words the others: a stop that changed nothing
// prints as "not applied:", a write that reached only some servers as an error that names them and says the old key
// still works there.
func policyReissueError(addr sap.Address, err error, again string) error {
	name := addr.String()
	var (
		pe *policyapply.PartialWriteError
		se *engine.CreateSizeError
		mv *engine.CreateMovedError
		pd *engine.CreatePendingError
		tc *listset.TemplateChangeError
	)
	switch {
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
		still := make([]string, len(missed))
		for i, n := range missed {
			still[i] = row(n)
		}
		lines := []string{fmt.Sprintf("error: %s: %s; its old key still works on %s", name, pe.Error(), strings.Join(still, ", "))}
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
		if utf8.RuneCountInString("hint: "+hint) > cliframe.FoldWidth {
			// the sentence folds and the command to type stands whole on a line of its own
			prose := strings.TrimPrefix(cliframe.Fold("hint: when "+strings.Join(missed, ", ")+" "+verb+", finish it:"), "hint: ")
			hint = prose + "\n  " + again
		}
		return &epBare{lines: lines, hint: hint}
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
