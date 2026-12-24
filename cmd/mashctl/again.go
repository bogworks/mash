package main

import (
	"strings"

	"github.com/bogworks/mash/internal/cliframe"
	"github.com/bogworks/mash/internal/config"
	"github.com/bogworks/mash/internal/echo"
	"github.com/bogworks/mash/internal/natsauth"
)

// runAgain is the command the person ran, as units that are not split over lines: words are the command and its own
// arguments, and the global flags the person gave follow. A value that must not be shown is a placeholder.
func runAgain(g cliframe.Global, jsonOut bool, words ...string) []string {
	add := func(flag, value, placeholder string) {
		words = append(words, flagWord(flag, value, placeholder))
	}
	if g.Set["--config-dir"] {
		add("--config-dir", g.ConfigDir, "PATH")
	}
	servers := g.Servers
	// A password with a comma is split into entries, some without "@": nothing in such a list is safe to show.
	if natsauth.MalformedUserinfo(strings.Join(servers, ",")) {
		servers = []string{""}
	}
	for _, s := range servers {
		if strings.Contains(s, "@") { // a user, and maybe a password, before the host
			s = ""
		}
		add("--server", s, "URL")
	}
	if g.Set["--creds"] {
		add("--creds", g.Creds, "PATH")
	}
	if g.Set["--ca"] {
		add("--ca", g.CA, "PATH")
	}
	if g.Set["--endpoint"] {
		add("--endpoint", g.Endpoint, "ADDRESS")
	}
	if g.Detail {
		words = append(words, cliframe.DetailFlag)
	}
	if jsonOut {
		words = append(words, "--json")
	}
	if g.Set["--no-color"] {
		words = append(words, "--no-color")
	}
	return words
}

// cmd is the command words followed by the global flags the person gave, as one line: the form of a hint that names
// another command, which without them may act on another setup. --json is left out: it is the form of this run's output.
func (in *epInput) cmd(words ...string) string {
	return strings.Join(runAgain(in.global, false, words...), " ")
}

// flagWord is flag and its value as one unit of the command. A value that begins with a dash is joined with "=": the
// parser takes it in no other form.
func flagWord(flag, value, placeholder string) string {
	sep := " "
	if strings.HasPrefix(value, "-") {
		sep = "="
	}
	return flag + sep + againWord(value, placeholder)
}

// againWord is value as one word of a shell command, or placeholder when it is empty or must not be shown.
func againWord(value, placeholder string) string {
	v := config.Escape(value)                       // not cut: the command is run again as printed
	if v == "" || v != value || echo.Path(v) != v { // an escaped value names something else
		return placeholder
	}
	return shellQuote(v)
}
