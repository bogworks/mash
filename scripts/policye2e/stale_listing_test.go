//go:build e2e

package policye2e

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/bogworks/mash/internal/listset"
	"github.com/bogworks/mash/internal/policy/engine"
	"github.com/bogworks/mash/internal/policyapply"
)

// Extra coverage (not a counted scenario): engine.Session.Apply sets the listing fence. A list set lowered before an
// endpoint was created, applied through a real Session, is refused and the endpoint keeps its key.
func TestE2EApplyStaleListing(t *testing.T) {
	recordExtra(t)
	d := newDeployment(t, "stale", t.Cleanup)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	t.Cleanup(cancel)
	d.migrate(ctx, t)
	v := d.driver(ctx, t) // makes the policy bucket

	file := filepath.Join(d.dir, "policy1.json")
	if err := os.WriteFile(file, groupDoc(devToDev(), nil), 0o600); err != nil {
		t.Fatal(err)
	}
	wantOut(t, "apply", d.policyCtl(ctx, nil, "apply", file), 0, "applied: generation 1 is in force")
	wantOut(t, "create "+gus, d.policyCtlRaw(ctx, "endpoint", "create", gus), 0, "created "+gus+" on")
	before := d.readAccount(ctx, t)

	// The second file, lowered from the endpoints as they were before the create.
	doc := groupDoc(append(devToDev(), rule("dev", "ops", "", listset.Mail)), nil)
	ls, _, err := check(doc)
	if err != nil {
		t.Fatal(err)
	}
	if slices.ContainsFunc(ls.Senders, func(s listset.SenderLists) bool { return s.Sender == gus }) {
		t.Fatalf("the stale list set names %s", gus)
	}
	t.Setenv(policyapply.PolicyBucketEnv, policyBucketPattern())
	s, err := engine.Connect(ctx, v.cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	_, err = s.Apply(ctx, engine.ApplyInput{ListSet: *ls, Received: doc})
	var se *engine.StaleListingError
	if !errors.As(err, &se) || !slices.Equal(se.Endpoints, []string{gus}) {
		t.Fatalf("apply of the stale list set: %v", err)
	}
	step(t, "the apply was refused: %v", err)
	after := d.readAccount(ctx, t)
	if !equalKeys(before.keys, after.keys) {
		t.Errorf("the signing keys or templates changed: %d -> %d keys", len(before.keys), len(after.keys))
	}
	d.wantShown(ctx, t, 1, 0)
}
