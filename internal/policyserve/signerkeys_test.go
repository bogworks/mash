package policyserve

import (
	"context"
	"errors"
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/nats-io/jwt/v2"
	"github.com/nats-io/nkeys"

	"github.com/bogworks/mash/internal/apply"
	"github.com/bogworks/mash/internal/listset"
	"github.com/bogworks/mash/internal/policyapply"
)

// keysWorld is an Issuer over a heldStore whose account JWT carries another tool's scoped key, another owner's group
// key from the key store and a plain key.
type keysWorld struct {
	store   *heldStore
	iss     *Issuer
	foreign string
	other   string
	plain   string
	apub    string
	ours    string
}

func newKeysWorld(t *testing.T, edit func(ac *jwt.AccountClaims)) *keysWorld {
	t.Helper()
	op, _ := nkeys.CreateOperator()
	acct, _ := nkeys.CreateAccount()
	w := &keysWorld{store: &heldStore{}, apub: pubOf(acct)}
	groups := map[string]nkeys.KeyPair{"foo.c": newGroupKey(), "bar.x": newGroupKey()}
	w.ours, w.other = pubOf(groups["foo.c"]), pubOf(groups["bar.x"])
	w.foreign, w.plain = pubOf(newGroupKey()), pubOf(newGroupKey())
	ac := jwt.NewAccountClaims(w.apub)
	addForeignScoped(ac, w.foreign)
	sc := jwt.NewUserScope()
	sc.Key, sc.Role = w.other, "bar.x"
	sc.Template.Pub.Allow.Add("keep.bar.x")
	ac.SigningKeys.AddScopedSigner(sc)
	ac.SigningKeys.Add(w.plain)
	if edit != nil {
		edit(ac)
	}
	tok, err := ac.Encode(op)
	if err != nil {
		t.Fatal(err)
	}
	w.store.tok = tok
	trust, err := apply.NewTrust(pubOf(op), "")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().Add(time.Hour)
	w.iss = &Issuer{Ctx: context.Background(), Keys: storeKeys{op: op, groups: groups}, Resolver: w.store, Cluster: w.store, Account: w.apub,
		Trust: trust, Servers: 1, Owner: "foo", Now: func() time.Time { now = now.Add(2 * time.Second); return now }}
	return w
}

func keysSet(base uint64, sw listset.Switch) listset.ListSet {
	var ents []listset.SwitchEntry
	for _, v := range []listset.Verb{listset.Mail, listset.Prompt, listset.Status, listset.Heartbeat} {
		ents = append(ents, listset.SwitchEntry{Group: "foo.c", Verb: v, Switch: sw})
	}
	return listset.ListSet{Owner: "foo", Base: base, Switches: ents, Senders: []listset.SenderLists{{Sender: "foo.c.core"}}}
}

type refuseAll struct{}

func (refuseAll) Refused(context.Context, string, policyapply.ProbeCred, policyapply.Op, string) (bool, error) {
	return true, nil
}

type noWitnesses struct{}

func (noWitnesses) Closed(context.Context) (map[policyapply.WitnessKey]bool, error) {
	return map[policyapply.WitnessKey]bool{{Server: "s1", Sender: "foo.c.core"}: true}, nil
}

func (w *keysWorld) apply(t *testing.T, l policyapply.Ledger, s policyapply.Signer, ls listset.ListSet, gen uint64) (policyapply.Status, error) {
	t.Helper()
	deps := policyapply.ApplyDeps{
		Ledger: l, Cluster: w.store, Prober: refuseAll{}, Witnesses: noWitnesses{}, Signer: s, Account: w.apub,
		Signers: map[string]string{"foo.c": w.ours}, ProvisionMarkers: policyapply.NewMemProvisionMarkers(),
	}
	return policyapply.Apply(context.Background(), policyapply.ApplyRequest{ListSet: ls, Received: []byte{'b', byte('0' + gen)}, Generation: gen, BaseGeneration: gen - 1}, deps)
}

// The caller sets none of KeptSigners, ForeignSigners and PlainSigners: the Issuer's read of the account JWT gives
// them, so a first and a narrowing generation both apply and the other keys stay as they were. Hidden behind
// SignerFuncs, the same apply is refused at the generation check.
func TestApplyThroughIssuerTakesSignerKeysFromTheRead(t *testing.T) {
	w := newKeysWorld(t, nil)
	before, err := jwt.DecodeAccountClaims(w.store.held())
	if err != nil {
		t.Fatal(err)
	}
	wantForeign := policyapply.ScopeKey(scopeOf(t, before, w.foreign))
	wantOther := policyapply.ScopeKey(scopeOf(t, before, w.other))
	l := policyapply.NewMemLedger(listset.Record{})
	st, err := w.apply(t, l, w.iss, keysSet(0, listset.Shared), 1)
	if err != nil || st.State != policyapply.StateApplied || st.Generation != 1 {
		t.Fatalf("generation 1: %+v %v", st, err)
	}
	if rec, _ := l.InForce(); rec.Generation != 1 {
		t.Fatalf("generation 1 not committed: %d", rec.Generation)
	}
	st, err = w.apply(t, l, w.iss, keysSet(1, listset.Closed), 2)
	if err != nil || st.State != policyapply.StateApplied || st.Generation != 2 || !st.InForce {
		t.Fatalf("generation 2: %+v %v", st, err)
	}
	if rec, _ := l.InForce(); rec.Generation != 2 {
		t.Fatalf("generation 2 not committed: %d", rec.Generation)
	}
	got, err := jwt.DecodeAccountClaims(w.store.held())
	if err != nil {
		t.Fatal(err)
	}
	if policyapply.ScopeKey(scopeOf(t, got, w.foreign)) != wantForeign {
		t.Error("the foreign key's scope changed")
	}
	if policyapply.ScopeKey(scopeOf(t, got, w.other)) != wantOther {
		t.Error("the other owner's group key changed")
	}
	if !got.SigningKeys.Contains(w.plain) {
		t.Error("the plain key was dropped")
	}

	// Without the interface the generation read is not told of the other keys and refuses the target.
	w2 := newKeysWorld(t, nil)
	hidden := policyapply.SignerFuncs{SignFn: w2.iss.Sign, SignPreviousFn: w2.iss.SignPrevious}
	st, err = w2.apply(t, policyapply.NewMemLedger(listset.Record{}), hidden, keysSet(0, listset.Shared), 1)
	if err == nil && st.State == policyapply.StateApplied {
		t.Fatalf("applied without the signer keys: %+v", st)
	}
	if err != nil && !errors.Is(err, policyapply.ErrSignedMismatch) {
		t.Fatalf("err = %v, want the generation check", err)
	}
}

func TestKeysOfMatchesKeptPlainForeign(t *testing.T) {
	ctx := context.Background()
	w := newKeysWorld(t, nil)
	tok, err := w.iss.Sign(listset.Record{Generation: 1}, compileOf(t, keysSet(0, listset.Shared)))
	if err != nil {
		t.Fatal(err)
	}
	got, err := w.iss.KeysOf(tok)
	if err != nil {
		t.Fatal(err)
	}
	kept, _ := w.iss.Kept(ctx, 1)
	plain, _ := w.iss.Plain(ctx)
	foreign, _ := w.iss.Foreign(ctx)
	if !maps.Equal(got.Kept, kept) || !maps.Equal(got.Foreign, foreign) || !slices.Equal(got.Plain, plain) {
		t.Errorf("KeysOf = %+v; Kept %v Foreign %v Plain %v", got, kept, foreign, plain)
	}
	if len(got.Kept) != 1 || len(got.Foreign) != 1 || len(got.Plain) != 1 {
		t.Errorf("want one of each: %+v", got)
	}
	// The lists are copies.
	got.Kept["x"] = "y"
	if again, _ := w.iss.KeysOf(tok); len(again.Kept) != 1 {
		t.Error("KeysOf handed out its own map")
	}
	if _, err := w.iss.KeysOf("not-a-token"); err == nil {
		t.Error("an unknown token was accepted")
	}
}

// A foreign scoped key shaped like an old zone policy is listed in Foreign like any other foreign key (ADR 0204).
func TestKeysOfListsAZoneShapedForeignKey(t *testing.T) {
	zone := pubOf(newGroupKey())
	w := newKeysWorld(t, func(ac *jwt.AccountClaims) { addZoneKey(ac, zone) })
	tok, err := w.iss.Sign(listset.Record{Generation: 1}, compileOf(t, keysSet(0, listset.Shared)))
	if err != nil {
		t.Fatal(err)
	}
	got, err := w.iss.KeysOf(tok)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := got.Foreign[zone]; !ok {
		t.Errorf("Foreign = %v, want the zone-shaped key listed", got.Foreign)
	}
}

func compileOf(t *testing.T, ls listset.ListSet) *listset.Compiled {
	t.Helper()
	c, err := listset.Compile(ls)
	if err != nil {
		t.Fatal(err)
	}
	return c
}
