//go:build policy

package main

import (
	"context"
	"strings"
	"testing"

	"github.com/nats-io/jwt/v2"

	"github.com/bogworks/mash/internal/apply"
	"github.com/bogworks/mash/internal/config"
	"github.com/bogworks/mash/internal/listset"
	"github.com/bogworks/mash/internal/policy/engine"
	"github.com/bogworks/mash/internal/policyapply"
)

// oneServer is a cluster of one server, which applies tok. Nothing may be pushed to it.
type oneServer struct {
	policyapply.Cluster
	tok string
}

func (c oneServer) Servers(context.Context) (apply.ServerSet, error) {
	return apply.ServerSet{Names: []string{"nats1"}, Servers: []apply.ServerRef{{ID: "id-nats1", Name: "nats1"}}, Expected: 1}, nil
}

func (c oneServer) AppliedAll(context.Context, string) (map[string]apply.Applied, error) {
	return map[string]apply.Applied{"id-nats1": {Name: "nats1", JWT: c.tok}}, nil
}

// ledgerEngine applies with the real policyapply.Apply on the ledger that policy show reads.
type ledgerEngine struct {
	fakeEngine
	deps policyapply.ApplyDeps
}

func (e *ledgerEngine) Apply(ctx context.Context, in engine.ApplyInput) (policyapply.Status, error) {
	return policyapply.Apply(ctx, policyapply.ApplyRequest{ListSet: in.ListSet, Received: in.Received,
		ExpectGeneration: in.ExpectGeneration, DryRun: in.DryRun, OnPlan: in.OnPlan}, e.deps)
}

// A file that adds a rule for a group with no endpoint has nothing to apply, and policy show prints the rule: an
// endpoint created in the group follows it (#2702).
func TestShowPrintsTheRulesOfAnUnchangedApply(t *testing.T) {
	ctx := context.Background()
	p := newPlanFixture(t)
	p.state(1, 0, policyapply.StateApplied, showServer{"nats1", gp(1)})
	p.answering("nats1")
	tok := p.jwtFor(1)
	claims, err := jwt.DecodeAccountClaims(tok)
	if err != nil {
		t.Fatal(err)
	}
	trust, err := apply.NewTrust(claims.Issuer, "")
	if err != nil {
		t.Fatal(err)
	}
	// The fixture's record has made-up digests; apply compares the real one.
	ls, _, err := p.ledger.InForceListSet()
	if err != nil {
		t.Fatal(err)
	}
	unlock, err := p.ledger.Lock(ctx)
	if err != nil {
		t.Fatal(err)
	}
	err = p.ledger.ReplaceInForce(ctx, 1, listset.Record{Generation: 1, Received: listset.Digest{1}, Content: listset.DigestListSet(ls), Signed: listset.DigestCompiled(p.comp)},
		policyapply.InForceDetail{JWT: tok, ListSet: &ls, Received: []byte(planSameFile)})
	unlock()
	if err != nil {
		t.Fatal(err)
	}
	old := policyConnect
	t.Cleanup(func() { policyConnect = old })
	policyConnect = func(context.Context, config.Config) (applyEngine, error) {
		return &ledgerEngine{deps: policyapply.ApplyDeps{Ledger: p.ledger, Cluster: oneServer{tok: tok}, Trust: trust, Account: claims.Subject, Inventory: 1}}, nil
	}

	const rule = "  rule       new -> dev                   allows mail\n"
	if out, _, _ := p.run("policy", "show"); strings.Contains(out, "new") {
		t.Fatalf("the rule is shown before the file is applied:\n%s", out)
	}
	p.file("policy.json", strings.Replace(planSameFile, `"rules":[`, `"rules":[{"verbs":["mail"],"from":"new","to":"dev"},`, 1))
	out, errb, code := p.run("policy", "apply", "policy.json")
	if code != 0 || !strings.Contains(out, "nothing to apply: generation 1 is in force") {
		t.Fatalf("exit %d\n%s%s", code, out, errb)
	}
	out, errb, code = p.run("policy", "show")
	if code != 0 || !strings.HasPrefix(out, "policy for owner o: generation 1") || !strings.Contains(out, rule) {
		t.Errorf("exit %d, want the line %q:\n%s%s", code, rule, out, errb)
	}
}
