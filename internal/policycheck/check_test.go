package policycheck

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/bogworks/mash/internal/listset"
)

// The whole file that section 3b of the contract uses: the rule starts at 5:5, the exception at 9:5.
const goodFile = `{
  "schema": "mash.groups/1",
  "owner": "acme",
  "rules": [
    { "verbs": ["mail", "prompt"], "from": "ops", "to": "dev",
      "note": "ops hands work to dev" }
  ],
  "exceptions": [
    { "from": "acme.ops.alice", "to": "acme.dev.carol", "effect": "deny",
      "note": "carol holds payroll data" }
  ]
}
`

// wrap puts entries into a valid file: rules start at line 5, each on its own line.
func wrap(rules, exceptions string) string {
	return "{\n  \"schema\": \"mash.groups/1\",\n  \"owner\": \"acme\",\n  \"rules\": [\n" + rules + "\n  ],\n  \"exceptions\": [\n" + exceptions + "\n  ]\n}\n"
}

func run(src string) Result { return Check([]byte(src), Options{File: "p.json"}) }

func heads(r Result, severity string) []string {
	var out []string
	for _, d := range r.Diags {
		if d.Severity == severity {
			out = append(out, d.Headline())
		}
	}
	return out
}

func wantHeads(t *testing.T, r Result, severity string, want ...string) {
	t.Helper()
	got := heads(r, severity)
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("%s lines:\n%s\nwant:\n%s", severity, strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func TestPolicyCheckAcceptsMinimalFile(t *testing.T) {
	for _, src := range []string{
		goodFile,
		`{"schema":"mash.groups/1","owner":"acme","rules":[],"exceptions":[]}`,
	} {
		r := run(src)
		if !r.Valid() || len(r.Diags) != 0 || !r.Decoded {
			t.Errorf("%q: %+v", src, r)
		}
		if got := r.Summary(); got != "p.json: valid, 0 errors, 0 warnings; not compared with the servers" {
			t.Errorf("summary %q", got)
		}
	}
}

func TestPolicyCheckRequiresAllFourFields(t *testing.T) {
	for _, name := range []string{"schema", "owner", "rules", "exceptions"} {
		src := `{"schema":"mash.groups/1","owner":"acme","rules":[],"exceptions":[]}`
		src = strings.Replace(src, `"`+name+`":`, `"x-`+name+`":`, 1)
		r := run(src)
		found := false
		for _, d := range r.Diags {
			found = found || d.Text == `missing required field "`+name+`"`
		}
		if r.Valid() || !found {
			t.Errorf("without %s: %v", name, heads(r, Error))
		}
	}
	// The same fields given as null are refused, once.
	r := run(`{"schema":"mash.groups/1","owner":"acme","rules":null,"exceptions":[]}`)
	wantHeads(t, r, Error, `p.json:1:50: error: file: "rules" is null: null is refused; give a value or leave the key out`)
}

func TestPolicyCheckSchemaExactlyGroups1(t *testing.T) {
	for _, schema := range []string{`"mash.groups/2"`, `""`, `"Mash.groups/1"`, `1`} {
		r := run(`{"schema":` + schema + `,"owner":"acme","rules":[],"exceptions":[]}`)
		if r.Valid() || r.Diags[0].Col != 11 {
			t.Errorf("schema %s: %v", schema, heads(r, Error))
		}
	}
	r := run(`{"schema":"mash.groups/2","owner":"acme","rules":[],"exceptions":[]}`)
	wantHeads(t, r, Error, `p.json:1:11: error: file: schema is "mash.groups/2"; it must be exactly "mash.groups/1"`)
}

func TestPolicyCheckStrictJSON(t *testing.T) {
	cases := []struct{ name, src, want string }{
		{"unknown top key", `{"schema":"mash.groups/1","owner":"acme","rules":[],"exceptions":[],"default":"deny"}`, `unknown field "default"`},
		{"repeated key", `{"schema":"mash.groups/1","owner":"acme","owner":"acme","rules":[],"exceptions":[]}`, `key "owner" is repeated`},
		{"key by case", `{"Schema":"mash.groups/1","owner":"acme","rules":[],"exceptions":[]}`, `key "Schema" is not a field: write "schema"`},
		{"null in an entry", wrap(`    { "verbs": ["mail"], "from": "ops", "to": "dev", "note": null }`, ""), `"note" is null: null is refused; give a value or leave the key out`},
		{"unknown rule key", wrap(`    { "verb": ["mail"], "from": "ops", "to": "dev" }`, ""), `unknown field "verb"; use "verbs"`},
		{"generation is refused", `{"schema":"mash.groups/1","owner":"acme","generation":4,"rules":[],"exceptions":[]}`, `unknown field "generation"`},
		{"base_generation is refused", `{"schema":"mash.groups/1","owner":"acme","base_generation":3,"rules":[],"exceptions":[]}`, `unknown field "base_generation"`},
		{"repeated rule key", wrap(`    { "verbs": ["mail"], "from": "ops", "from": "ops", "to": "dev" }`, ""), `key "from" is repeated`},
	}
	for _, c := range cases {
		r := run(c.src)
		found := false
		for _, d := range r.Diags {
			found = found || (d.Severity == Error && d.Text == c.want)
		}
		if r.Valid() || !found {
			t.Errorf("%s: %v", c.name, heads(r, Error))
		}
	}
	// A second JSON value after the object, and a file that is not JSON at all, are one parse error each.
	r := run(goodFile + "{}")
	wantHeads(t, r, Error, "p.json:13:1: error: file: trailing data after the JSON object")
	if r := run(""); r.Valid() || len(r.Diags) != 1 {
		t.Errorf("empty file: %v", heads(r, Error))
	}
	// A rule at 5:5 with a mistyped key: the position is the key's.
	r = run(wrap(`    { "verb": ["mail"], "from": "ops", "to": "dev" }`, ""))
	wantHeads(t, r, Error, `p.json:5:7: error: rule ops -> dev: unknown field "verb"; use "verbs"`)
}

func TestPolicyCheckNameIsOneToken(t *testing.T) {
	for _, owner := range []string{"a b", "a*", "a>", "a.b", ""} {
		r := run(`{"schema":"mash.groups/1","owner":"` + owner + `","rules":[],"exceptions":[]}`)
		if r.Valid() {
			t.Errorf("owner %q accepted", owner)
		}
	}
	for _, from := range []string{"o ps", "o*ps", "o>"} {
		r := run(wrap(`    { "verbs": ["mail"], "from": "`+from+`", "to": "dev" }`, ""))
		if r.Valid() {
			t.Errorf("group %q accepted", from)
		}
	}
	r := run(wrap("", `    { "from": "acme.ops.al ice", "to": "acme.dev.carol", "effect": "deny" }`))
	if r.Valid() {
		t.Errorf("name with a space accepted: %v", heads(r, Error))
	}
}

func TestPolicyCheckRuleFromToGroupOrStar(t *testing.T) {
	r := run(wrap(`    { "verbs": ["mail"], "from": "*", "to": "*" }`, ""))
	if !r.Valid() {
		t.Errorf("star refused: %v", heads(r, Error))
	}
	// A full address is the exception's: the message names the fix and a line to type.
	r = run(wrap(`    { "verbs": ["mail"], "from": "acme.ops.alice", "to": "dev" }`, ""))
	if r.Valid() || len(r.Diags) != 1 || !strings.Contains(r.Diags[0].Text, "use an exception") || r.Diags[0].Hint == "" {
		t.Errorf("full address in a rule: %+v", r.Diags)
	}
	r = run(wrap(`    { "verbs": ["mail"], "from": "acme.ops", "to": "dev" }`, ""))
	wantHeads(t, r, Error, `p.json:5:34: error: rule acme.ops -> dev: "from" takes a group such as "ops"; for one endpoint, use an exception`)
	if got := r.Diags[0].Hint; !strings.HasPrefix(got, `an exception, in "exceptions": {`) {
		t.Errorf("hint %q", got)
	}
	if r := run(wrap(`    { "verbs": ["mail"], "from": "o*", "to": "dev" }`, "")); r.Valid() {
		t.Error("wildcard in a group accepted")
	}
}

func TestPolicyCheckExceptionFromToFullAddress(t *testing.T) {
	for _, pair := range [][2]string{{"ops", "acme.dev.carol"}, {"acme.ops.alice", "dev"}, {"*", "acme.dev.carol"}, {"acme.ops.alice", "acme.dev.*"}} {
		r := run(wrap("", `    { "from": "`+pair[0]+`", "to": "`+pair[1]+`", "effect": "allow" }`))
		if r.Valid() {
			t.Errorf("%v accepted", pair)
		}
	}
}

func TestPolicyCheckVerbsNonEmptyKnownNoRepeat(t *testing.T) {
	cases := []struct{ verbs, want string }{
		{`[]`, "no verbs"},
		{`["mial"]`, `unknown verb "mial"`},
		{`["mail", "mail"]`, `verb "mail" is listed twice; name each verb once`},
		{`"mail"`, `"verbs" must be an array of verbs`},
	}
	for _, c := range cases {
		r := run(wrap(`    { "verbs": `+c.verbs+`, "from": "ops", "to": "dev" }`, ""))
		found := false
		for _, d := range r.Diags {
			found = found || strings.HasPrefix(d.Text, c.want)
		}
		if r.Valid() || !found {
			t.Errorf("verbs %s: %v", c.verbs, heads(r, Error))
		}
	}
	if r := run(wrap(`    { "from": "ops", "to": "dev" }`, "")); r.Valid() {
		t.Error("a rule without verbs accepted")
	}
	r := run(wrap(`    { "verbs": ["mail", "prompt", "status", "heartbeat"], "from": "ops", "to": "dev" }`, ""))
	if !r.Valid() {
		t.Errorf("the four verbs refused: %v", heads(r, Error))
	}
}

func TestPolicyCheckRuleEffectDefaultsAllowAcceptsDeny(t *testing.T) {
	for _, eff := range []string{``, `, "effect": "allow"`, `, "effect": "deny"`} {
		r := run(wrap(`    { "verbs": ["mail"], "from": "ops", "to": "dev"`+eff+` }`, ""))
		if !r.Valid() {
			t.Errorf("effect %q: %v", eff, heads(r, Error))
		}
	}
	r := run(wrap(`    { "verbs": ["mail"], "from": "ops", "to": "dev", "effect": "block" }`, ""))
	if r.Valid() || !strings.Contains(r.Diags[0].Text, `unknown effect "block"`) {
		t.Errorf("effect block: %v", heads(r, Error))
	}
}

func TestPolicyCheckExceptionEffectRequired(t *testing.T) {
	r := run(wrap("", `    { "from": "acme.ops.alice", "to": "acme.dev.carol" }`))
	wantHeads(t, r, Error, `p.json:8:5: error: exception acme.ops.alice -> acme.dev.carol: effect "": use allow or deny (it is required)`)
	r = run(wrap("", `    { "from": "acme.ops.alice", "to": "acme.dev.carol", "effect": "allow" }`))
	if !r.Valid() {
		t.Errorf("allow: %v", heads(r, Error))
	}
}

func TestPolicyCheckExceptionHasNoVerbsKey(t *testing.T) {
	r := run(wrap("", `    { "from": "acme.ops.alice", "to": "acme.dev.carol", "effect": "deny", "verbs": ["mail"] }`))
	wantHeads(t, r, Error, `p.json:8:75: error: exception acme.ops.alice -> acme.dev.carol: unknown field "verbs"; an exception covers mail and prompt only`)
}

func TestPolicyNoteNeverCompiled(t *testing.T) {
	// A change to notes alone changes nothing: the diagnostics of two files that differ only in notes are the same
	// but for the note shown with them.
	a := run(wrap(`    { "verbs": ["mail"], "from": "ops", "to": "dev", "note": "one" }`, `    { "from": "acme.ops.alice", "to": "acme.dev.carol", "effect": "deny", "note": "two" }`))
	b := run(wrap(`    { "verbs": ["mail"], "from": "ops", "to": "dev", "note": "other words" }`, `    { "from": "acme.ops.alice", "to": "acme.dev.carol", "effect": "deny" }`))
	if !a.Valid() || !b.Valid() || len(a.Diags) != len(b.Diags) {
		t.Fatalf("%v / %v", a.Diags, b.Diags)
	}
	// A note is a string, nothing else.
	if r := run(wrap(`    { "verbs": ["mail"], "from": "ops", "to": "dev", "note": 7 }`, "")); r.Valid() {
		t.Error("a note that is a number accepted")
	}
}

func TestPolicyCheckReportsAllErrorsWithPositions(t *testing.T) {
	src := wrap(
		`    { "verb": ["mail"], "from": "ops", "to": "dev" },
    { "verbs": ["mail"], "from": "acme.ops", "to": "dev" },
    { "verbs": [], "from": "ops", "to": "dev" }`,
		`    { "from": "acme.ops.alice", "to": "globex.ops.zoe", "effect": "allow",
      "note": "shared on-call bridge" },
    { "from": "acme.ops.alice", "to": "acme.dev.bob" }`)
	r := run(src)
	wantHeads(t, r, Error,
		`p.json:5:7: error: rule ops -> dev: unknown field "verb"; use "verbs"`,
		`p.json:6:34: error: rule acme.ops -> dev: "from" takes a group such as "ops"; for one endpoint, use an exception`,
		`p.json:7:5: error: rule ops -> dev: no verbs`,
		`p.json:10:5: error: exception acme.ops.alice -> globex.ops.zoe: crosses owners, not in this release; remove it`,
		`p.json:12:5: error: exception acme.ops.alice -> acme.dev.bob: effect "": use allow or deny (it is required)`)
	if got := r.Diags[3].Note; got != "shared on-call bridge" {
		t.Errorf("note %q", got)
	}
	if got := r.Summary(); got != "p.json: invalid, 5 errors, 0 warnings" {
		t.Errorf("summary %q", got)
	}
}

func TestPolicyCheckDecodeFailureOneParseError(t *testing.T) {
	r := run("{\n  \"schema\": \"mash.groups/1\",\n  \"owner\": acme,\n  \"rules\": []\n}\n")
	if len(r.Diags) != 1 || r.Diags[0].Line != 3 || r.Diags[0].Col != 12 || r.Errors != 1 || r.Decoded {
		t.Fatalf("%+v", r.Diags)
	}
	if !strings.HasPrefix(r.Diags[0].Text, "not valid JSON: invalid character 'a'") {
		t.Errorf("text %q", r.Diags[0].Text)
	}
	// Whatever else is wrong with it is not reported: the file does not decode.
	if r := run(`{"schema": 1, `); len(r.Diags) != 1 {
		t.Errorf("%v", heads(r, Error))
	}
	if r := run(`[1]`); r.Valid() || len(r.Diags) != 1 {
		t.Errorf("array: %v", heads(r, Error))
	}
}

func TestPolicyMessagesPrintPositionAndNote(t *testing.T) {
	r := run(wrap("", `    { "from": "acme.ops.alice", "to": "globex.ops.zoe", "effect": "allow",
      "note": "shared on-call bridge" }`))
	got := strings.Join(r.Lines(false), "\n")
	want := "p.json:8:5: error: exception acme.ops.alice -> globex.ops.zoe: crosses owners, not in this release; remove it\n" +
		`  note: "shared on-call bridge"`
	if got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
	// Columns count characters: a line that begins with a two-byte letter still puts the brace where it shows.
	src := wrap("    { \"note\": \"é\", \"verbs\": [\"mail\"], \"from\": \"ops\", \"to\": \"dev\" },\n    { \"verbs\": [], \"from\": \"é\", \"to\": \"dev\" }", "")
	r = run(src)
	if len(r.Diags) == 0 || r.Diags[0].Line != 6 || r.Diags[0].Col != 5 {
		t.Errorf("%+v", r.Diags)
	}
}

func TestPolicyCheckRefusesCrossOwnerEntry(t *testing.T) {
	r := run(wrap(`    { "verbs": ["mail"], "from": "globex.ops", "to": "dev" }`, `    { "from": "acme.ops.alice", "to": "globex.ops.zoe", "effect": "allow" },
    { "from": "globex.ops.zoe", "to": "acme.ops.alice", "effect": "allow" }`))
	wantHeads(t, r, Error,
		`p.json:5:5: error: rule globex.ops -> dev: crosses owners, not in this release; remove it`,
		`p.json:8:5: error: exception acme.ops.alice -> globex.ops.zoe: crosses owners, not in this release; remove it`,
		`p.json:9:5: error: exception globex.ops.zoe -> acme.ops.alice: crosses owners, not in this release; remove it`)
}

func TestPolicyCheckRefusesFileOwnerNotConfiguredOwner(t *testing.T) {
	r := Check([]byte(goodFile), Options{File: "p.json", Owner: "globex"})
	wantHeads(t, r, Error, `p.json:3:12: error: owner: owner "acme" is not the configured owner "globex"; the file is refused`)
	// With no configured owner the comparison is skipped.
	if r := Check([]byte(goodFile), Options{File: "p.json"}); !r.Valid() {
		t.Errorf("%v", heads(r, Error))
	}
	if r := Check([]byte(goodFile), Options{File: "p.json", Owner: "acme"}); !r.Valid() {
		t.Errorf("%v", heads(r, Error))
	}
}

func TestCheckDoesNotWarnUncovered(t *testing.T) {
	// check knows no endpoints, so it cannot say an endpoint is in no rule: no such line, and no line about a group
	// that has no endpoint yet, with or without --detail.
	r := run(goodFile)
	for _, l := range r.Lines(true) {
		if strings.Contains(l, "in no rule") || strings.Contains(l, "no endpoint") {
			t.Errorf("line %q", l)
		}
	}
	if len(r.Diags) != 0 {
		t.Errorf("%v", r.Diags)
	}
}

func TestDuplicateEntryIgnoredWithWarning(t *testing.T) {
	r := run(wrap(`    { "verbs": ["mail"], "from": "ops", "to": "dev" },
    { "verbs": ["mail"], "from": "ops", "to": "dev" }`, `    { "from": "acme.ops.alice", "to": "acme.dev.carol", "effect": "deny" },
    { "from": "acme.ops.alice", "to": "acme.dev.carol", "effect": "deny" }`))
	wantHeads(t, r, Warning,
		`p.json:6:5: warning: rule ops -> dev: mail stated twice; the second is ignored`,
		`p.json:10:5: warning: exception acme.ops.alice -> acme.dev.carol (deny): stated twice; the second is ignored`)
	if !r.Valid() || r.Warnings != 2 {
		t.Errorf("%+v", r)
	}
}

func TestAllowAndDenyExceptionSamePairWarnsDenyWins(t *testing.T) {
	r := run(wrap(`    { "verbs": ["mail"], "from": "dev", "to": "ops" }`, `    { "from": "acme.dev.bob", "to": "acme.ops.alice", "effect": "allow" },
    { "from": "acme.dev.bob", "to": "acme.ops.alice", "effect": "deny" }`))
	wantHeads(t, r, Warning, `p.json:8:5: warning: exception acme.dev.bob -> acme.ops.alice (allow): deny wins: the same pair is also denied, so this allow is dropped`)
	if !r.Valid() {
		t.Errorf("a warning made the file invalid")
	}
}

func TestAllowDefeatedByDenyRuleWarns(t *testing.T) {
	r := run(wrap(`    { "verbs": ["mail", "prompt"], "from": "ops", "to": "dev" },
    { "verbs": ["mail"], "from": "dev", "to": "ops", "effect": "deny" }`, `    { "from": "acme.dev.bob", "to": "acme.ops.alice", "effect": "allow" }`))
	got := heads(r, Warning)
	if len(got) != 1 || !strings.HasPrefix(got[0], `p.json:9:5: warning: exception acme.dev.bob -> acme.ops.alice (allow): an allow that a deny defeats: mail is denied by rule 2`) {
		t.Errorf("%v", got)
	}
	if !r.Valid() || r.Warnings != 1 {
		t.Errorf("%+v", r)
	}
}

func TestInfoOnlyWithDetail(t *testing.T) {
	// An allow of status states the default: an info line, shown with --detail only, never counted.
	r := run(wrap(`    { "verbs": ["status"], "from": "ops", "to": "dev" }`, ""))
	if len(r.Lines(false)) != 0 {
		t.Errorf("without detail: %v", r.Lines(false))
	}
	got := r.Lines(true)
	if len(got) != 1 || !strings.HasPrefix(got[0], "p.json:5:5: info: rule ops -> dev: status is open by default") {
		t.Errorf("with detail: %v", got)
	}
	if r.Warnings != 0 || r.Errors != 0 {
		t.Errorf("%+v", r)
	}
}

func TestNotesWrapUnder80Columns(t *testing.T) {
	long := strings.Repeat("a long reason that goes on ", 8)
	r := run(wrap("", `    { "from": "acme.ops.alice", "to": "globex.ops.zoe", "effect": "allow", "note": "`+long+`" }`))
	lines := r.Lines(false)
	if len(lines) < 3 {
		t.Fatalf("%v", lines)
	}
	for _, l := range lines[1:] {
		if len([]rune(l)) >= 80 {
			t.Errorf("context line of %d columns: %q", len([]rune(l)), l)
		}
	}
	if !strings.HasPrefix(lines[1], `  note: "a long`) || !strings.HasPrefix(lines[2], "        ") {
		t.Errorf("%q", lines[1:])
	}
}

// The generation is carried by apply's --expect-generation, never by the file (REQ-002): the key is refused where it is.
func TestPolicyCheckRefusesGenerationAtTheKey(t *testing.T) {
	r := run("{\n  \"schema\": \"mash.groups/1\",\n  \"owner\": \"acme\",\n  \"generation\": 4,\n  \"rules\": [],\n  \"exceptions\": []\n}\n")
	wantHeads(t, r, Error, `p.json:4:3: error: file: unknown field "generation"`)
}

// The size budget (ADR 0062): a file with more distinct exception senders than an account JWT can hold (about 700 fit under 1 MiB) is not valid.
func TestPolicyCheckRunsSizeBudget(t *testing.T) {
	var sb strings.Builder
	for i := 0; i < 800; i++ {
		if i > 0 {
			sb.WriteString(",\n")
		}
		fmt.Fprintf(&sb, `    { "from": "acme.ops.user%d", "to": "acme.dev.bob", "effect": "allow" }`, i)
	}
	r := run(wrap("", sb.String()))
	if r.Valid() {
		t.Fatalf("a file of 800 senders reported valid")
	}
	found := false
	for _, h := range heads(r, Error) {
		found = found || strings.Contains(h, "over the") && strings.Contains(h, "byte limit")
	}
	if !found {
		t.Errorf("no size error: %v", heads(r, Error))
	}
	if r := run(goodFile); !r.Valid() {
		t.Errorf("the small file: %v", heads(r, Error))
	}
}

func TestLoweredGroupsAndOwnLines(t *testing.T) {
	src := []byte(`{"schema":"mash.groups/1","owner":"acme",
 "rules":[{"verbs":["mail"],"from":"ops","to":"dev"}],
 "exceptions":[{"from":"acme.ops.alice","to":"acme.dev.carol","effect":"deny"}]}`)
	r, low := Lowered(src, Options{File: "p.json"})
	if r2 := Check(src, Options{File: "p.json"}); r2.Errors != r.Errors || len(r2.Diags) != len(r.Diags) {
		t.Fatalf("Check and Lowered disagree: %v %v", r2, r)
	}
	if !r.Valid() || low == nil {
		t.Fatalf("valid file: %+v low=%v", r, low)
	}
	if len(low.Groups) != 1 || low.Groups[0].Group != "ops" || len(low.Groups[0].Lines) != 1 ||
		low.Groups[0].Lines[0] != (Line{"pub", "allow", "agents.mail.acme.dev.*"}) {
		t.Errorf("groups: %+v", low.Groups)
	}
	var alice, dev *EndpointLines
	for i := range low.Endpoints {
		switch low.Endpoints[i].Address {
		case "acme.ops.alice":
			alice = &low.Endpoints[i]
		case "acme.dev.check":
			dev = &low.Endpoints[i]
		}
	}
	if alice == nil || alice.StandIn || len(alice.Own) != 1 || alice.Own[0] != (Line{"pub", "deny", "agents.mail.acme.dev.carol"}) {
		t.Errorf("alice: %+v", alice)
	}
	if dev == nil || !dev.StandIn {
		t.Errorf("dev stand-in: %+v", dev)
	}
	for _, e := range low.Endpoints {
		for _, l := range e.Lines {
			if !strings.HasPrefix(l.Subject, "agents.") || strings.HasPrefix(l.Subject, "agents.policy.") || strings.Contains(l.Subject, "agents.hb."+e.Address) {
				t.Errorf("fixed line leaked: %+v", l)
			}
		}
	}
}

func TestLoweredInvalidFileHasNoLowering(t *testing.T) {
	r, low := Lowered([]byte(`{"schema":"mash.groups/1","owner":"acme","rules":[{"verb":["mail"]}],"exceptions":[]}`), Options{File: "p.json"})
	if r.Valid() || low != nil {
		t.Errorf("valid=%v low=%v", r.Valid(), low)
	}
}

func TestPolicyCheckCompileErrorAfterCleanLoweringIsReported(t *testing.T) {
	if r := run(goodFile); !r.Valid() {
		t.Fatalf("the file should be valid before compile fails: %v", heads(r, Error))
	}
	orig := compile
	t.Cleanup(func() { compile = orig })
	compile = func(listset.ListSet) (*listset.Compiled, error) { return nil, errors.New("cannot compile") }
	r := run(goodFile)
	if r.Valid() {
		t.Fatalf("a Compile error was dropped and the file reported valid")
	}
	if len(r.Diags) != 1 || r.Diags[0].Severity != Error || r.Diags[0].Entry != "file" || r.Diags[0].Text != "cannot compile" {
		t.Errorf("diagnostics: %v", r.Diags)
	}
}

// A file-level error hides only the engine's problems about the same field (#2278): REQ-012 asks for every independent
// error in one run.
func TestPolicyCheckEntryErrorHidesOnlyItsOwnField(t *testing.T) {
	for _, key := range []string{"verb", "vebs"} {
		r := run(wrap(`    { "`+key+`": ["mail"], "from": "ops", "to": "dev", "effect": "block" }`, ""))
		wantHeads(t, r, Error,
			`p.json:5:5: error: rule ops -> dev: unknown effect "block": use allow or deny`,
			`p.json:5:7: error: rule ops -> dev: unknown field "`+key+`"; use "verbs"`)
		// The typo alone is one error: the engine's "no verbs" is the same mistake.
		r = run(wrap(`    { "`+key+`": ["mail"], "from": "ops", "to": "dev" }`, ""))
		wantHeads(t, r, Error, `p.json:5:7: error: rule ops -> dev: unknown field "`+key+`"; use "verbs"`)
	}
	// A misspelt effect key hides the engine's effect problem only; a bad to is still its own error.
	r := run(wrap("", `    { "from": "acme.ops.alice", "to": "nobody", "efect": "allow" }`))
	wantHeads(t, r, Error,
		`p.json:8:5: error: exception acme.ops.alice -> nobody: to: address "nobody" has 1 dot-separated parts: want exactly three (owner.group.name)`,
		`p.json:8:49: error: exception acme.ops.alice -> nobody: unknown field "efect"; use "effect"`)
	// A non-object entry is one error.
	r = run(wrap(`    "ops"`, ""))
	if n := len(heads(r, Error)); n != 1 {
		t.Errorf("non-object rule: %v", heads(r, Error))
	}
}

// Each independent error of an entry is reported exactly once, whichever other error the entry also has (#2353 review).
func TestPolicyCheckEntryErrorsReportedOnceEach(t *testing.T) {
	rule := func(s string) string { return wrap("    "+s, "") }
	exc := func(s string) string { return wrap("", "    "+s) }
	for _, tc := range []struct {
		name, src string
		want      []string // each must appear in exactly one error line
		total     int
	}{
		{"exact verbs bad, vebs typo", rule(`{ "verbs": ["bogus"], "vebs": ["mail"], "from": "ops", "to": "dev" }`),
			[]string{`unknown verb "bogus"`, `unknown field "vebs"`}, 2},
		{"exact effect bad, efect typo", exc(`{ "from": "acme.ops.alice", "to": "acme.dev.bob", "effect": "block", "efect": "allow" }`),
			[]string{`effect "block"`, `unknown field "efect"`}, 2},
		{"exception frm typo, bad from", exc(`{ "frm": "acme.ops.alice", "from": "ops", "to": "acme.dev.bob", "effect": "allow" }`),
			[]string{`from: `, `unknown field "frm"`}, 2},
		{"swapped letters", exc(`{ "form": "acme.ops.alice", "to": "acme.dev.bob", "effect": "allow" }`),
			[]string{`unknown field "form"; use "from"`}, 1},
		{"cross-owner to, bad from", exc(`{ "from": "acme.ops", "to": "other.dev.bob", "effect": "allow" }`),
			[]string{`crosses owners`, `from: `}, 2},
		{"cross-owner from, bad to", exc(`{ "from": "other.ops.alice", "to": "bob", "effect": "allow" }`),
			[]string{`crosses owners`, `to: `}, 2},
		{"cross-owner and malformed to", exc(`{ "from": "acme.ops.alice", "to": "other..bob", "effect": "allow" }`),
			[]string{`crosses owners`, `to: `}, 2},
		{"cross-owner and bad name to", exc(`{ "from": "acme.ops.alice", "to": "other.bad_name.bob", "effect": "allow" }`),
			[]string{`crosses owners`, `to: `}, 2},
		{"cross-owner and wildcard to", exc(`{ "from": "acme.ops.alice", "to": "other.de*.bob", "effect": "allow" }`),
			[]string{`crosses owners`, `wildcards are refused`}, 2},
		{"verb listed twice, unknown", rule(`{ "verbs": ["bogus", "bogus"], "from": "ops", "to": "dev" }`),
			[]string{`unknown verb "bogus"`, `listed twice`}, 2},
		{"cross-owner rule side, bad effect", rule(`{ "verbs": ["mail"], "from": "other.ops", "to": "dev", "effect": "block" }`),
			[]string{`crosses owners`, `unknown effect "block"`}, 2},
		{"null verbs, bad to", rule(`{ "verbs": null, "from": "ops", "to": "dev", "effect": "block" }`),
			[]string{`"verbs"`, `unknown effect "block"`}, 2},
	} {
		got := heads(run(tc.src), Error)
		t.Run(tc.name, func(t *testing.T) {
			for _, w := range tc.want {
				n := 0
				for _, g := range got {
					if strings.Contains(g, w) {
						n++
					}
				}
				if n != 1 {
					t.Errorf("%q appears %d times in:\n%s", w, n, strings.Join(got, "\n"))
				}
			}
			if tc.total != 0 && len(got) != tc.total {
				t.Errorf("want %d errors, got:\n%s", tc.total, strings.Join(got, "\n"))
			}
		})
	}
}

func TestEntryPositions(t *testing.T) {
	rules, excs, ok := EntryPositions([]byte(goodFile))
	if !ok || len(rules) != 1 || len(excs) != 1 {
		t.Fatalf("ok %v, rules %v, exceptions %v", ok, rules, excs)
	}
	if want := (EntryPos{Line: 5, Col: 5, Note: "ops hands work to dev"}); rules[0] != want {
		t.Errorf("rule: %+v, want %+v", rules[0], want)
	}
	if want := (EntryPos{Line: 9, Col: 5, Note: "carol holds payroll data"}); excs[0] != want {
		t.Errorf("exception: %+v, want %+v", excs[0], want)
	}

	// several entries, a note on one only, in file order
	src := wrap(`    {"verbs":["mail"],"from":"ops","to":"dev"},
      {"verbs":["mail"],"from":"dev","to":"ops","effect":"deny","note":"no mail back"}`,
		`    {"from":"acme.ops.alice","to":"acme.dev.carol","effect":"allow"}`)
	rules, excs, ok = EntryPositions([]byte(src))
	if !ok || len(rules) != 2 || len(excs) != 1 {
		t.Fatalf("ok %v, rules %v, exceptions %v", ok, rules, excs)
	}
	if rules[0] != (EntryPos{Line: 5, Col: 5}) || rules[1] != (EntryPos{Line: 6, Col: 7, Note: "no mail back"}) || excs[0] != (EntryPos{Line: 9, Col: 5}) {
		t.Errorf("rules %+v, exceptions %+v", rules, excs)
	}

	// the positions in a checked file are the ones Check reports
	_, low := Lowered([]byte(goodFile), Options{})
	if low == nil || len(low.Rules) != 1 || low.Rules[0].Line != 5 || len(low.Exceptions) != 1 || low.Exceptions[0].Line != 9 {
		t.Errorf("lowering: %+v", low)
	}

	// a file that does not parse has no positions
	if r, e, ok := EntryPositions([]byte(`{"rules": [`)); ok || r != nil || e != nil {
		t.Errorf("broken file: %v %v %v", r, e, ok)
	}
}
