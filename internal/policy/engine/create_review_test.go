package engine

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/jwt/v2"
	"github.com/nats-io/nkeys"

	"github.com/bogworks/mash/internal/apply"
	"github.com/bogworks/mash/internal/listset"
	"github.com/bogworks/mash/internal/policyapply"
)

func senders(ls listset.ListSet, t *testing.T) []string {
	t.Helper()
	c, err := listset.Compile(ls)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range c.Endpoints {
		out = append(out, e.Sender)
	}
	return out
}

// An apply that listed the endpoints before a create finished must not rebuild the account without the new endpoint.
func TestApplyRefusesAListingOlderThanACreate(t *testing.T) {
	ctx := context.Background()
	w := newCreateWorld(t, true)
	if _, err := createEndpoint(ctx, w.d, "acme.dev.c", w.rec.Generation, nil); err != nil {
		t.Fatal(err)
	}
	now := []string{"acme.dev.a", "acme.ops.b", "acme.dev.c"}
	list := func(context.Context) ([]string, error) { return now, nil }
	check := func(target listset.ListSet) error {
		hook := listingFence(w.ledger, list, target)
		if hook == nil {
			return nil
		}
		return hook(ctx, policyapply.FencePush)
	}
	var se *StaleListingError
	if err := check(w.ls); !errors.As(err, &se) || !slices.Equal(se.Endpoints, []string{"acme.dev.c"}) {
		t.Fatalf("stale target: %v", err)
	}
	fresh, _, _ := w.ledger.InForceListSet()
	if err := check(fresh); err != nil {
		t.Errorf("a target with the new endpoint: %v", err)
	}
	now = []string{"acme.dev.a", "acme.ops.b"} // deleted since: an apply drops it
	if err := check(w.ls); err != nil {
		t.Errorf("a deleted endpoint: %v", err)
	}
}

type lockedKeys struct {
	*fakeKeys
	ledger   *lockLedger
	held     bool
	outOrder bool
	err      error
}

func (k *lockedKeys) WriteAccount(_ time.Duration, write func() error) error {
	if k.err != nil {
		return k.err
	}
	k.held, k.outOrder = true, !k.ledger.locked
	defer func() { k.held = false }()
	return write()
}

type watchCluster struct {
	*fakeCluster
	seen func(string)
}

func (c watchCluster) Push(ctx context.Context, tok string, names []string) ([]apply.ServerAck, error) {
	c.seen("push")
	return c.fakeCluster.Push(ctx, tok, names)
}

func (c watchCluster) AppliedAll(ctx context.Context, acct string) (map[string]apply.Applied, error) {
	c.seen("proof")
	return c.fakeCluster.AppliedAll(ctx, acct)
}

type watchAdder struct {
	*fakeAdder
	seen func(string)
}

func (a watchAdder) AddEndpoint(ctx context.Context, ep listset.EndpointTemplate) (string, bool, error) {
	a.seen("read")
	return a.fakeAdder.AddEndpoint(ctx, ep)
}

// The account write of a create is made under the key-store lock that revoke takes, inside the ledger lock.
func TestCreateEndpointHoldsTheKeyStoreLockAcrossTheWrite(t *testing.T) {
	w := newCreateWorld(t, true)
	keys := &lockedKeys{fakeKeys: w.keys, ledger: w.ledger}
	got := map[string]bool{}
	seen := func(step string) { got[step] = got[step] || keys.held }
	kp, _ := w.keys.EndpointKey("acme.dev.c", true)
	pub, _ := kp.PublicKey()
	w.adder.tok, w.adder.done = w.accountToken(t, 0, pub), false
	w.d.Keys, w.d.Adder, w.d.Cluster = keys, watchAdder{w.adder, seen}, watchCluster{w.cl, seen}
	if _, err := createEndpoint(context.Background(), w.d, "acme.dev.c", w.rec.Generation, nil); err != nil {
		t.Fatal(err)
	}
	for _, step := range []string{"read", "push", "proof"} {
		if !got[step] {
			t.Errorf("%s ran without the key-store lock", step)
		}
	}
	if keys.held || keys.outOrder {
		t.Errorf("still held %v, taken outside the ledger lock %v", keys.held, keys.outOrder)
	}

	w = newCreateWorld(t, true)
	busy := errors.New("busy")
	w.d.Keys = &lockedKeys{fakeKeys: w.keys, ledger: w.ledger, err: busy}
	if _, err := createEndpoint(context.Background(), w.d, "acme.dev.c", w.rec.Generation, nil); !errors.Is(err, busy) || w.adder.calls != 0 {
		t.Errorf("lock held elsewhere: err %v, account read %d times", err, w.adder.calls)
	}
}

// An endpoint in force keeps its template, whether or not the directory still lists it: a create reads no directory.
func TestCreateEndpointKeepsAnUnlistedEndpointInForce(t *testing.T) {
	w := newCreateWorldWith(t, true, []string{"acme.dev.a", "acme.dev.d", "acme.ops.b"}, "s1")
	if _, err := createEndpoint(context.Background(), w.d, "acme.dev.c", w.rec.Generation, nil); err != nil {
		t.Fatal(err)
	}
	ls, _, _ := w.ledger.InForceListSet()
	if got := senders(ls, t); !slices.Contains(got, "acme.dev.d") || len(got) != 4 {
		t.Errorf("senders in force %v", got)
	}
}

// A record over the JWT library's own 1 MiB cap cannot be encoded: the signing's refusal reaches the caller as a full
// account, with the size the record would have had.
func TestCreateEndpointOverTheDecoderCapIsASizeRefusal(t *testing.T) {
	w := newCreateWorld(t, true)
	ac := jwt.NewAccountClaims(w.acct)
	ac.Tags.Add(strings.Repeat("x", jwt.MaxTokenSize))
	_, err := listset.SignAccount(ac, w.op)
	var over *listset.OverCapError
	if !errors.As(err, &over) {
		t.Fatalf("signing an over-cap account: %v", err)
	}
	w.adder.err, w.adder.done = over, false
	_, err = createEndpoint(context.Background(), w.d, "acme.dev.c", w.rec.Generation, nil)
	var se *CreateSizeError
	if !errors.As(err, &se) || se.Bytes != over.Bytes || se.Bytes <= jwt.MaxTokenSize || len(se.Problems) != 1 || w.cl.pushes != 0 {
		t.Fatalf("pushes %d, err = %.300v", w.cl.pushes, err)
	}
}

// The fullness warning counts what the signed account record really carries, foreign keys included.
func TestCreateWarningsCountTheSignedRecord(t *testing.T) {
	w := newCreateWorld(t, true)
	gf, err := listset.DecodeGroups(w.rcv)
	if err != nil {
		t.Fatal(err)
	}
	next, err := listset.Compile(w.ls)
	if err != nil {
		t.Fatal(err)
	}
	var foreign []string
	for i := 0; i < 60; i++ {
		kp, _ := nkeys.CreateAccount()
		pub, _ := kp.PublicKey()
		foreign = append(foreign, pub)
	}
	acct := w.accountToken(t, 0, foreign...)
	limit := len(acct) + 100
	got := createWarnings(gf, []string{"acme.dev.a", "acme.ops.b"}, "acme.dev.a", next, acct, "acme", []listset.ServerLimits{{Server: "s1", MaxAccountJWT: limit}})
	if len(got) != 1 || !strings.Contains(got[0], "% full: room for about 0 more endpoints") {
		t.Fatalf("warnings %q (record %d of %d bytes)", got, len(acct), limit)
	}
}

type failingPush struct{ *fakeCluster }

func (failingPush) Push(context.Context, string, []string) ([]apply.ServerAck, error) {
	return nil, errors.New("timed out")
}

// A failure after the push may have reached a server says so; a failure before it does not.
func TestCreateEndpointSaysWhenTheWriteMayHaveReachedAServer(t *testing.T) {
	w := newCreateWorld(t, true)
	w.adder.done = false
	w.d.Cluster = failingPush{w.cl}
	_, err := createEndpoint(context.Background(), w.d, "acme.dev.c", w.rec.Generation, nil)
	var me *CreateMayBeWrittenError
	if !errors.As(err, &me) || !strings.Contains(err.Error(), "push: timed out") {
		t.Fatalf("err = %v", err)
	}
	_, err = createEndpoint(context.Background(), w.d, "acme.dev.c", w.rec.Generation+1, nil)
	if errors.As(err, &me) {
		t.Fatalf("nothing was pushed: %v", err)
	}
}

// A create lowers no endpoint but the ones in force and the new one: one that only the directory lists (created with
// the policy switch off) has no scoped key, so it must not be committed. The next apply of the file is what adds it.
func TestCreateEndpointLeavesADirectoryOnlyEndpointToApply(t *testing.T) {
	ctx := context.Background()
	w := newCreateWorld(t, true)
	listing := []string{"acme.dev.a", "acme.ops.b", "acme.dev.d"}
	if _, err := createEndpoint(ctx, w.d, "acme.dev.c", w.rec.Generation, nil); err != nil {
		t.Fatal(err)
	}
	gf, err := listset.DecodeGroups(w.rcv)
	if err != nil {
		t.Fatal(err)
	}
	ls, err := listset.Lower(gf, append(slices.Clone(listing), "acme.dev.c"))
	if err != nil {
		t.Fatal(err)
	}
	// The apply stops where it signs: it has a change to push by then.
	reached := errors.New("changed")
	var added []string
	st, err := policyapply.Apply(ctx, policyapply.ApplyRequest{ListSet: ls, Received: w.rcv}, policyapply.ApplyDeps{
		Ledger: w.ledger, Cluster: w.cl, Account: w.acct, Trust: w.d.Trust,
		Signers: map[string]string{},
		Signer: policyapply.SignerFuncs{SignFn: func(_ listset.Record, target *listset.Compiled) (string, error) {
			held, _, err := w.ledger.InForceListSet()
			if err != nil {
				return "", err
			}
			prev, err := listset.Compile(held)
			if err != nil {
				return "", err
			}
			for _, e := range target.Endpoints {
				if !slices.ContainsFunc(prev.Endpoints, func(p listset.EndpointTemplate) bool { return p.Sender == e.Sender }) {
					added = append(added, e.Sender)
				}
			}
			return "", reached
		}},
	})
	if !errors.Is(err, reached) || !slices.Equal(added, []string{"acme.dev.d"}) {
		t.Fatalf("apply: state %q, err %v, added %v", st.State, err, added)
	}
}

// The push is refused when the target and the directory no longer hold the same endpoints: one was deleted since the
// endpoints were listed (the push would put its key back), or, before the first policy, one was created (#2530).
func TestApplyRefusesAListingThatNoLongerHolds(t *testing.T) {
	ctx := context.Background()
	w := newCreateWorld(t, true)
	now := []string{"acme.dev.a"} // acme.ops.b was deleted
	list := func(context.Context) ([]string, error) { return now, nil }
	var se *StaleListingError
	err := listingFence(w.ledger, list, w.ls)(ctx, policyapply.FencePush)
	if !errors.As(err, &se) || !slices.Equal(se.Deleted, []string{"acme.ops.b"}) || len(se.Endpoints) != 0 {
		t.Errorf("a deleted endpoint in the target: %v", err)
	} else if want := "acme.ops.b was deleted while this apply was being planned; nothing was changed"; err.Error() != want {
		t.Errorf("message %q", err)
	}
	first := policyapply.NewMemLedger(listset.Record{})
	now = []string{"acme.dev.a", "acme.ops.b", "acme.dev.c"} // created before the first apply pushed
	err = listingFence(first, list, w.ls)(ctx, policyapply.FencePush)
	if !errors.As(err, &se) || !slices.Equal(se.Endpoints, []string{"acme.dev.c"}) {
		t.Errorf("a create before the first apply: %v", err)
	}
	now = now[:2]
	if err := listingFence(first, list, w.ls)(ctx, policyapply.FencePush); err != nil {
		t.Errorf("an unchanged directory: %v", err)
	}
}
