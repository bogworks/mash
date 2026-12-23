package main

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

// Every usage error of mashctl has one shape (ADR 0242): `error: <what>`, then `hint: mashctl <verb> --help` for the
// verb the person was in, exit 2, nothing attempted; with --json the object carries the same two things. These tests
// run every verb, in text and in JSON, and fail on the old text: no hint after an unknown flag, the `mashctl:` prefix
// on a flag without its value, `unknown argument` that does not name it, a bare usage block.

// usageVerb is one verb of mashctl: the words that name it, and the arguments that get it past the argument count.
type usageVerb struct {
	words []string
	pos   []string
}

func (v usageVerb) help() string { return "mashctl " + strings.Join(v.words, " ") + " --help" }

var usageVerbs = []usageVerb{
	{[]string{"status"}, nil},
	{[]string{"doctor"}, nil},
	{[]string{"version"}, nil},
	{[]string{"init"}, nil},
	{[]string{"limits", "show"}, nil},
	{[]string{"limits", "apply"}, nil},
	{[]string{"endpoint", "list"}, nil},
	{[]string{"endpoint", "show"}, []string{"acme.demo.bob"}},
	{[]string{"endpoint", "create"}, []string{"acme.demo.bob"}},
	{[]string{"endpoint", "reissue"}, []string{"acme.demo.bob"}},
	{[]string{"endpoint", "renew"}, []string{"acme.demo.bob"}},
	{[]string{"endpoint", "delete"}, []string{"acme.demo.bob"}},
	{[]string{"endpoint", "set"}, []string{"acme.demo.bob", "role=x"}},
	{[]string{"endpoint", "unset"}, []string{"acme.demo.bob", "role"}},
	{[]string{"endpoint", "suspend"}, []string{"acme.demo.bob"}},
	{[]string{"endpoint", "resume"}, []string{"acme.demo.bob"}},
	{[]string{"endpoint", "inbox"}, []string{"acme.demo.bob"}},
	{[]string{"endpoint", "permissions"}, []string{"acme.demo.bob"}},
}

func (v usageVerb) args(extra ...string) []string {
	return append(append(append([]string{}, v.words...), v.pos...), extra...)
}

// folded keeps the line breaks of stderr: the tests of every other command read the words, these read the lines.
func folded(t *testing.T) {
	t.Helper()
	rawStderr = true
	t.Cleanup(func() { rawStderr = false })
}

// wantUsageError checks a usage error exactly: text on stderr with nothing on stdout, or the JSON object on stdout
// with nothing on stderr; exit 2; no line passes 80 columns.
func wantUsageError(t *testing.T, args []string, msg, hint string) {
	t.Helper()
	folded(t)
	r := confRun(t, args...)
	if r.code != 2 {
		t.Errorf("%v: exit %d, want 2", args, r.code)
	}
	if r.out != "" || r.errs != "error: "+msg+"\nhint: "+hint+"\n" {
		t.Errorf("%v:\n stdout %q\n stderr %q\nwant stderr %q", args, r.out, r.errs, "error: "+msg+"\nhint: "+hint+"\n")
	}
	for _, l := range strings.Split(r.errs, "\n") {
		if n := len([]rune(l)); n > 80 && !strings.HasPrefix(l, "hint: ") {
			t.Errorf("%v: %d columns: %q", args, n, l)
		}
	}
	// the same with --json, written first so that it is not taken as the value of a flag left without one
	j := confRun(t, append([]string{"--json"}, args...)...)
	var obj map[string]string
	if err := json.Unmarshal([]byte(j.out), &obj); err != nil {
		t.Errorf("%v --json: stdout %q is not a JSON object", args, j.out)
		return
	}
	if j.code != 2 || j.errs != "" || len(obj) != 2 || obj["error"] != strings.ReplaceAll(strings.ReplaceAll(msg, "\n  ", " "), "\n", " ") || obj["hint"] != hint {
		t.Errorf("%v --json: exit %d, stdout %q, stderr %q", args, j.code, j.out, j.errs)
	}
}

func TestUsageErrorUnknownFlagEveryVerb(t *testing.T) {
	for _, v := range usageVerbs {
		name := strings.Join(v.words, " ")
		t.Run(name, func(t *testing.T) {
			// after the verb and its arguments, bare and with a value, and before the verb
			wantUsageError(t, v.args("--bogus"), "unknown flag --bogus", v.help())
			wantUsageError(t, v.args("--bogus=secret"), "unknown flag --bogus", v.help())
			wantUsageError(t, append([]string{"--bogus"}, v.args()...), "unknown flag --bogus", v.help())
			wantUsageError(t, append([]string{"--bogus=secret"}, v.args()...), "unknown flag --bogus", v.help())
			wantUsageError(t, append([]string{"--bogus", "value"}, v.args()...), "unknown flag --bogus", v.help())
		})
	}
	// a name of more than 40 characters is not shown (echo.OK)
	long := "--" + strings.Repeat("x", 200)
	wantUsageError(t, []string{"status", long}, "unknown flag", "mashctl status --help")
}

func TestUsageErrorUnknownFlagAtTheTopAndInAGroup(t *testing.T) {
	wantUsageError(t, []string{"--bogus"}, "unknown flag --bogus", "mashctl --help")
	wantUsageError(t, []string{"endpoint", "--bogus"}, "unknown flag --bogus", "mashctl endpoint --help")
	wantUsageError(t, []string{"limits", "--bogus"}, "unknown flag --bogus", "mashctl limits --help")
	wantUsageError(t, []string{"--bogus", "endpoint", "list"}, "unknown flag --bogus", "mashctl endpoint list --help")
}

func TestUsageErrorFlagWithoutItsValue(t *testing.T) {
	for _, v := range usageVerbs {
		name := strings.Join(v.words, " ")
		t.Run(name, func(t *testing.T) {
			for _, f := range []string{"--server", "--creds", "--ca", "--config-dir"} {
				wantUsageError(t, v.args(f), f+" needs a value", v.help())
			}
		})
	}
	// the value looks like a flag: the error says how to write it, and folds under 80 columns
	wantUsageError(t, []string{"status", "--server", "--bogus"}, "--server needs a value; \"--bogus\" looks like a flag (write\n  --server=--bogus to use it as the value)", "mashctl status --help")
	wantUsageError(t, []string{"endpoint", "show", "acme.demo.bob", "--creds", "--x"}, "--creds needs a value; \"--x\" looks like a flag (write --creds=--x to use\n  it as the value)", "mashctl endpoint show --help")
	wantUsageError(t, []string{"--server"}, "--server needs a value", "mashctl --help")
	// --json is not a value: wherever it stands, the missing-value error is answered in JSON
	for _, a := range [][]string{{"--server", "--json"}, {"status", "--server", "--json"}, {"init", "--config", "--json"},
		{"endpoint", "create", "acme.demo.bob", "--out", "--json"}, {"endpoint", "inbox", "acme.demo.bob", "--limit", "--json"}} {
		if r := confRun(t, a...); r.code != 2 || r.errs != "" || !strings.HasPrefix(r.out, "{\"error\":\""+a[len(a)-2]+" needs a value; \\\"--json\\\" looks like a flag") {
			t.Errorf("%v: %d %q %q", a, r.code, r.out, r.errs)
		}
	}
	// a flag of the verb, not a global one
	// (written last, --json would be taken for its value)
	if r := confRun(t, "endpoint", "create", "acme.demo.bob", "--json", "--out"); r.code != 2 || r.errs != "" || r.out != "{\"error\":\"--out needs a value\",\"hint\":\"mashctl endpoint create --help\"}\n" {
		t.Errorf("create --out: %d %q %q", r.code, r.out, r.errs)
	}
	// --json between the group and the verb: the value flag at the end is the one named, in text and in JSON
	for _, a := range [][]string{{"endpoint", "--json", "create", "acme.demo.bob", "--out"}, {"endpoint", "--json", "create", "acme.demo.bob", "--public-key"}, {"endpoint", "--json", "inbox", "acme.demo.bob", "--limit"}} {
		flag := a[len(a)-1]
		if r := confRun(t, a...); r.code != 2 || r.errs != "" || !strings.HasPrefix(r.out, "{\"error\":\""+flag+" needs a value\"") {
			t.Errorf("%v: %d %q %q", a, r.code, r.out, r.errs)
		}
		text := append([]string{a[0]}, a[2:]...)
		if r := confRun(t, text...); r.code != 2 || r.out != "" || !strings.HasPrefix(r.errs, "error: "+flag+" needs a value\n") {
			t.Errorf("%v: %d %q %q", text, r.code, r.out, r.errs)
		}
	}
}

func TestUsageErrorUnknownArgumentIsNamed(t *testing.T) {
	for _, v := range []usageVerb{{[]string{"version"}, nil}, {[]string{"status"}, nil}, {[]string{"doctor"}, nil}, {[]string{"init"}, nil}, {[]string{"limits", "show"}, nil}} {
		wantUsageError(t, v.args("extra"), `unknown argument "extra"`, v.help())
	}
	wantUsageError(t, []string{"version", "ex\x1btra"}, `unknown argument "ex\\x1btra"`, "mashctl version --help")
	wantUsageError(t, []string{"version", strings.Repeat("y", 100)}, "unknown argument", "mashctl version --help")
	// a command that takes arguments keeps its own count error
	wantUsageError(t, []string{"endpoint", "show", "acme.demo.bob", "extra"}, "too many arguments", "mashctl endpoint show --help")
}

func TestUsageErrorUnknownCommand(t *testing.T) {
	wantUsageError(t, []string{"frobnicate"}, `unknown command "frobnicate"`, "mashctl --help")
	wantUsageError(t, []string{"endpoint", "frobnicate"}, `unknown command "frobnicate"`, "mashctl endpoint --help")
	wantUsageError(t, []string{"limits", "frobnicate"}, `unknown command "frobnicate"`, "mashctl limits --help")
	wantUsageError(t, []string{"frob", strings.Repeat("z", 5)}, `unknown command "frob"`, "mashctl --help")
}

// A verb group run with nothing after it is an error, not a usage block; --json answers in JSON.
func TestUsageErrorBareVerbGroup(t *testing.T) {
	for _, g := range []string{"limits", "endpoint"} {
		wantUsageError(t, []string{g}, g+" needs a verb", "mashctl "+g+" --help")
	}
	r := confRun(t)
	if r.code != 2 || r.out != "" || r.errs != "error: mashctl needs a verb\nhint: mashctl --help\n" {
		t.Errorf("bare mashctl: %d %q %q", r.code, r.out, r.errs)
	}
	// --json between the group and its verb is a global option, and is not an unknown flag
	for _, args := range [][]string{{"limits", "--json"}, {"--json", "limits"}, {"endpoint", "--json"}} {
		r := confRun(t, args...)
		if r.code != 2 || r.errs != "" || !strings.Contains(r.out, `"error":"`+args[len(args)-1]+` needs a verb"`) && !strings.Contains(r.out, `"error":"`+args[0]+` needs a verb"`) {
			t.Errorf("%v: %d %q %q", args, r.code, r.out, r.errs)
		}
	}
}

// `help` is accepted in every group, as --help is.
func TestGroupHelpWordIsHelp(t *testing.T) {
	for _, g := range []string{"endpoint", "limits"} {
		h := confRun(t, g, "--help")
		w := confRun(t, g, "help")
		if h.code != 0 || w.code != 0 || w.errs != "" || w.out != h.out || !strings.HasPrefix(w.out, "Usage:") {
			t.Errorf("%s help: %d %q %q, want %q", g, w.code, w.out, w.errs, h.out)
		}
	}
}

func TestUsageErrorAddressGivenAsAFlag(t *testing.T) {
	const addr = "acme.demo.bob"
	for _, v := range usageVerbs {
		if v.words[0] != "endpoint" || len(v.pos) == 0 {
			continue
		}
		verb := v.words[1]
		tail := map[string]string{"set": " KEY=VALUE", "unset": " KEY"}[verb]
		hint := "mashctl endpoint " + verb + " " + addr + tail
		for _, f := range []string{"--address", "--addr", "--name"} {
			t.Run(verb+" "+f, func(t *testing.T) {
				// the address as the next word, inline, and the address given with the other arguments
				wantUsageError(t, []string{"endpoint", verb, f, addr}, "the address is an argument, not a flag", hint)
				wantUsageError(t, []string{"endpoint", verb, f + "=" + addr}, "the address is an argument, not a flag", hint)
				wantUsageError(t, []string{"endpoint", verb, f, "acme.demo.alice"}, "the address is an argument, not a flag", strings.Replace(hint, addr, "acme.demo.alice", 1))
				// not an address: the hint is the help of the verb, never an example address, and the value is not echoed
				wantUsageError(t, []string{"endpoint", verb, f, "sekret"}, "the address is an argument, not a flag", "mashctl endpoint "+verb+" --help")
			})
		}
	}
	// an option that is not an address stays an unknown flag; a command with no address takes no such flag
	wantUsageError(t, []string{"endpoint", "show", "--color", addr}, "unknown flag --color", "mashctl endpoint show --help")
	wantUsageError(t, []string{"status", "--address", addr}, "unknown flag --address", "mashctl status --help")
	wantUsageError(t, []string{"endpoint", "list", "--name", "acme"}, "unknown flag --name", "mashctl endpoint list --help")
	// the global --endpoint is the owner selector, not an address flag: a missing address says so as before
	if r := confRun(t, "--endpoint=acme.demo.me", "endpoint", "delete"); r.code != 2 || !strings.HasPrefix(r.errs, "error: missing the endpoint address (owner.group.name)\nhint: mashctl endpoint delete --help\n") {
		t.Errorf("global --endpoint: %d %q", r.code, r.errs)
	}
	// a malformed address keeps its text in the positional form only; as a flag the address is not read
	wantUsageError(t, []string{"endpoint", "show", "--address=bad..addr"}, "the address is an argument, not a flag", "mashctl endpoint show --help")
	if r := confRun(t, "endpoint", "show", "--endpoint=bad..addr"); r.code != 2 || !strings.HasPrefix(r.errs, "error: missing the endpoint address (owner.group.name)\n") {
		t.Errorf("--endpoint after the verb: %d %q", r.code, r.errs)
	}
	r := confRun(t, "endpoint", "show", "bob")
	if r.code != 2 || !strings.HasPrefix(r.errs, "error: not an endpoint address (the value is not shown): write owner.group.name,\n  for example acme.demo.bob\nhint: mashctl endpoint show --help\n") {
		t.Errorf("malformed address: %d %q", r.code, r.errs)
	}
}

func TestUsageErrorKeyThatSetCannotTake(t *testing.T) {
	wantUsageError(t, []string{"endpoint", "set", "acme.demo.bob", "bogus=1"}, "bogus is not a key you can set", "mashctl endpoint set --help")
	wantUsageError(t, []string{"endpoint", "set", "acme.demo.bob", "role=x", "bogus=1"}, "bogus is not a key you can set", "mashctl endpoint set --help")
	wantUsageError(t, []string{"endpoint", "unset", "acme.demo.bob", "bogus"}, "bogus is not a key you can unset", "mashctl endpoint unset --help")
	wantUsageError(t, []string{"endpoint", "set", "acme.demo.bob", "label.9x=1"}, "label.9x is not a key you can set: a label name is a letter, then up to\n  31 of a-z 0-9 _ . -", "mashctl endpoint set --help")
	// the hint is true: the help lists the keys
	h := confRun(t, "endpoint", "set", "--help")
	for _, k := range []string{"role", "description", "host", "note", "capability", "label."} {
		if !strings.Contains(h.out, k) {
			t.Errorf("endpoint set --help does not list %s:\n%s", k, h.out)
		}
	}
	// a long key is cut, and the line fits 80 columns
	wantUsageError(t, []string{"endpoint", "set", "acme.demo.bob", strings.Repeat("k", 100) + "=1"}, "not a key you can set", "mashctl endpoint set --help")
	// a key that is not shaped like a key name is not shown: it may be a value typed in the wrong place
	wantUsageError(t, []string{"endpoint", "set", "acme.demo.bob", "hun ter2=1"}, "not a key you can set", "mashctl endpoint set --help")
	wantUsageError(t, []string{"endpoint", "set", "acme.demo.bob", "p@ss=1"}, "not a key you can set", "mashctl endpoint set --help")
	wantUsageError(t, []string{"endpoint", "unset", "acme.demo.bob", "p@ss"}, "not a key you can unset", "mashctl endpoint unset --help")
	// a key with a plausible shape is shown, secret or not: keys are not secrets
	wantUsageError(t, []string{"endpoint", "set", "acme.demo.bob", "hunter2=1"}, "hunter2 is not a key you can set", "mashctl endpoint set --help")
}

// The shape, for every case above, in one place: no usage error prints a block of usage, a program prefix, or a line
// over 80 columns.
func TestUsageErrorsHaveNoPrefixAndNoUsageBlock(t *testing.T) {
	for _, args := range [][]string{{}, {"limits"}, {"endpoint"}, {"status", "--server"}, {"--server", "--json", "status"}, {"version", "x"}} {
		r := confRun(t, args...)
		if r.code != 2 || strings.Contains(r.errs, "mashctl:") || strings.Contains(r.errs, "Usage:") || !(strings.HasPrefix(r.errs, "error: ") || r.errs == "" && strings.HasPrefix(r.out, `{"error":"`)) || !strings.Contains(r.errs, "\nhint: mashctl ") && !strings.Contains(r.out, `"hint":"mashctl `) {
			t.Errorf("%v: %s", args, fmt.Sprintf("%d %q %q", r.code, r.out, r.errs))
		}
	}
}

// The hint of an address given as a flag is the person's own command with the address where it belongs: the flags they
// typed are kept (--dry-run above all), the keys of set and unset are kept as KEY=VALUE, no value is echoed, and an
// argument the command does not know is left out. It is never a command that does more than what was typed.
func TestUsageErrorAddressFlagHintKeepsTheOtherArguments(t *testing.T) {
	const msg = "the address is an argument, not a flag"
	wantUsageError(t, []string{"endpoint", "reissue", "--address", "a.b.c", "--dry-run"}, msg, "mashctl endpoint reissue a.b.c --dry-run")
	wantUsageError(t, []string{"endpoint", "create", "--name", "a.b.c", "--dry-run", "--out", "x.creds"}, msg, "mashctl endpoint create a.b.c --dry-run --out VALUE")
	wantUsageError(t, []string{"endpoint", "create", "--name=a.b.c", "--out=x.creds", "--public-key", "k.pub", "--dry-run"}, msg, "mashctl endpoint create a.b.c --out VALUE --public-key VALUE --dry-run")
	wantUsageError(t, []string{"endpoint", "set", "--address", "a.b.c", "host=h1"}, msg, "mashctl endpoint set a.b.c host=VALUE")
	wantUsageError(t, []string{"endpoint", "set", "--address", "a.b.c", "host=h1", "label.team=x", "--dry-run"}, msg, "mashctl endpoint set a.b.c host=VALUE label.team=VALUE --dry-run")
	wantUsageError(t, []string{"endpoint", "set", "--address", "a.b.c", "hunter2=3"}, msg, "mashctl endpoint set a.b.c KEY=VALUE")
	wantUsageError(t, []string{"endpoint", "unset", "--addr=a.b.c", "host", "--dry-run"}, msg, "mashctl endpoint unset a.b.c host --dry-run")
	wantUsageError(t, []string{"endpoint", "delete", "--name", "a.b.c", "--yes", "--dry-run"}, msg, "mashctl endpoint delete a.b.c --yes --dry-run")
	// the flags the person wrote before the address option are kept too, and a flag the command lacks is dropped
	wantUsageError(t, []string{"endpoint", "reissue", "--dry-run", "--address", "a.b.c", "--bogus"}, msg, "mashctl endpoint reissue a.b.c --dry-run")
	// --json is the output, not part of the command: the object carries the same hint
	r := confRun(t, "endpoint", "create", "--name", "a.b.c", "--dry-run", "--json", "--out", "x.creds")
	if want := `{"error":"` + msg + `","hint":"mashctl endpoint create a.b.c --dry-run --out VALUE"}` + "\n"; r.code != 2 || r.out != want || r.errs != "" {
		t.Errorf("create --name --json: %d %q %q, want %q", r.code, r.out, r.errs, want)
	}
}

// A word that is not an argument is named when it is short and does not look like a secret; else the error does not
// repeat it.
func TestUsageErrorUnknownArgumentNeverEchoesASecret(t *testing.T) {
	for _, w := range []string{"SABCDEFGHIJKLMNOPQRSTUVWXYZ234567", "eyJhbGciOiJFZDI1NTE5In0", "nats://alice:pw@host:4222", strings.Repeat("y", 41)} {
		wantUsageError(t, []string{"status", w}, "unknown argument", "mashctl status --help")
		wantUsageError(t, []string{"version", w}, "unknown argument", "mashctl version --help")
		wantUsageError(t, []string{w}, "unknown command", "mashctl --help")
	}
	wantUsageError(t, []string{"status", "SOMETHING"}, `unknown argument "SOMETHING"`, "mashctl status --help")
	wantUsageError(t, []string{"status", strings.Repeat("y", 40)}, `unknown argument "`+strings.Repeat("y", 40)+`"`, "mashctl status --help")
}

// `--` is not supported, and `-` is an argument no command takes, in every place the two can stand.
func TestUsageErrorDoubleDashAndDash(t *testing.T) {
	wantUsageError(t, []string{"--", "status"}, "-- is not supported", "mashctl status --help")
	wantUsageError(t, []string{"status", "--"}, "-- is not supported", "mashctl status --help")
	wantUsageError(t, []string{"endpoint", "list", "--"}, "-- is not supported", "mashctl endpoint list --help")
	wantUsageError(t, []string{"limits", "--"}, "-- is not supported", "mashctl limits --help")
	wantUsageError(t, []string{"-"}, `unknown argument "-"`, "mashctl --help")
	wantUsageError(t, []string{"status", "-"}, `unknown argument "-"`, "mashctl status --help")
	wantUsageError(t, []string{"limits", "-"}, `unknown argument "-"`, "mashctl limits --help")
	wantUsageError(t, []string{"endpoint", "-"}, `unknown argument "-"`, "mashctl endpoint --help")
}

// A flag that takes no value says so when it is given one, and --json=true is answered in JSON.
func TestUsageErrorFlagThatTakesNoValue(t *testing.T) {
	wantUsageError(t, []string{"status", "--detail=x"}, "--detail takes no value", "mashctl status --help")
	wantUsageError(t, []string{"status", "--no-color=1"}, "--no-color takes no value", "mashctl status --help")
	wantUsageError(t, []string{"doctor", "--strict=yes"}, "--strict takes no value", "mashctl doctor --help")
	wantUsageError(t, []string{"endpoint", "delete", "acme.demo.bob", "--yes=no"}, "--yes takes no value", "mashctl endpoint delete --help")
	wantUsageError(t, []string{"endpoint", "create", "acme.demo.bob", "--dry-run=1"}, "--dry-run takes no value", "mashctl endpoint create --help")
	wantUsageError(t, []string{"--detail=x"}, "--detail takes no value", "mashctl --help")
	if r := confRun(t, "status", "--json=true"); r.code != 2 || r.errs != "" || !strings.HasPrefix(r.out, `{"error":"--json takes no value"`) {
		t.Errorf("--json=true: %d %q %q", r.code, r.out, r.errs)
	}
}

// --json=true is refused in JSON wherever it stands: before the verb, between a group and its verb, and after it.
func TestUsageErrorJSONWithValueWherever(t *testing.T) {
	check := func(args []string, hint string) {
		t.Helper()
		r := confRun(t, args...)
		if want := `{"error":"--json takes no value","hint":"` + hint + `"}` + "\n"; r.code != 2 || r.errs != "" || r.out != want {
			t.Errorf("%v: exit %d, stdout %q, stderr %q; want exit 2, stdout %q", args, r.code, r.out, r.errs, want)
		}
	}
	check([]string{"--json=true"}, "mashctl --help")
	check([]string{"--json=true", "policy"}, "mashctl --help")
	for _, v := range usageVerbs {
		check(append([]string{"--json=true"}, v.args()...), v.help())
		check(v.args("--json=true"), v.help())
	}
	for _, g := range []string{"endpoint", "limits"} {
		check([]string{g, "--json=true"}, "mashctl "+g+" --help")
	}
	check([]string{"limits", "--json=true", "show"}, "mashctl limits --help")
	check([]string{"endpoint", "--json=true", "list"}, "mashctl endpoint --help")
	// a refused setting, found before the arguments are read
	bad := map[string]string{"HOME": t.TempDir(), skipVar: "yes"}
	var out, errb strings.Builder
	if code := runEnv([]string{"--json=true", "status"}, func(k string) string { return bad[k] }, &out, &errb); code != 1 || errb.String() != "" || !strings.HasPrefix(out.String(), `{"error":"`+skipVar) {
		t.Errorf("refused setting: exit %d, stdout %q, stderr %q", code, out.String(), errb.String())
	}
}

// -h is help wherever it stands for the commands that take no value.
func TestHelpWherever(t *testing.T) {
	for _, args := range [][]string{{"status", "extra", "-h"}, {"doctor", "extra", "--help"}, {"version", "extra", "-h"}, {"status", "--strict", "--help"}} {
		if r := confRun(t, args...); r.code != 0 || r.errs != "" || !strings.Contains(r.out, "Usage") {
			t.Errorf("%v: %d %q %q", args, r.code, r.out, r.errs)
		}
	}
}

// A negative number given to a flag is a value the flag does not accept, not a missing value; a key without a value
// points at the command that removes it, as a command only.
func TestUsageErrorNegativeNumberAndEmptyKey(t *testing.T) {
	wantUsageError(t, []string{"endpoint", "inbox", "acme.demo.bob", "--limit", "-1"}, "--limit needs a whole number of 1 or more", "mashctl endpoint inbox --help")
	wantUsageError(t, []string{"endpoint", "inbox", "acme.demo.bob", "--after", "-1"}, "--after must be a whole number", "mashctl endpoint inbox --help")
	wantUsageError(t, []string{"endpoint", "set", "acme.demo.bob", "role="}, "role has no value", "mashctl endpoint unset <address> role")
}

// An address option with no valid address never yields a runnable command: the hint is the help of the verb, with no
// example address, and a following flag is never taken for the address.
func TestUsageErrorAddressFlagWithoutAValidAddressHintsAtHelp(t *testing.T) {
	const msg = "the address is an argument, not a flag"
	for _, verb := range []string{"delete", "reissue", "create", "set"} {
		help := "mashctl endpoint " + verb + " --help"
		wantUsageError(t, []string{"endpoint", verb, "--name=invalid", "--yes"}, msg, help)
		wantUsageError(t, []string{"endpoint", verb, "--name", "invalid", "--yes", "--dry-run"}, msg, help)
		wantUsageError(t, []string{"endpoint", verb, "--address"}, msg, help)
		wantUsageError(t, []string{"endpoint", verb, "--address="}, msg, help)
		wantUsageError(t, []string{"endpoint", verb, "--name", "--dry-run"}, msg, help)
		wantUsageError(t, []string{"endpoint", verb, "--addr", "--yes", "--dry-run"}, msg, help)
		r := confRun(t, "endpoint", verb, "--name", "--dry-run", "--json")
		if want := `{"error":"` + msg + `","hint":"` + help + `"}` + "\n"; r.code != 2 || r.out != want || r.errs != "" {
			t.Errorf("%s --name --dry-run --json: %d %q %q, want %q", verb, r.code, r.out, r.errs, want)
		}
		r = confRun(t, "endpoint", verb, "--name=invalid", "--json")
		if want := `{"error":"` + msg + `","hint":"` + help + `"}` + "\n"; r.code != 2 || r.out != want || r.errs != "" {
			t.Errorf("%s --name=invalid --json: %d %q %q, want %q", verb, r.code, r.out, r.errs, want)
		}
	}
	// a valid address after the option still gives the corrected command, with --dry-run kept
	wantUsageError(t, []string{"endpoint", "delete", "--name", "a.b.c", "--dry-run"}, msg, "mashctl endpoint delete a.b.c --dry-run")
}

// A value option followed by a flag takes no value from it: the flag stays in the corrected command (codex High on
// #2492).
func TestUsageErrorAddressFlagKeepsADryRunAfterAValueOption(t *testing.T) {
	const msg = "the address is an argument, not a flag"
	wantUsageError(t, []string{"endpoint", "create", "--name=a.b.c", "--out", "--dry-run"}, msg, "mashctl endpoint create a.b.c --out VALUE --dry-run")
}

// The hint of a usage error found before the verb is known skips the values of global options (codex Low on #2492).
func TestVerbHintSkipsGlobalOptionValues(t *testing.T) {
	if got, want := verbHint([]string{"--server", "status", "endpoint", "show", "--creds"}), "mashctl endpoint show --help"; got != want {
		t.Errorf("verbHint = %q, want %q", got, want)
	}
}
