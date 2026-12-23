package main

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/bogworks/mash/internal/admin"
)

func strp(s string) *string { return &s }

// provision creates the directory record of name for user u through the admin API the endpoint verbs use.
func (w *world) provision(t *testing.T, name, u, note string, meta admin.Meta) error {
	t.Helper()
	adm, err := admin.New(w.e.Conn(t, w.e.AdminCreds), w.e.Owner, w.e.AccountKey())
	if err != nil {
		t.Fatal(err)
	}
	_, err = adm.Provision(context.Background(), tAddr(name), u, w.e.Account, note, meta)
	return err
}

// setMeta changes the metadata of name's directory record through the admin call `mashctl endpoint set` and `unset` use.
func (w *world) setMeta(t *testing.T, name string, u admin.MetaUpdate) error {
	t.Helper()
	adm, err := admin.New(w.e.Conn(t, w.e.AdminCreds), w.e.Owner, w.e.AccountKey())
	if err != nil {
		t.Fatal(err)
	}
	_, err = adm.SetMeta(context.Background(), tAddr(name), u)
	return err
}

func TestWhoShowsProvisionedMeta(t *testing.T) {
	w := newWorld(t, "a")
	_, u := w.e.Mint(t, tAddr("c"))
	if err := w.provision(t, "c", u, "the note", admin.Meta{Role: "reviewer", Host: "laptop", Labels: map[string]string{"tier": "1", "team": "acme"}}); err != nil {
		t.Fatalf("provision: %v", err)
	}
	// Default who: address and state only.
	out, _ := w.cli(t, "a", "who")
	if !whoShows(out, tTo("c"), "offline") || strings.Contains(out, "reviewer") || strings.Contains(out, "the note") {
		t.Fatalf("default who: %q", out)
	}
	out, _ = w.cli(t, "a", "who", "--wide")
	for col, want := range map[string]string{"ROLE": "reviewer", "HOST": "laptop", "DESCRIPTION": "-"} {
		if got := whoCell(t, out, tTo("c"), col); got != want {
			t.Fatalf("who --wide %s of c = %q, want %q: %q", col, got, want, out)
		}
	}
	if got := whoCell(t, out, tTo("a"), "ROLE"); got != "-" {
		t.Fatalf("who --wide without metadata: %q", out)
	}

	// Only the given fields change; an empty value clears.
	role, host := "builder", ""
	w.setMeta(t, "c", admin.MetaUpdate{Role: &role, Host: &host, Labels: map[string]string{"tier": "", "env": "prod"}})
	out, _ = w.cli(t, "a", "who", "--wide")
	if r, h := whoCell(t, out, tTo("c"), "ROLE"), whoCell(t, out, tTo("c"), "HOST"); r != "builder" || h != "-" {
		t.Fatalf("after set meta: role %q host %q: %q", r, h, out)
	}
}

func TestWhoWideAndMCPWhoShowMeta(t *testing.T) {
	w := newWorld(t, "a", "b")
	if err := w.setMeta(t, "a", admin.MetaUpdate{Role: strp("chief"), Labels: map[string]string{"team": "h1"}, Host: strp("elsewhere-box")}); err != nil {
		t.Fatalf("set meta: %v", err)
	}
	s := startServe(t, w.env["a"])
	s.initialize(t)
	s.tools(t)
	eventually(t, 5*time.Second, "a online", func() bool { out, _ := w.cli(t, "b", "who"); return whoShows(out, tTo("a"), "online") })

	out, _ := w.cli(t, "b", "who", "--wide")
	if !whoShows(out, tTo("a"), "online") || whoCell(t, out, tTo("a"), "ROLE") != "chief" || whoCell(t, out, tTo("a"), "HOST") != "elsewhere-box" || strings.Contains(out, "team") {
		t.Fatalf("who --wide: %q", out)
	}
	// The MCP tool shows the same table.
	txt := resultText(s.call(t, 20, "who", `{"wide":true}`))
	if got := whoCell(t, txt, tTo("a"), "ROLE"); got != "chief" {
		t.Errorf("mcp who a: %q", txt)
	}
	if !whoShows(txt, tTo("b"), "offline") {
		t.Errorf("mcp who b: %q", txt)
	}
}
