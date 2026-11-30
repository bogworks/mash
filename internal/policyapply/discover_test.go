package policyapply

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/bogworks/mash/internal/apply"
	"github.com/bogworks/mash/internal/listset"
)

// discoverCluster counts the Servers calls, so a test can tell a discovery that happens after the JWT was built.
type discoverCluster struct {
	Cluster
	servers int
	failAt  int // the Servers call that fails; 0 for none
}

func (d *discoverCluster) Servers(ctx context.Context) (apply.ServerSet, error) {
	d.servers++
	if d.failAt != 0 && d.servers == d.failAt {
		return apply.ServerSet{}, errors.New("no server answered")
	}
	return d.Cluster.Servers(ctx)
}

// duringSignSigner records how many discoveries had happened when the JWT was built, and refuses the compare when
// another one has happened since: a writer that changes the account JWT while the servers are being found.
type duringSignSigner struct {
	Signer
	cl     *discoverCluster
	atSign int
	checks int
}

func (s *duringSignSigner) Sign(rec listset.Record, c *listset.Compiled) (string, error) {
	s.atSign = s.cl.servers
	return s.Signer.Sign(rec, c)
}

func (s *duringSignSigner) CheckBeforePush(context.Context, string) error {
	s.checks++
	if s.cl.servers > s.atSign {
		return errors.New("the account JWT on the servers changed since it was read")
	}
	return nil
}

// The compare runs after the server set is discovered: a write during discovery is seen, nothing is pushed and
// nothing is left pending. (Compare first, then discover, would let the push overwrite that write.)
func TestPushDiscoversServersBeforeCompare(t *testing.T) {
	w := newWorld14(t)
	dc := &discoverCluster{Cluster: w.in.Cluster}
	ss := &duringSignSigner{Signer: w.in.Signer, cl: dc}
	w.in.Cluster, w.in.Signer = dc, ss
	_, err := Run(context.Background(), w.in)
	if err == nil || !strings.Contains(err.Error(), "changed since it was read") {
		t.Fatalf("err = %v", err)
	}
	if ss.checks != 1 {
		t.Errorf("checks = %d, want 1", ss.checks)
	}
	if len(w.cl.pushes) != 0 {
		t.Errorf("pushed %d JWTs, want none", len(w.cl.pushes))
	}
	if g, ok := pendingGen(t, w.ledger); ok {
		t.Errorf("generation %d is pending although nothing was pushed", g)
	}
}

// A discovery that fails before the push pushes nothing, skips the compare, and leaves nothing pending.
func TestPushDiscoveryFailureRefuses(t *testing.T) {
	probe := newWorld14(t)
	pdc := &discoverCluster{Cluster: probe.in.Cluster}
	psg := &duringSignSigner{Signer: probe.in.Signer, cl: pdc}
	probe.in.Cluster, probe.in.Signer = pdc, psg
	_, _ = Run(context.Background(), probe.in)

	w := newWorld14(t)
	dc := &discoverCluster{Cluster: w.in.Cluster, failAt: psg.atSign + 1}
	cs := &checkSigner{Signer: w.in.Signer}
	w.in.Cluster, w.in.Signer = dc, cs
	if _, err := Run(context.Background(), w.in); err == nil || !strings.Contains(err.Error(), "no server answered") {
		t.Fatalf("err = %v", err)
	}
	if cs.calls != 0 || len(w.cl.pushes) != 0 {
		t.Errorf("checks %d, pushes %d, want none", cs.calls, len(w.cl.pushes))
	}
	if g, ok := pendingGen(t, w.ledger); ok {
		t.Errorf("generation %d is pending although nothing was pushed", g)
	}
}
