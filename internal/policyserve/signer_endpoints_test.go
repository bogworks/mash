package policyserve

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/jwt/v2"
	"github.com/nats-io/nkeys"

	"github.com/bogworks/mash/internal/apply"
	"github.com/bogworks/mash/internal/ctlkeys"
	"github.com/bogworks/mash/internal/listset"
)

// endpointWorld is an account JWT with this owner's old group keys, another owner's endpoint key, another tool's scoped
// key and a plain key, and an Issuer over it.
type endpointWorld struct {
	keys           storeKeys
	tok            string
	apub           string
	otherEP        string // another owner's endpoint key
	tool, plain    string
	oldGroup       string
	c              *listset.CompiledEndpoints
	newIssuer      func(limits []listset.ServerLimits) *Issuer
	otherEPTplRole string
}

func newEndpointWorld(t *testing.T, withKeys ...string) *endpointWorld {
	t.Helper()
	op, _ := nkeys.CreateOperator()
	acct, _ := nkeys.CreateAccount()
	w := &endpointWorld{apub: pubOf(acct), tool: pubOf(newGroupKey()), plain: pubOf(newGroupKey()), otherEPTplRole: "bar.d.y"}
	w.keys = storeKeys{op: op,
		groups: map[string]nkeys.KeyPair{"foo.c": newGroupKey()},
		eps:    map[string]nkeys.KeyPair{"bar.d.y": newGroupKey()},
	}
	for _, e := range withKeys {
		w.keys.eps[e] = newGroupKey()
	}
	w.otherEP = pubOf(w.keys.eps["bar.d.y"])
	w.oldGroup = pubOf(w.keys.groups["foo.c"])
	ac := jwt.NewAccountClaims(w.apub)
	add := func(pub, role, allow string) {
		sc := jwt.NewUserScope()
		sc.Key, sc.Role = pub, role
		sc.Template.Pub.Allow.Add(allow)
		ac.SigningKeys.AddScopedSigner(sc)
	}
	add(w.oldGroup, "foo.c", "old.group")
	add(w.otherEP, "bar.d.y", "keep.endpoint")
	add(w.tool, "tool", "keep.tool")
	ac.SigningKeys.Add(w.plain)
	var err error
	if w.tok, err = ac.Encode(op); err != nil {
		t.Fatal(err)
	}
	c, err := listset.CompileEndpoints(listset.ListSet{
		Owner: "foo",
		Switches: []listset.SwitchEntry{{Group: "foo.c", Verb: listset.Mail, Switch: listset.Closed}, {Group: "foo.c", Verb: listset.Prompt, Switch: listset.Closed},
			{Group: "foo.c", Verb: listset.Status, Switch: listset.Closed}, {Group: "foo.c", Verb: listset.Heartbeat, Switch: listset.Closed}},
		Senders: []listset.SenderLists{{Sender: "foo.c.x"}, {Sender: "foo.c.z"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	w.c = c
	trust, err := apply.NewTrust(pubOf(op), "")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().Add(5 * time.Second)
	w.newIssuer = func(limits []listset.ServerLimits) *Issuer {
		return &Issuer{Ctx: context.Background(), Keys: w.keys, Resolver: oneJWT{w.tok}, Account: w.apub, Trust: trust, Servers: 1, Owner: "foo",
			Now: func() time.Time { return now }, Limits: limits}
	}
	return w
}

func TestSignEndpointsReplacesThisOwnersKeysAndCarriesTheRest(t *testing.T) {
	w := newEndpointWorld(t, "foo.c.x", "foo.c.z")
	iss := w.newIssuer(nil)
	tok, err := iss.SignEndpoints(listset.Record{}, w.c)
	if err != nil {
		t.Fatal(err)
	}
	got, err := jwt.DecodeAccountClaims(tok)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := got.SigningKeys.GetScope(w.oldGroup); ok {
		t.Error("this owner's old group key is still a signer")
	}
	if sc := scopeOf(t, got, w.otherEP); sc.Role != "bar.d.y" || !slices.Contains([]string(sc.Template.Pub.Allow), "keep.endpoint") {
		t.Errorf("another owner's endpoint key changed: %+v", sc)
	}
	if sc := scopeOf(t, got, w.tool); sc.Role != "tool" || !slices.Contains([]string(sc.Template.Pub.Allow), "keep.tool") {
		t.Errorf("another tool's key changed: %+v", sc)
	}
	if sc, _ := got.SigningKeys.GetScope(w.plain); sc != nil || !got.SigningKeys.Contains(w.plain) {
		t.Error("the plain key was not carried unchanged")
	}
	for _, ep := range w.c.Endpoints {
		sc := scopeOf(t, got, pubOf(w.keys.eps[ep.Sender]))
		if sc.Role != ep.Sender {
			t.Errorf("%s: role %q", ep.Sender, sc.Role)
		}
		if !reflect.DeepEqual(sc.Template.Permissions, ep.Permissions) {
			t.Errorf("%s: template differs", ep.Sender)
		}
	}
	if n := len(got.SigningKeys); n != 5 {
		t.Errorf("signing keys: %d, want 5", n)
	}
	o, err := iss.KeysOf(tok)
	if err != nil {
		t.Fatal(err)
	}
	if o.Kept["bar.d.y"] != w.otherEP {
		t.Errorf("KeysOf kept: %v", o.Kept)
	}
	if _, ok := o.Foreign[w.tool]; !ok || !slices.Contains(o.Plain, w.plain) {
		t.Errorf("KeysOf foreign %v plain %v", o.Foreign, o.Plain)
	}
}

func TestSignEndpointsWithoutAKeyFileFails(t *testing.T) {
	w := newEndpointWorld(t, "foo.c.x") // no key for foo.c.z
	iss := w.newIssuer(nil)
	_, err := iss.SignEndpoints(listset.Record{}, w.c)
	if !errors.Is(err, ctlkeys.ErrNoEndpointKey) {
		t.Fatalf("got %v", err)
	}
	if len(iss.built) != 0 || len(iss.others) != 0 {
		t.Error("something was recorded")
	}
}

func TestSignEndpointsRefusesAnOversizedJWTAndRecordsNothing(t *testing.T) {
	w := newEndpointWorld(t, "foo.c.x", "foo.c.z")
	iss := w.newIssuer([]listset.ServerLimits{{Server: "s1", MaxAccountJWT: 100}})
	_, err := iss.SignEndpoints(listset.Record{}, w.c)
	if err == nil || !strings.Contains(err.Error(), "s1") {
		t.Fatalf("got %v", err)
	}
	if len(iss.built) != 0 || len(iss.others) != 0 {
		t.Error("something was recorded")
	}
}

func TestSignRefusesAnOversizedJWT(t *testing.T) {
	w := newEndpointWorld(t)
	c, err := listset.Compile(listset.ListSet{
		Owner: "foo",
		Switches: []listset.SwitchEntry{{Group: "foo.c", Verb: listset.Mail, Switch: listset.Closed}, {Group: "foo.c", Verb: listset.Prompt, Switch: listset.Closed},
			{Group: "foo.c", Verb: listset.Status, Switch: listset.Closed}, {Group: "foo.c", Verb: listset.Heartbeat, Switch: listset.Closed}},
		Senders: []listset.SenderLists{{Sender: "foo.c.x"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	iss := w.newIssuer([]listset.ServerLimits{{Server: "s1", MaxAccountJWT: 100}})
	if _, err := iss.Sign(listset.Record{}, c); err == nil || !strings.Contains(err.Error(), "s1") {
		t.Fatalf("got %v", err)
	}
	if len(iss.built) != 0 || len(iss.others) != 0 {
		t.Error("something was recorded")
	}
	if _, err := w.newIssuer(nil).Sign(listset.Record{}, c); err != nil {
		t.Fatalf("default limits: %v", err)
	}
}
