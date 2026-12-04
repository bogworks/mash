package policyapply

import (
	"testing"

	"github.com/nats-io/jwt/v2"
	"github.com/nats-io/nkeys"

	"github.com/bogworks/mash/internal/listset"
)

func epTemplate(allow string) jwt.Permissions {
	var p jwt.Permissions
	p.Pub.Allow.Add(allow)
	return p
}

// epJWT is an account JWT with one scoped key per endpoint (role = sender), signed by the account key.
func epJWT(t *testing.T, k keys, c *listset.CompiledEndpoints, pubs map[string]string, extra ...[2]string) string {
	t.Helper()
	claims := jwt.NewAccountClaims(k.acctPub)
	for _, e := range c.Endpoints {
		sc := jwt.NewUserScope()
		sc.Key, sc.Role = pubs[e.Sender], e.Sender
		sc.Template.Permissions = e.Permissions
		claims.SigningKeys.AddScopedSigner(sc)
	}
	for _, x := range extra { // {pub, role}
		sc := jwt.NewUserScope()
		sc.Key, sc.Role = x[0], x[1]
		claims.SigningKeys.AddScopedSigner(sc)
	}
	tok, err := claims.Encode(k.acct)
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

func newEPKey() string {
	kp, _ := nkeys.CreateAccount()
	pub, _ := kp.PublicKey()
	return pub
}

func TestGenerationOfEndpointCandidate(t *testing.T) {
	k := newKeys(t)
	c := &listset.CompiledEndpoints{Owner: "foo", Endpoints: []listset.EndpointTemplate{
		{Sender: "foo.c.x", Name: "x", Permissions: epTemplate("a.x")},
		{Sender: "foo.c.y", Name: "y", Permissions: epTemplate("a.y")},
	}}
	pubs := map[string]string{"foo.c.x": newEPKey(), "foo.c.y": newEPKey()}
	tok := epJWT(t, k, c, pubs)
	if g, ok := GenerationOf(tok, []Candidate{{Generation: 7, Endpoints: c, Signers: pubs}}); !ok || g != 7 {
		t.Fatalf("got %d %v", g, ok)
	}
	// With Signers nil, roles alone tell it apart.
	if _, ok := GenerationOf(tok, []Candidate{{Generation: 7, Endpoints: c}}); !ok {
		t.Error("not read without Signers")
	}
	// Another template on one endpoint is another generation.
	c2 := &listset.CompiledEndpoints{Owner: "foo", Endpoints: []listset.EndpointTemplate{
		{Sender: "foo.c.x", Name: "x", Permissions: epTemplate("a.x")},
		{Sender: "foo.c.y", Name: "y", Permissions: epTemplate("other")},
	}}
	if _, ok := GenerationOf(tok, []Candidate{{Generation: 8, Endpoints: c2, Signers: pubs}}); ok {
		t.Error("another template was read as the candidate")
	}
	// A candidate with neither form never matches.
	if _, ok := GenerationOf(tok, []Candidate{{Generation: 9}}); ok {
		t.Error("an empty candidate matched")
	}
}

func TestEndpointCandidateKeptKeys(t *testing.T) {
	k := newKeys(t)
	c := &listset.CompiledEndpoints{Owner: "foo", Endpoints: []listset.EndpointTemplate{
		{Sender: "foo.c.x", Name: "x", Permissions: epTemplate("a.x")},
	}}
	pubs := map[string]string{"foo.c.x": newEPKey()}
	kept := newEPKey()
	keptSet := map[string]string{"bar.d.y": kept}
	good := epJWT(t, k, c, pubs, [2]string{kept, "bar.d.y"})
	if _, ok := GenerationOf(good, []Candidate{{Generation: 1, Endpoints: c, Signers: pubs, Kept: keptSet}}); !ok {
		t.Fatal("kept endpoint key present: not read")
	}
	wrong := epJWT(t, k, c, pubs, [2]string{kept, "bar.d.other"})
	if _, ok := GenerationOf(wrong, []Candidate{{Generation: 1, Endpoints: c, Signers: pubs, Kept: keptSet}}); ok {
		t.Error("a kept endpoint key with the wrong role was read")
	}
	// A kept role never stands for an endpoint of this candidate.
	if _, ok := GenerationOf(good, []Candidate{{Generation: 1, Endpoints: c, Signers: pubs, Kept: map[string]string{"foo.c.x": kept}}}); ok {
		t.Error("a kept key for an endpoint of this candidate was read")
	}
}

func TestEndpointCandidateFailsOnThePreviousCandidatesKey(t *testing.T) {
	k := newKeys(t)
	prev := &listset.CompiledEndpoints{Owner: "foo", Endpoints: []listset.EndpointTemplate{
		{Sender: "foo.c.x", Name: "x", Permissions: epTemplate("a.x")},
		{Sender: "foo.c.gone", Name: "gone", Permissions: epTemplate("a.gone")},
	}}
	next := &listset.CompiledEndpoints{Owner: "foo", Endpoints: []listset.EndpointTemplate{
		{Sender: "foo.c.x", Name: "x", Permissions: epTemplate("a.x")},
	}}
	pubs := map[string]string{"foo.c.x": newEPKey(), "foo.c.gone": newEPKey()}
	tok := epJWT(t, k, prev, pubs) // still holds the key of the endpoint that left
	cands := []Candidate{{Generation: 2, Endpoints: next, Signers: pubs}, {Generation: 1, Endpoints: prev, Signers: pubs}}
	g, ok := GenerationOf(tok, cands)
	if !ok || g != 1 {
		t.Fatalf("got %d %v, want the previous generation", g, ok)
	}
	if _, ok := GenerationOf(tok, cands[:1]); ok {
		t.Error("the JWT of the previous candidate was read as this one")
	}
	// Against a group-keyed previous candidate: its group key is a role this candidate lacks, so it reads as the previous.
	groupTok := k.build(t, compile(t, set1()))
	g, ok = GenerationOf(groupTok, []Candidate{{Generation: 2, Endpoints: next, Signers: pubs}, {Generation: 1, Compiled: compile(t, set1()), Signers: k.signers}})
	if !ok || g != 1 {
		t.Errorf("a group-keyed JWT read as %d %v, want the group-keyed candidate", g, ok)
	}
}
