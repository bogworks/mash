package policyserve

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/nats-io/jwt/v2"
	"github.com/nats-io/nkeys"

	"github.com/bogworks/mash/internal/apply"
	"github.com/bogworks/mash/internal/ctlkeys"
	"github.com/bogworks/mash/internal/listset"
	"github.com/bogworks/mash/internal/policyapply"
)

// storeKeys is a Keys with an operator key and any number of owner group keys.
type storeKeys struct {
	op      nkeys.KeyPair
	groups  map[string]nkeys.KeyPair
	eps     map[string]nkeys.KeyPair // endpoint keys
	signing nkeys.KeyPair            // the account signing key (signing.nk); nil when none
}

func (s storeKeys) Signing() (nkeys.KeyPair, string, error) {
	if s.signing == nil {
		return nil, "", ctlkeys.ErrNoSigningKey
	}
	kp, err := nkeys.FromSeed(mustSeed(s.signing))
	pub, _ := kp.PublicKey()
	return kp, pub, err
}

func (s storeKeys) Operator() (nkeys.KeyPair, string, error) {
	kp, err := nkeys.FromSeed(mustSeed(s.op))
	pub, _ := kp.PublicKey()
	return kp, pub, err
}

func (s storeKeys) GroupKey(g string, _ bool) (nkeys.KeyPair, error) {
	kp, ok := s.groups[g]
	if !ok {
		return nil, errors.New("no key")
	}
	return nkeys.FromSeed(mustSeed(kp))
}

func (s storeKeys) GroupPublics() (map[string]string, error) {
	out := map[string]string{}
	for g, kp := range s.groups {
		out[g], _ = kp.PublicKey()
	}
	return out, nil
}

func (s storeKeys) EndpointKey(e string, _ bool) (nkeys.KeyPair, error) {
	kp, ok := s.eps[e]
	if !ok {
		return nil, fmt.Errorf("%w %q", ctlkeys.ErrNoEndpointKey, e)
	}
	return nkeys.FromSeed(mustSeed(kp))
}

func (s storeKeys) EndpointPublics() (map[string]string, error) {
	out := map[string]string{}
	for e, kp := range s.eps {
		out[e], _ = kp.PublicKey()
	}
	return out, nil
}

// oneJWT is a Resolver whose one server holds tok.
type oneJWT struct{ tok string }

func (r oneJWT) Lookup(context.Context, string) (string, error) { return r.tok, nil }
func (r oneJWT) LookupAll(context.Context, string, int) ([]string, error) {
	return []string{r.tok}, nil
}
func (oneJWT) AppliedAll(context.Context, string) (map[string]apply.Applied, error) {
	return map[string]apply.Applied{"s1": {NotLoaded: true}}, nil
}
func (oneJWT) Servers(context.Context) (apply.ServerSet, error) {
	return apply.ServerSet{Names: []string{"s1"}, Servers: []apply.ServerRef{{ID: "s1", Name: "s1"}}, Expected: 1}, nil
}
func (oneJWT) Push(context.Context, string, []string) ([]apply.ServerAck, error) { return nil, nil }

func newGroupKey() nkeys.KeyPair { kp, _ := nkeys.CreateAccount(); return kp }

func scopeOf(t *testing.T, ac *jwt.AccountClaims, pub string) *jwt.UserScope {
	t.Helper()
	sc, ok := ac.SigningKeys.GetScope(pub)
	if !ok {
		t.Fatalf("signing key %.8s is not in the account JWT", pub)
	}
	us, ok := sc.(*jwt.UserScope)
	if !ok {
		t.Fatalf("signing key %.8s is not scoped", pub)
	}
	return us
}

func pubOf(kp nkeys.KeyPair) string { p, _ := kp.PublicKey(); return p }

func TestSignKeepsOtherOwnersGroupKeys(t *testing.T) {
	op, _ := nkeys.CreateOperator()
	acct, _ := nkeys.CreateAccount()
	apub := pubOf(acct)
	keys := storeKeys{op: op, groups: map[string]nkeys.KeyPair{
		"foo.c": newGroupKey(), "foo.gone": newGroupKey(), "bar.d": newGroupKey(),
	}}
	ac := jwt.NewAccountClaims(apub)
	for _, g := range []string{"foo.c", "foo.gone", "bar.d"} {
		sc := jwt.NewUserScope()
		sc.Key, sc.Role = pubOf(keys.groups[g]), g
		sc.Template.Pub.Allow.Add("keep." + g)
		ac.SigningKeys.AddScopedSigner(sc)
	}
	tok, err := ac.Encode(op)
	if err != nil {
		t.Fatal(err)
	}
	trust, err := apply.NewTrust(pubOf(op), "")
	if err != nil {
		t.Fatal(err)
	}
	c, err := listset.Compile(listset.ListSet{
		Owner: "foo",
		Switches: []listset.SwitchEntry{{Group: "foo.c", Verb: listset.Mail, Switch: listset.Closed}, {Group: "foo.c", Verb: listset.Prompt, Switch: listset.Closed},
			{Group: "foo.c", Verb: listset.Status, Switch: listset.Closed}, {Group: "foo.c", Verb: listset.Heartbeat, Switch: listset.Closed}},
		Senders: []listset.SenderLists{{Sender: "foo.c.x"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().Add(5 * time.Second)
	iss := &Issuer{Ctx: context.Background(), Keys: keys, Resolver: oneJWT{tok}, Account: apub, Trust: trust, Servers: 1, Owner: "foo",
		Now: func() time.Time { return now }}
	out, err := iss.Sign(listset.Record{}, c)
	if err != nil {
		t.Fatal(err)
	}
	got, err := jwt.DecodeAccountClaims(out)
	if err != nil {
		t.Fatal(err)
	}
	// The other owner's signer stays, with its own scope.
	us := scopeOf(t, got, pubOf(keys.groups["bar.d"]))
	if us.Role != "bar.d" || !slices.Contains([]string(us.Template.Pub.Allow), "keep.bar.d") {
		t.Errorf("the other owner's scope changed: %+v", us)
	}
	// This owner's group of the list set is there; a group of this owner no longer in the list set is gone.
	scopeOf(t, got, pubOf(keys.groups["foo.c"]))
	if _, ok := got.SigningKeys.GetScope(pubOf(keys.groups["foo.gone"])); ok {
		t.Error("a group of this owner that left the list set still has a valid signer")
	}
}

func TestSignPreviousRefusesAnotherAccountsJWT(t *testing.T) {
	op, _ := nkeys.CreateOperator()
	mine, _ := nkeys.CreateAccount()
	other, _ := nkeys.CreateAccount()
	stranger, _ := nkeys.CreateOperator()
	now := time.Now()
	iss := &Issuer{Ctx: context.Background(), Keys: memKeys{op}, Account: pubOf(mine), Now: func() time.Time { return now.Add(2 * time.Second) }}

	otherTok, _ := jwt.NewAccountClaims(pubOf(other)).Encode(op)
	if _, err := iss.SignPrevious(policyapply.PreviousClaims{JWT: otherTok}, nil); err == nil {
		t.Error("the JWT of another account was re-signed")
	}
	foreignTok, _ := jwt.NewAccountClaims(pubOf(mine)).Encode(stranger)
	if _, err := iss.SignPrevious(policyapply.PreviousClaims{JWT: foreignTok}, nil); err == nil {
		t.Error("a JWT issued by a key that is not the operator was re-signed")
	}
}

func TestSignPreviousStampsThePlannedRevocationTime(t *testing.T) {
	op, _ := nkeys.CreateOperator()
	acct, _ := nkeys.CreateAccount()
	apub, _ := acct.PublicKey()
	prevTok, err := jwt.NewAccountClaims(apub).Encode(op)
	if err != nil {
		t.Fatal(err)
	}
	u1, _ := nkeys.CreateUser()
	u2, _ := nkeys.CreateUser()
	k1, _ := u1.PublicKey()
	k2, _ := u2.PublicKey()
	future := time.Now().Add(time.Hour).Truncate(time.Second)
	iss := &Issuer{Ctx: context.Background(), Keys: memKeys{op}, Account: apub, Now: func() time.Time { return time.Now().Add(2 * time.Second) }}
	before := time.Now().Unix()
	tok, err := iss.SignPrevious(policyapply.PreviousClaims{JWT: prevTok, RevokeAt: map[string]time.Time{k1: future}}, []string{k1, k2})
	if err != nil {
		t.Fatal(err)
	}
	c, err := jwt.DecodeAccountClaims(tok)
	if err != nil {
		t.Fatal(err)
	}
	if c.Revocations[k1] != future.Unix() {
		t.Errorf("planned key stamped %d, want %d", c.Revocations[k1], future.Unix())
	}
	if got := c.Revocations[k2]; got < before || got > before+5 {
		t.Errorf("unplanned key stamped %d, want about now (%d)", got, before)
	}
}

// signerWorld is an account JWT with another tool's scoped signing key (w.plain, the name is historical: it is the
// foreign key) and another owner's held group key, and an Issuer for owner foo over it.
type signerWorld struct {
	keys        storeKeys
	acct        string
	plain       string
	otherOwner  string
	iss         *Issuer
	compiled    *listset.Compiled
	targetGroup string
}

func newSignerWorld(t *testing.T) *signerWorld {
	t.Helper()
	op, _ := nkeys.CreateOperator()
	acct, _ := nkeys.CreateAccount()
	w := &signerWorld{acct: pubOf(acct), plain: pubOf(newGroupKey()), targetGroup: "foo.c"}
	w.keys = storeKeys{op: op, groups: map[string]nkeys.KeyPair{"foo.c": newGroupKey(), "bar.d": newGroupKey()}}
	w.otherOwner = pubOf(w.keys.groups["bar.d"])
	ac := jwt.NewAccountClaims(w.acct)
	addForeignScoped(ac, w.plain)
	sc := jwt.NewUserScope()
	sc.Key, sc.Role = w.otherOwner, "bar.d"
	sc.Template.Pub.Allow.Add("keep.bar.d")
	ac.SigningKeys.AddScopedSigner(sc)
	tok, err := ac.Encode(op)
	if err != nil {
		t.Fatal(err)
	}
	trust, err := apply.NewTrust(pubOf(op), "")
	if err != nil {
		t.Fatal(err)
	}
	w.compiled, err = listset.Compile(listset.ListSet{
		Owner: "foo",
		Switches: []listset.SwitchEntry{{Group: "foo.c", Verb: listset.Mail, Switch: listset.Closed}, {Group: "foo.c", Verb: listset.Prompt, Switch: listset.Closed},
			{Group: "foo.c", Verb: listset.Status, Switch: listset.Closed}, {Group: "foo.c", Verb: listset.Heartbeat, Switch: listset.Closed}},
		Senders: []listset.SenderLists{{Sender: "foo.c.x"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().Add(5 * time.Second)
	w.iss = &Issuer{Ctx: context.Background(), Keys: w.keys, Resolver: oneJWT{tok}, Account: w.acct, Trust: trust, Servers: 1, Owner: "foo",
		Now: func() time.Time { return now }}
	return w
}

func TestSignWithOnlyMashKeys(t *testing.T) {
	w := newSignerWorld(t)
	w.iss.Resolver = oneJWT{tokOf(t, w, false)}
	if _, err := w.iss.Sign(listset.Record{Generation: 1}, w.compiled); err != nil {
		t.Fatal(err)
	}
}

// tokOf is the world's account JWT without the plain key.
func tokOf(t *testing.T, w *signerWorld, plain bool) string {
	t.Helper()
	ac := jwt.NewAccountClaims(w.acct)
	if plain {
		addForeignScoped(ac, w.plain)
	}
	sc := jwt.NewUserScope()
	sc.Key, sc.Role = w.otherOwner, "bar.d"
	ac.SigningKeys.AddScopedSigner(sc)
	tok, err := ac.Encode(w.keys.op)
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

// addForeignScoped adds a scoped signing key that is not an owner group key of any key store (another issuer's).
func addForeignScoped(ac *jwt.AccountClaims, key string) {
	sc := jwt.NewUserScope()
	sc.Key, sc.Role = key, "other.role"
	sc.Template.Pub.Allow.Add("other.>")
	ac.SigningKeys.AddScopedSigner(sc)
}

// Foreign plain signing keys (the admin's and connected users' other issuers) are carried: never non-mash, never dropped.
func TestSignCarriesEveryPlainSigningKey(t *testing.T) {
	op, _ := nkeys.CreateOperator()
	acct, _ := nkeys.CreateAccount()
	apub := pubOf(acct)
	plain1, plain2 := pubOf(newGroupKey()), pubOf(newGroupKey())
	keys := storeKeys{op: op, groups: map[string]nkeys.KeyPair{"foo.c": newGroupKey()}}
	ac := jwt.NewAccountClaims(apub)
	ac.SigningKeys.Add(plain1)
	ac.SigningKeys.Add(plain2)
	tok, err := ac.Encode(op)
	if err != nil {
		t.Fatal(err)
	}
	trust, err := apply.NewTrust(pubOf(op), "")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().Add(5 * time.Second)
	iss := &Issuer{Ctx: context.Background(), Keys: keys, Resolver: oneJWT{tok}, Account: apub, Trust: trust, Servers: 1, Owner: "foo",
		Now: func() time.Time { return now }}
	c, err := listset.Compile(listset.ListSet{
		Owner: "foo",
		Switches: []listset.SwitchEntry{{Group: "foo.c", Verb: listset.Mail, Switch: listset.Closed}, {Group: "foo.c", Verb: listset.Prompt, Switch: listset.Closed},
			{Group: "foo.c", Verb: listset.Status, Switch: listset.Closed}, {Group: "foo.c", Verb: listset.Heartbeat, Switch: listset.Closed}},
		Senders: []listset.SenderLists{{Sender: "foo.c.x"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	plain, err := iss.Plain(context.Background())
	if err != nil || len(plain) != 2 {
		t.Fatalf("Plain = %v, %v", plain, err)
	}
	for _, g := range []uint64{1, 2} {
		out, err := iss.Sign(listset.Record{Generation: g}, c)
		if err != nil {
			t.Fatalf("generation %d: %v", g, err)
		}
		got, err := jwt.DecodeAccountClaims(out)
		if err != nil {
			t.Fatal(err)
		}
		for _, k := range []string{plain1, plain2} {
			if !got.SigningKeys.Contains(k) {
				t.Errorf("generation %d: plain key dropped", g)
			}
		}
		if _, err := iss.Kept(context.Background(), g); err != nil {
			t.Errorf("Kept %d: %v", g, err)
		}
		if gen, ok := policyapply.GenerationOf(out, []policyapply.Candidate{{Generation: g, Compiled: c, Signers: map[string]string{"foo.c": pubOf(keys.groups["foo.c"])}, Plain: plain}}); !ok || gen != g {
			t.Errorf("generation %d: the generation read fails with the plain keys carried", g)
		}
	}
}

// addZoneKey adds a foreign scoped signing key shaped like the zone policy of an older release (ADR 0091): its template
// carries the legacy tag line.
func addZoneKey(ac *jwt.AccountClaims, key string) {
	sc := jwt.NewUserScope()
	sc.Key, sc.Role = key, "zone.role"
	sc.Template.Pub.Allow.Add("agents.mail.*.acme.{{tag(allow)}}")
	ac.SigningKeys.AddScopedSigner(sc)
}

// addOrdersKey adds another tool's scoped signing key with a template that is no zone line.
func addOrdersKey(ac *jwt.AccountClaims, key string) {
	sc := jwt.NewUserScope()
	sc.Key, sc.Role = key, "orders"
	sc.Template.Pub.Allow.Add("orders.>")
	sc.Template.Sub.Allow.Add("_INBOX.orders.>")
	ac.SigningKeys.AddScopedSigner(sc)
}

// worldWith is a signerWorld whose account JWT carries mash's group key foo.c, another owner's bar.d, and the key that
// add makes.
func worldWith(t *testing.T, add func(*jwt.AccountClaims, string)) (*signerWorld, string) {
	t.Helper()
	w := newSignerWorld(t)
	foreign := pubOf(newGroupKey())
	ac := jwt.NewAccountClaims(w.acct)
	add(ac, foreign)
	for _, g := range []string{"foo.c", "bar.d"} {
		sc := jwt.NewUserScope()
		sc.Key, sc.Role = pubOf(w.keys.groups[g]), g
		sc.Template.Pub.Allow.Add("old." + g)
		ac.SigningKeys.AddScopedSigner(sc)
	}
	tok, err := ac.Encode(w.keys.op)
	if err != nil {
		t.Fatal(err)
	}
	w.iss.Resolver = oneJWT{tok}
	return w, foreign
}

func compileFoo(t *testing.T, mail listset.Switch) *listset.Compiled {
	t.Helper()
	c, err := listset.Compile(listset.ListSet{
		Owner: "foo",
		Switches: []listset.SwitchEntry{{Group: "foo.c", Verb: listset.Mail, Switch: mail}, {Group: "foo.c", Verb: listset.Prompt, Switch: listset.Closed},
			{Group: "foo.c", Verb: listset.Status, Switch: listset.Closed}, {Group: "foo.c", Verb: listset.Heartbeat, Switch: listset.Closed}},
		Senders: []listset.SenderLists{{Sender: "foo.c.x"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func scopeJSON(t *testing.T, ac *jwt.AccountClaims, pub string) string {
	t.Helper()
	b, err := json.Marshal(scopeOf(t, ac, pub))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// ADR 0204: another tool's scoped signing key is carried, key and template unchanged, on the first generation and on
// every later one.
func TestSignCarriesAnotherToolsScopedKeyUnchangedOnEveryGeneration(t *testing.T) {
	w, foreign := worldWith(t, addOrdersKey)
	base, err := jwt.DecodeAccountClaims(mustLookup(t, w))
	if err != nil {
		t.Fatal(err)
	}
	want := scopeJSON(t, base, foreign)
	for _, g := range []uint64{1, 2, 7} {
		out, err := w.iss.Sign(listset.Record{Generation: g}, w.compiled)
		if err != nil {
			t.Fatalf("generation %d: %v", g, err)
		}
		got, err := jwt.DecodeAccountClaims(out)
		if err != nil {
			t.Fatal(err)
		}
		if have := scopeJSON(t, got, foreign); have != want {
			t.Errorf("generation %d: the foreign scope changed:\n got %s\nwant %s", g, have, want)
		}
		if us := scopeOf(t, got, foreign); us.Role != "orders" || !slices.Contains([]string(us.Template.Pub.Allow), "orders.>") ||
			!slices.Contains([]string(us.Template.Sub.Allow), "_INBOX.orders.>") {
			t.Errorf("generation %d: scope %+v", g, us)
		}
		scopeOf(t, got, w.otherOwner)
		if k, err := w.iss.Kept(context.Background(), g); err != nil || k["bar.d"] != w.otherOwner || len(k) != 1 {
			t.Errorf("generation %d: Kept %v %v", g, k, err)
		}
	}
}

func mustLookup(t *testing.T, w *signerWorld) string {
	t.Helper()
	tok, err := w.iss.Resolver.Lookup(context.Background(), w.acct)
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

// ADR 0204: a list set that narrows access is signed, not refused, while another tool's scoped key is present; the
// narrowed template is mash's group key's and the foreign key is unchanged.
func TestSignSignsANarrowingListSetBesideAnotherToolsScopedKey(t *testing.T) {
	w, foreign := worldWith(t, addOrdersKey)
	wide, narrow := compileFoo(t, listset.Shared), compileFoo(t, listset.Closed)
	if reflect.DeepEqual(wide.Templates, narrow.Templates) {
		t.Fatal("the two list sets compile to the same templates: the test narrows nothing")
	}
	base, err := jwt.DecodeAccountClaims(mustLookup(t, w))
	if err != nil {
		t.Fatal(err)
	}
	want := scopeJSON(t, base, foreign)
	// generation 1 signs the wide list set; it becomes the account JWT the servers hold
	out1, err := w.iss.Sign(listset.Record{Generation: 1}, wide)
	if err != nil {
		t.Fatal(err)
	}
	w.iss.Resolver = oneJWT{out1}
	out2, err := w.iss.Sign(listset.Record{Generation: 2}, narrow)
	if err != nil {
		t.Fatalf("the narrowing generation was refused: %v", err)
	}
	got, err := jwt.DecodeAccountClaims(out2)
	if err != nil {
		t.Fatal(err)
	}
	if have := scopeJSON(t, got, foreign); have != want {
		t.Errorf("the foreign scope changed:\n got %s\nwant %s", have, want)
	}
	us := scopeOf(t, got, pubOf(w.keys.groups["foo.c"]))
	if !reflect.DeepEqual(us.Template.Permissions, narrow.Templates[0].Permissions) {
		t.Errorf("mash's group key does not carry the narrowed template: %+v", us.Template.Permissions)
	}
}

// ADR 0204: a zone-shaped foreign scoped key is carried unchanged on every generation by Sign, and Kept and Foreign
// treat it like any other foreign key: the key store tells own keys from foreign ones, never a template.
func TestZoneShapedForeignKeyIsCarriedOnEveryGeneration(t *testing.T) {
	w, zone := worldWith(t, addZoneKey)
	base, err := jwt.DecodeAccountClaims(mustLookup(t, w))
	if err != nil {
		t.Fatal(err)
	}
	want, _ := base.SigningKeys.GetScope(zone)
	for _, g := range []uint64{1, 2, 7} {
		out, err := w.iss.Sign(listset.Record{Generation: g}, w.compiled)
		if err != nil {
			t.Fatalf("generation %d: Sign: %v", g, err)
		}
		signed, err := jwt.DecodeAccountClaims(out)
		if err != nil {
			t.Fatal(err)
		}
		got, _ := signed.SigningKeys.GetScope(zone)
		if got == nil || policyapply.ScopeKey(got) != policyapply.ScopeKey(want) {
			t.Errorf("generation %d: the zone-shaped key was not carried unchanged", g)
		}
		k, err := w.iss.Kept(context.Background(), g)
		if err != nil {
			t.Fatalf("generation %d: Kept: %v", g, err)
		}
		for _, pub := range k {
			if pub == zone {
				t.Errorf("generation %d: Kept lists the zone-shaped key", g)
			}
		}
		f, err := w.iss.Foreign(context.Background())
		if err != nil || f[zone] != policyapply.ScopeKey(want) {
			t.Errorf("generation %d: Foreign = %v, %v", g, f, err)
		}
	}
}

// A zone-shaped foreign key beside another tool's scoped key: both are carried unchanged.
func TestZoneShapedForeignKeyIsCarriedBesideAnotherForeignKey(t *testing.T) {
	w, foreign := worldWith(t, addOrdersKey)
	zone := pubOf(newGroupKey())
	base, err := jwt.DecodeAccountClaims(mustLookup(t, w))
	if err != nil {
		t.Fatal(err)
	}
	addZoneKey(base, zone)
	tok, err := base.Encode(w.keys.op)
	if err != nil {
		t.Fatal(err)
	}
	w.iss.Resolver = oneJWT{tok}
	out, err := w.iss.Sign(listset.Record{Generation: 1}, w.compiled)
	if err != nil {
		t.Fatal(err)
	}
	signed, err := jwt.DecodeAccountClaims(out)
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{zone, foreign} {
		if sc, _ := signed.SigningKeys.GetScope(k); sc == nil {
			t.Errorf("foreign key %.8s was not carried", k)
		}
	}
	f, err := w.iss.Foreign(context.Background())
	if err != nil || len(f) != 2 {
		t.Errorf("Foreign = %v, %v", f, err)
	}
}

// Kept does not error for another tool's scoped key and does not list it.
func TestKeptCarriesAnotherToolsScopedKey(t *testing.T) {
	w, foreign := worldWith(t, addOrdersKey)
	k, err := w.iss.Kept(context.Background(), 1)
	if err != nil {
		t.Fatal(err)
	}
	for _, pub := range k {
		if pub == foreign {
			t.Error("Kept lists the foreign key")
		}
	}
}

// Foreign lists another tool's scoped key in the form the generation read compares, and the
// JWT Sign builds reads back as the generation with it listed.
func TestForeignListsAnotherToolsScopedKey(t *testing.T) {
	w, foreign := worldWith(t, addOrdersKey)
	f, err := w.iss.Foreign(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	base, err := jwt.DecodeAccountClaims(mustLookup(t, w))
	if err != nil {
		t.Fatal(err)
	}
	sc, _ := base.SigningKeys.GetScope(foreign)
	if len(f) != 1 || f[foreign] != policyapply.ScopeKey(sc) {
		t.Fatalf("Foreign = %v", f)
	}
	out, err := w.iss.Sign(listset.Record{Generation: 1}, w.compiled)
	if err != nil {
		t.Fatal(err)
	}
	signers := map[string]string{}
	for _, tpl := range w.compiled.Templates {
		signers[tpl.Group] = pubOf(w.keys.groups[tpl.Group])
	}
	kept, err := w.iss.Kept(context.Background(), 1)
	if err != nil {
		t.Fatal(err)
	}
	cand := policyapply.Candidate{Generation: 1, Compiled: w.compiled, Signers: signers, Kept: kept, Foreign: f}
	if g, ok := policyapply.GenerationOf(out, []policyapply.Candidate{cand}); !ok || g != 1 {
		t.Error("the signed generation does not read back with the foreign key listed")
	}
	cand.Foreign = nil
	if _, ok := policyapply.GenerationOf(out, []policyapply.Candidate{cand}); ok {
		t.Error("the foreign key was read as no key beyond mash's")
	}
}
