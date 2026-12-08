package listset

import (
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/nats-io/jwt/v2"
)

func cloneEndpoints(c *Compiled) *Compiled {
	out := &Compiled{Owner: c.Owner}
	for _, e := range c.Endpoints {
		var p jwt.Permissions
		p.Pub.Allow = slices.Clone(e.Permissions.Pub.Allow)
		p.Pub.Deny = slices.Clone(e.Permissions.Pub.Deny)
		p.Sub.Allow = slices.Clone(e.Permissions.Sub.Allow)
		p.Sub.Deny = slices.Clone(e.Permissions.Sub.Deny)
		out.Endpoints = append(out.Endpoints, EndpointTemplate{Sender: e.Sender, Name: e.Name, Permissions: p})
	}
	return out
}

func endpointOf(c *Compiled, sender string) *EndpointTemplate {
	for i := range c.Endpoints {
		if c.Endpoints[i].Sender == sender {
			return &c.Endpoints[i]
		}
	}
	return nil
}

func lowerAcme(t *testing.T, mutate func(*GroupFile)) ListSet {
	t.Helper()
	g := acmeFile()
	if mutate != nil {
		mutate(&g)
	}
	ls, err := Lower(g, acmeEndpoints)
	if err != nil {
		t.Fatalf("Lower: %v", err)
	}
	return ls
}

// endpointVariants are list sets that exercise every line kind: rules, allow and deny exceptions, a deny rule, and the
// rules-free shape A.
func endpointVariants(t *testing.T) map[string]ListSet {
	ownDeny := lowerAcme(t, nil)
	for i := range ownDeny.Switches {
		if ownDeny.Switches[i].Group == "acme.ops" && (ownDeny.Switches[i].Verb == Mail || ownDeny.Switches[i].Verb == Prompt) {
			ownDeny.Switches[i].Switch = Shared
		}
	}
	for i := range ownDeny.Senders {
		if ownDeny.Senders[i].Sender == "acme.ops.alice" {
			ownDeny.Senders[i].Deny = []string{"acme.ops.bob"}
		}
	}
	return map[string]ListSet{
		"acme": lowerAcme(t, nil),
		"allow exception": lowerAcme(t, func(g *GroupFile) {
			*g = decodeAcme(t)
		}),
		"deny of a rule-reached address": lowerAcme(t, func(g *GroupFile) {
			g.Exceptions = []FileException{{From: "acme.ops.alice", To: "acme.dev.carol", Effect: ExceptionDeny}}
		}),
		"allow and deny": lowerAcme(t, func(g *GroupFile) {
			g.Exceptions = []FileException{
				{From: "acme.ops.alice", To: "acme.dev.erin", Effect: ExceptionAllow},
				{From: "acme.ops.alice", To: "acme.dev.carol", Effect: ExceptionDeny},
				{From: "acme.ops.bob", To: "acme.dev.dave", Effect: ExceptionDeny},
			}
		}),
		"deny inside the own group": ownDeny,
		"deny status ops to dev": lowerAcme(t, func(g *GroupFile) {
			g.Rules = append(g.Rules, FileRule{Verbs: []Verb{Status}, From: "ops", To: "dev", Effect: Deny})
		}),
		"deny mail and heartbeat ops to *, prompt dev to dev": lowerAcme(t, func(g *GroupFile) {
			g.Rules = append(g.Rules,
				FileRule{Verbs: []Verb{Mail, Heartbeat}, From: "ops", To: "*", Effect: Deny},
				FileRule{Verbs: []Verb{Prompt}, From: "dev", To: "dev", Effect: Deny})
		}),
		"shape A":      at001(),
		"shape A deny": at003Deny(),
	}
}

func TestEndpointTemplatesHaveNoTemplateFunctions(t *testing.T) {
	for name, ls := range endpointVariants(t) {
		t.Run(name, func(t *testing.T) {
			ce, err := Compile(ls)
			if err != nil {
				t.Fatal(err)
			}
			for _, e := range ce.Endpoints {
				p := e.Permissions
				for _, l := range slices.Concat(p.Pub.Allow, p.Pub.Deny, p.Sub.Allow, p.Sub.Deny) {
					if strings.Contains(l, "{{") || strings.Contains(l, "}}") || strings.Contains(l, "_none") {
						t.Errorf("%s: line %q is templated or a sentinel", e.Sender, l)
					}
				}
			}
		})
	}
}

func TestCheckRefusals(t *testing.T) {
	ls := endpointVariants(t)["allow exception"]
	good, err := Compile(ls)
	if err != nil {
		t.Fatal(err)
	}
	if err := Check(ls, good); err != nil {
		t.Fatalf("good output refused: %v", err)
	}
	const alice = "acme.ops.alice"
	cases := []struct {
		name   string
		mutate func(*Compiled)
		want   string
	}{
		{"extra line outside the lists", func(c *Compiled) {
			e := endpointOf(c, alice)
			e.Permissions.Pub.Allow = append(e.Permissions.Pub.Allow, "agents.mail.acme.*.*")
		}, "agents.mail.acme.*.*"},
		{"missing fixed grant", func(c *Compiled) {
			e := endpointOf(c, alice)
			e.Permissions.Pub.Allow = slices.DeleteFunc(e.Permissions.Pub.Allow, func(l string) bool { return l == "$SRV.>" })
		}, "required publish grant"},
		{"duplicate endpoint", func(c *Compiled) {
			c.Endpoints = append(c.Endpoints, *endpointOf(c, alice))
		}, "appears twice"},
		{"mustache in a subscribe line", func(c *Compiled) {
			e := endpointOf(c, alice)
			e.Permissions.Sub.Allow = append(e.Permissions.Sub.Allow, "agents.prompt.acme.ops.{{x()}}")
		}, "no template functions"},
		{"mustache in a publish line", func(c *Compiled) {
			e := endpointOf(c, alice)
			e.Permissions.Pub.Allow = append(e.Permissions.Pub.Allow, "agents.mail.acme.{{y(z)}}")
		}, "no template functions"},
		{"missing endpoint", func(c *Compiled) { c.Endpoints = c.Endpoints[1:] }, "has no endpoint template"},
		{"not a sender", func(c *Compiled) {
			e := *endpointOf(c, alice)
			e.Sender = "acme.ops.mallory"
			c.Endpoints = append(c.Endpoints, e)
		}, "is not a sender"},
		{"wrong name", func(c *Compiled) { endpointOf(c, alice).Name = "bob" }, "instance part"},
		{"wrong owner", func(c *Compiled) { c.Owner = "other" }, "owner"},
		{"reach not given by the lists", func(c *Compiled) {
			e := endpointOf(c, alice)
			e.Permissions.Pub.Allow = slices.DeleteFunc(e.Permissions.Pub.Allow, func(l string) bool { return l == "agents.mail.acme.dev.*" })
		}, "which its lists"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := cloneEndpoints(good)
			tc.mutate(c)
			err := Check(ls, c)
			var ce *CheckError
			if !errors.As(err, &ce) {
				t.Fatalf("want *CheckError, got %T %v", err, err)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error %q lacks %q", err, tc.want)
			}
		})
	}
	if err := Check(ls, nil); err == nil {
		t.Error("nil accepted")
	}
	bad := cloneListSet(ls)
	bad.Owner = ""
	var ve *ValidationError
	if _, err := Compile(bad); !errors.As(err, &ve) {
		t.Errorf("want *ValidationError, got %T %v", err, err)
	}
}

func TestCompileDeterministicAndPure(t *testing.T) {
	for name, ls := range endpointVariants(t) {
		t.Run(name, func(t *testing.T) {
			before := cloneListSet(ls)
			a, err := Compile(ls)
			if err != nil {
				t.Fatal(err)
			}
			b, err := Compile(ls)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(a, b) {
				t.Error("two compiles differ")
			}
			if !reflect.DeepEqual(before, cloneListSet(ls)) {
				t.Error("Compile modified the list set")
			}
			if !slices.IsSortedFunc(a.Endpoints, func(x, y EndpointTemplate) int { return strings.Compare(x.Sender, y.Sender) }) {
				t.Error("endpoints not sorted by sender")
			}
		})
	}
}

// Two endpoints of one group differ only by the lines that carry the sender's name and by their exceptions.
func TestEndpointsOfOneGroupDifferOnlyByNameAndExceptions(t *testing.T) {
	ls := endpointVariants(t)["allow exception"] // alice has an allow exception, bob none
	ce, err := Compile(ls)
	if err != nil {
		t.Fatal(err)
	}
	alice, bob := endpointOf(ce, "acme.ops.alice"), endpointOf(ce, "acme.ops.bob")
	exception := func(l string) bool {
		return l == "agents.mail.acme.dev.erin" || l == "agents.prompt.acme.dev.erin"
	}
	lists := func(e *EndpointTemplate) [][]string {
		p := e.Permissions
		return [][]string{p.Pub.Allow, p.Pub.Deny, p.Sub.Allow, p.Sub.Deny}
	}
	for i, la := range lists(alice) {
		lb := lists(bob)[i]
		for _, l := range la {
			if !slices.Contains(lb, l) && !strings.Contains(l, "alice") && !exception(l) {
				t.Errorf("list %d: alice's line %q is neither name-bearing nor an exception", i, l)
			}
		}
		for _, l := range lb {
			if !slices.Contains(la, l) && !strings.Contains(l, "bob") {
				t.Errorf("list %d: bob's line %q is not name-bearing", i, l)
			}
		}
	}
	// And the exception really sits on alice only.
	if slices.Contains(bob.Permissions.Pub.Allow, "agents.mail.acme.dev.erin") || !slices.Contains(alice.Permissions.Pub.Allow, "agents.mail.acme.dev.erin") {
		t.Error("exception line not on alice alone")
	}
}

func TestEndpointDenyExceptionLines(t *testing.T) {
	ls := endpointVariants(t)["deny of a rule-reached address"]
	ce, err := Compile(ls)
	if err != nil {
		t.Fatal(err)
	}
	alice := endpointOf(ce, "acme.ops.alice")
	if !slices.Equal(alice.Permissions.Pub.Deny, []string{"agents.mail.acme.dev.carol", "agents.prompt.acme.dev.carol"}) {
		t.Errorf("alice deny lines: %v", alice.Permissions.Pub.Deny)
	}
	if len(alice.Permissions.Sub.Deny) != 0 {
		t.Errorf("a policy deny exception denies a subscription: %v", alice.Permissions.Sub.Deny)
	}
	if bob := endpointOf(ce, "acme.ops.bob"); len(bob.Permissions.Pub.Deny) != 0 || len(bob.Permissions.Sub.Deny) != 0 {
		t.Errorf("bob has deny lines: %+v", bob.Permissions)
	}
}
