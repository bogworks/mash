package endpoint

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/bogworks/mash/internal/admin"
)

// restrictedPrompter provisions sender "s" whose permissions are admin.Permissions with the owner-wide prompt line
// replaced by the prompt subjects of the allowed recipients only, and returns its client.
func (f *fixture) restrictedPrompter(t *testing.T, allowed ...string) *Endpoint {
	t.Helper()
	p := admin.Permissions(taddr("s"))
	wide := "agents.prompt." + f.e.Owner + ".*.*"
	var pub []string
	for _, s := range p.Pub.Allow {
		if s == wide {
			for _, n := range allowed {
				pub = append(pub, mustSubj(taddr(n)).Prompt)
			}
			continue
		}
		pub = append(pub, s)
	}
	if len(pub) != len(p.Pub.Allow)-1+len(allowed) {
		t.Fatalf("permissions template has no %q line: %v", wide, p.Pub.Allow)
	}
	p.Pub.Allow = pub
	c, u := f.e.MintRaw(t, "s", *p)
	if _, err := f.adm.Provision(context.Background(), taddr("s"), u, f.e.Account, "", admin.Meta{}); err != nil {
		t.Fatal(err)
	}
	f.creds["s"], f.users["s"] = c, u
	return f.client(t, "s")
}

// A prompt the server denies by permissions fails at once with the refusal, not after the reply timeout, and the
// recipient sees nothing; an allowed prompt still gets its reply.
func TestPromptToADeniedRecipientFailsFast(t *testing.T) {
	f := newFixture(t, "ok", "denied")
	s := f.restrictedPrompter(t, "ok") // provisioned before the recipients serve, so they list it
	f.serve(t, "ok", func(ep *Endpoint, p PromptEvent) { _ = ep.Reply(p.RequestID, "pong", true) })
	f.serve(t, "denied", func(*Endpoint, PromptEvent) { t.Error("a refused prompt reached the recipient") })

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var out bytes.Buffer
	if err := s.Prompt(ctx, mustSubj(taddr("ok")).Prompt, "ping", &out); err != nil || out.String() != "pong" {
		t.Fatalf("allowed prompt: %q %v", out.String(), err)
	}

	out.Reset()
	start := time.Now()
	err := s.Prompt(ctx, mustSubj(taddr("denied")).Prompt, "ping", &out)
	took := time.Since(start)
	var re *RefusedError
	if !errors.As(err, &re) || !re.Prompt {
		t.Fatalf("denied prompt: %v (after %v), want a prompt *RefusedError", err, took)
	}
	if want := "refused by policy: you may not prompt " + tdot("denied") + refusedSuffix; err.Error() != want {
		t.Fatalf("text %q, want %q", err.Error(), want)
	}
	if took > 10*time.Second {
		t.Fatalf("refusal took %v, want well under the 60 s reply timeout", took)
	}
	if out.Len() != 0 {
		t.Fatalf("output %q", out.String())
	}
	out.Reset()
	if err := s.Prompt(ctx, mustSubj(taddr("ok")).Prompt, "ping", &out); err != nil || out.String() != "pong" {
		t.Fatalf("allowed prompt after: %q %v", out.String(), err)
	}
	if n := s.refusals.pending(); n != 0 {
		t.Fatalf("%d waiters left registered", n)
	}
}
