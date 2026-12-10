//go:build policy

package main

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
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

// createEngine is the part of engine.Session that a create under a policy uses; a test replaces policyCreateConnect.
type createEngine interface {
	CreateEndpoint(ctx context.Context, addr string, gen uint64) (engine.CreateEndpointResult, error)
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
	lines := []string{"not applied: under a policy, create needs the operator key; nothing was changed"}
	if where := "  no operator key in " + config.Clean(dir); utf8.RuneCountInString(where) > cliframe.FoldWidth {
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
// and returns what the credential is signed with and what to print. keep is true when the write may be on some servers,
// so that a key staged by this call is kept for the rerun. A returned error is what the command prints. The caller
// calls release on the result.
func policyCreateWrite(ctx context.Context, cfg config.Config, env func(string) string, addr sap.Address, gen int, again string) (*policyCreated, bool, error) {
	name := addr.String()
	eng, err := policyCreateConnect(ctx, cfg)
	if err != nil {
		return nil, false, epErrOf(addr, "server", admin.RewordUnavailable(config.Clean(err.Error()))+"; nothing was changed").WithWrap()
	}
	res, err := eng.CreateEndpoint(ctx, name, uint64(gen))
	if err != nil {
		eng.Close()
		return nil, createWriteKeep(err), createWriteError(addr, err, again)
	}
	var loaded []nkeys.KeyPair
	pc := &policyCreated{
		scoped: func(ctx context.Context) (nkeys.KeyPair, error) {
			kp, err := res.Scoped(ctx)
			if err == nil {
				loaded = append(loaded, kp)
			}
			return kp, err
		},
		head:     fmt.Sprintf("created %s on %d of %d servers", name, res.Proved, res.Servers),
		warnings: res.Warnings,
		release: func() {
			for _, kp := range loaded {
				kp.Wipe()
			}
			loaded = nil
			eng.Close()
		},
	}
	return pc, false, nil
}

// createWriteKeep is true for an error that may leave the key on some servers: the rerun must find the staged user
// key again.
func createWriteKeep(err error) bool {
	var pe *policyapply.PartialWriteError
	return errors.As(err, &pe)
}

// createWriteError words a failed write as 3b does: a stop that changed nothing prints as "not applied:", a write that
// reached only some servers as an error that names them and says no credential was issued.
func createWriteError(addr sap.Address, err error, again string) error {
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
		lines := []string{fmt.Sprintf("%s: %s; no credential issued, so it cannot connect yet", name, pe.Error())}
		for _, n := range pe.Took {
			lines = append(lines, "  "+config.Clean(n)+"  written")
		}
		missed := make([]string, 0, len(pe.NotTook))
		for n := range pe.NotTook {
			missed = append(missed, n)
		}
		slices.Sort(missed)
		for _, n := range missed {
			lines = append(lines, "  "+config.Clean(n)+"  write failed: "+config.Clean(pe.NotTook[n]))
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
		return &epBare{lines: lines, hint: "when " + strings.Join(missed, ", ") + " answers, finish it: " + again}
	case errors.As(err, &se):
		stop := strings.Split(listset.StopMessage(se.Owner, se.Bytes, se.Limit, name), "\n")
		return &epBare{lines: stop, hint: strings.TrimPrefix(listset.StopHint("create"), "hint: ")}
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
