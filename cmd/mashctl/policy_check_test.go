//go:build policy

package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

const policyGood = `{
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

// The file of section 3b of the contract: a mistyped key, a cross-owner exception with a note, a full address in a rule.
const policyBad = `{
  "schema": "mash.groups/1",
  "owner": "acme",
  "rules": [
    { "verb": ["mail", "prompt"], "from": "ops", "to": "dev" },
    { "verbs": ["mail"], "from": "ops", "to": "dev" }
  ],
  "exceptions": [
    { "from": "acme.ops.alice", "to": "globex.ops.zoe", "effect": "allow",
      "note": "shared on-call bridge" },
    { "from": "acme.ops.alice", "to": "acme.dev.bob", "effect": "allow" }
  ],
  "x": 1
}
`

// A file that is valid and has warnings: a rule stated twice, an allow a deny rule defeats, an allow and a deny of one pair.
const policyNotes = `{
  "schema": "mash.groups/1",
  "owner": "acme",
  "rules": [
    { "verbs": ["mail"], "from": "ops", "to": "dev" },
    { "verbs": ["mail"], "from": "ops", "to": "dev" },
    { "verbs": ["mail"], "from": "dev", "to": "ops", "effect": "deny" }
  ],
  "exceptions": [
    { "from": "acme.dev.bob", "to": "acme.ops.alice", "effect": "allow" },
    { "from": "acme.dev.carol", "to": "acme.ops.dave", "effect": "allow" },
    { "from": "acme.dev.carol", "to": "acme.ops.dave", "effect": "deny" }
  ]
}
`

type policyEnv struct {
	t   *testing.T
	env map[string]string
	dir string
}

// newPolicyEnv is an environment with the policy switch on and no configuration, and a folder for the files.
func newPolicyEnv(t *testing.T) *policyEnv {
	t.Helper()
	dir := t.TempDir()
	t.Chdir(dir) // the file name given is the name shown
	return &policyEnv{t: t, dir: dir, env: map[string]string{"HOME": t.TempDir(), "MASH_FEATURES": "policy"}}
}

// file writes a policy file and returns its path.
func (p *policyEnv) file(name, body string) string {
	p.t.Helper()
	path := filepath.Join(p.dir, name)
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		p.t.Fatal(err)
	}
	return path
}

func (p *policyEnv) run(args ...string) (out, errb string, code int) {
	p.t.Helper()
	var o, e bytes.Buffer
	code = runEnv(args, func(k string) string { return p.env[k] }, &o, &e)
	return o.String(), e.String(), code
}

func TestCheckNoFileExitsTwoPrintsMinimalFile(t *testing.T) {
	p := newPolicyEnv(t)
	out, errb, code := p.run("policy", "check")
	want := `error: check needs a policy file: mashctl policy check FILE
hint: a minimal file to start from (verbs: mail, prompt, status, heartbeat):
  (replace <owner> with your owner, the first part of an address such as alice.dev.design)
  { "schema": "mash.groups/1", "owner": "<owner>",
    "rules": [ { "verbs": ["mail", "prompt"], "from": "ops", "to": "dev" } ],
    "exceptions": [ { "from": "<owner>.ops.alice", "to": "<owner>.dev.carol",
                      "effect": "deny", "note": "why it exists" } ] }
`
	if code != 2 || out != "" || errb != want {
		t.Errorf("exit %d\nstdout %q\nstderr %q", code, out, errb)
	}
	// The minimal file is itself a file that checks clean.
	_, hint, _ := strings.Cut(want, "alice.dev.design)\n")
	hint = strings.TrimSuffix(hint, "\n")
	// ... once the placeholder is replaced; a copy that was not edited does not pass.
	p.file("unedited.json", hint)
	if _, _, code := p.run("policy", "check", "unedited.json"); code != 1 {
		t.Errorf("the unedited hint file: exit %d, want 1", code)
	}
	hint = strings.ReplaceAll(hint, "<owner>", "acme")
	p.file("minimal.json", hint)
	if out, errb, code := p.run("policy", "check", "minimal.json"); code != 0 || errb != "" || !strings.Contains(out, "valid, 0 errors, 0 warnings") {
		t.Errorf("the hint's file: exit %d %q %q", code, out, errb)
	}
}

func TestCheckSummaryNamesFileNotComparedWithServers(t *testing.T) {
	p := newPolicyEnv(t)
	p.file("policy.json", policyGood)
	out, errb, code := p.run("policy", "check", "policy.json")
	if code != 0 || errb != "" || out != "policy.json: valid, 0 errors, 0 warnings; not compared with the servers\n" {
		t.Errorf("exit %d\nstdout %q\nstderr %q", code, out, errb)
	}
	p.file("notes.json", policyNotes)
	out, _, code = p.run("policy", "check", "notes.json")
	if code != 0 || out != "notes.json: valid, 0 errors, 3 warnings; not compared with the servers\n" {
		t.Errorf("exit %d stdout %q", code, out)
	}
}

func TestPolicyCheck3bExamples(t *testing.T) {
	p := newPolicyEnv(t)
	p.file("bad.json", policyBad)
	out, errb, code := p.run("policy", "check", "bad.json")
	wantLines := []string{
		`bad.json:5:7: error: rule ops -> dev: unknown field "verb"; use "verbs"`,
		`bad.json:9:5: error: acme.ops.alice -> globex.ops.zoe: cross-owner: unsupported`,
		`  remove this exception; rules across owners are not in this release`,
		`  note: "shared on-call bridge"`,
		`bad.json:13:3: error: file: unknown field "x"`,
	}
	if code != 1 || out != "bad.json: invalid, 3 errors, 0 warnings\n" || errb != strings.Join(wantLines, "\n")+"\n" {
		t.Errorf("exit %d\nstdout %q\nstderr %q", code, out, errb)
	}
	p.file("notes.json", policyNotes)
	_, errb, code = p.run("policy", "check", "notes.json")
	wantLines = []string{
		`notes.json:6:5: warning: rule ops -> dev: mail repeated; ignored`,
		`notes.json:10:5: warning: allow acme.dev.bob -> acme.ops.alice: rule 3 denies mail`,
		`notes.json:11:5: warning: allow acme.dev.carol -> acme.ops.dave: deny wins`,
	}
	// The wording of the second line is the engine's; the lines and their positions are the contract's.
	got := strings.Split(strings.TrimSuffix(errb, "\n"), "\n")
	if code != 0 || len(got) != 3 || got[0] != wantLines[0] || got[2] != wantLines[2] || !strings.HasPrefix(got[1], wantLines[1]) {
		t.Errorf("exit %d\n got %q\nwant %q", code, got, wantLines)
	}
}

var headlineRE = regexp.MustCompile(`^[^:\s]+:\d+:\d+: (error|warning|info): [^:]+: .+`)

func TestDiagnosticLineFormatAndOneLineHeadlines(t *testing.T) {
	p := newPolicyEnv(t)
	long := strings.Repeat("a reason that runs on and on ", 10)
	p.file("p.json", strings.Replace(policyBad, `"shared on-call bridge"`, `"`+long+`"`, 1))
	_, errb, code := p.run("policy", "check", "p.json")
	if code != 1 {
		t.Fatalf("exit %d", code)
	}
	headlines := 0
	for _, l := range strings.Split(strings.TrimSuffix(errb, "\n"), "\n") {
		if strings.HasPrefix(l, " ") || strings.HasPrefix(l, "hint: ") {
			continue // context
		}
		headlines++
		if !headlineRE.MatchString(l) {
			t.Errorf("headline %q", l)
		}
	}
	if headlines != 3 {
		t.Errorf("%d headlines in %q", headlines, errb)
	}
	// grep error: finds the whole sentence: a long headline is one line.
	p.file("long.json", strings.Replace(policyBad, `"acme.dev.bob"`, `"acme.dev.`+strings.Repeat("b", 120)+`"`, 1))
	_, errb, _ = p.run("policy", "check", "long.json")
	if !strings.Contains(errb, "acme.ops.alice -> acme.dev."+strings.Repeat("b", 120)) {
		t.Errorf("%q", errb)
	}
}

func TestStdoutStderrSplitAndLinesUnder80Cols(t *testing.T) {
	p := newPolicyEnv(t)
	long := strings.Repeat("a reason that runs on and on ", 10)
	p.file("p.json", strings.Replace(policyBad, `"shared on-call bridge"`, `"`+long+`"`, 1))
	out, errb, _ := p.run("policy", "check", "p.json")
	if strings.Count(out, "\n") != 1 || !strings.HasPrefix(out, "p.json: invalid") {
		t.Errorf("stdout is the summary alone: %q", out)
	}
	if strings.Contains(errb, "invalid,") || strings.Contains(errb, "not compared") {
		t.Errorf("the summary is on stderr: %q", errb)
	}
	for _, l := range strings.Split(errb, "\n") {
		if (strings.HasPrefix(l, "  ") || strings.HasPrefix(l, "hint:")) && len([]rune(l)) >= 80 {
			t.Errorf("context line of %d columns: %q", len([]rune(l)), l)
		}
	}
	if !strings.Contains(errb, "\n        ") {
		t.Errorf("the long note was not wrapped: %q", errb)
	}
	// a hint goes to stderr as a hint: line
	p.file("rule.json", strings.Replace(policyGood, `"from": "ops"`, `"from": "acme.ops"`, 1))
	out, errb, code := p.run("policy", "check", "rule.json")
	if code != 1 || !strings.Contains(errb, "\n  for one endpoint, add an exception") || strings.Contains(errb, "hint") || strings.Contains(out, "hint") {
		t.Errorf("exit %d\nstdout %q\nstderr %q", code, out, errb)
	}
}

func TestEveryCommandJSONAndDetail(t *testing.T) {
	p := newPolicyEnv(t)
	p.file("n.json", policyNotes+"")
	p.file("s.json", strings.Replace(policyGood, `"verbs": ["mail", "prompt"]`, `"verbs": ["status"]`, 1))
	for _, args := range [][]string{
		{"policy", "check", "n.json", "--json"},
		{"--json", "policy", "check", "n.json"},
		{"policy", "--json", "check", "n.json"},
	} {
		out, errb, code := p.run(args...)
		var got struct {
			File        string `json:"file"`
			Valid       bool   `json:"valid"`
			Errors      int    `json:"errors"`
			Warnings    int    `json:"warnings"`
			Compared    bool   `json:"compared_with_servers"`
			Diagnostics []struct {
				Line, Col        int
				Severity, Entry  string
				Text, Note, File string
			} `json:"diagnostics"`
		}
		if err := json.Unmarshal([]byte(out), &got); err != nil || errb != "" || code != 0 {
			t.Fatalf("%v: exit %d %q %q: %v", args, code, out, errb, err)
		}
		if got.File != "n.json" || !got.Valid || got.Warnings != 3 || got.Compared || len(got.Diagnostics) != 3 || got.Diagnostics[0].Line != 6 || got.Diagnostics[0].Col != 5 || got.Diagnostics[0].Severity != "warning" {
			t.Errorf("%v: %+v", args, got)
		}
	}
	// An invalid file: the same object, exit 1, no text on stderr.
	p.file("b.json", policyBad)
	out, errb, code := p.run("policy", "check", "b.json", "--json")
	if code != 1 || errb != "" || !strings.Contains(out, `"valid":false`) && !strings.Contains(out, `"valid": false`) {
		t.Errorf("exit %d %q %q", code, out, errb)
	}
	// Info is for --detail, in text and in JSON.
	out, errb, _ = p.run("policy", "check", "s.json")
	if strings.Contains(errb, "info:") || strings.Contains(out, "owner:") {
		t.Errorf("without detail: %q %q", out, errb)
	}
	out, errb, code = p.run("policy", "check", "s.json", "--detail")
	if code != 0 || !strings.Contains(errb, "s.json:5:5: info: rule ops -> dev: status is open by default") || !strings.HasSuffix(out, "\nowner: acme\nrules: 1\nexceptions: 1\n") {
		t.Errorf("--detail: exit %d %q %q", code, out, errb)
	}
	out, _, _ = p.run("policy", "check", "s.json", "--detail", "--json")
	var d map[string]any
	if err := json.Unmarshal([]byte(out), &d); err != nil || d["owner"] != "acme" || d["rules"] != float64(1) || len(d["diagnostics"].([]any)) != 2 {
		t.Errorf("--detail --json: %q %v", out, err)
	}
	out, _, _ = p.run("policy", "check", "s.json", "--json")
	d = nil
	if err := json.Unmarshal([]byte(out), &d); err != nil || d["owner"] != nil || len(d["diagnostics"].([]any)) != 0 {
		t.Errorf("--json: %q %v", out, err)
	}
}

func TestExitCodes012(t *testing.T) {
	p := newPolicyEnv(t)
	p.file("good.json", policyGood)
	p.file("warn.json", policyNotes)
	p.file("bad.json", policyBad)
	p.file("junk.json", "{ nope")
	cases := []struct {
		args []string
		code int
	}{
		{[]string{"policy", "check", "good.json"}, 0},
		{[]string{"policy", "check", "warn.json"}, 0}, // a warning never changes the exit code
		{[]string{"policy", "check", "bad.json"}, 1},
		{[]string{"policy", "check", "junk.json"}, 1},
		{[]string{"policy", "check", "missing.json"}, 1},
		{[]string{"policy", "check"}, 2},
		{[]string{"policy", "check", "good.json", "bad.json"}, 2},
		{[]string{"policy", "check", "--bogus", "good.json"}, 2},
		{[]string{"policy", "check", "good.json", "--server", "nats://127.0.0.1:1"}, 2},
		{[]string{"policy"}, 2},
		{[]string{"policy", "bogus", "good.json"}, 2},
	}
	for _, c := range cases {
		out, errb, code := p.run(c.args...)
		if code != c.code {
			t.Errorf("%v: exit %d, want %d (%q %q)", c.args, code, c.code, out, errb)
		}
	}
	// A file that does not decode is one parse error with its position.
	_, errb, _ := p.run("policy", "check", "junk.json")
	if !strings.HasPrefix(errb, "junk.json:1:3: error: file: not valid JSON: invalid character 'n'") || strings.Count(errb, "\n") != 1 {
		t.Errorf("%q", errb)
	}
	if _, errb, _ := p.run("policy", "check", "missing.json"); errb != "error: cannot read missing.json: no such file or directory\n" {
		t.Errorf("%q", errb)
	}
}

func TestPolicyCheckRefusesFileOwnerNotConfiguredOwner(t *testing.T) {
	p := newPolicyEnv(t)
	p.file("p.json", policyGood)
	p.env["MASH_ENDPOINT"] = "globex.dev.x"
	out, errb, code := p.run("policy", "check", "p.json")
	if code != 1 || !strings.Contains(errb, `p.json:3:12: error: owner: owner "acme" is not the configured owner "globex"; the file is refused`) || !strings.HasPrefix(out, "p.json: invalid, 1 error, 0 warnings") {
		t.Errorf("exit %d\nstdout %q\nstderr %q", code, out, errb)
	}
	p.env["MASH_ENDPOINT"] = "acme.dev.x"
	if _, errb, code := p.run("policy", "check", "p.json"); code != 0 || errb != "" {
		t.Errorf("the configured owner: exit %d %q", code, errb)
	}
	delete(p.env, "MASH_ENDPOINT") // no configured owner: that check is skipped
	if _, errb, code := p.run("policy", "check", "p.json"); code != 0 || errb != "" {
		t.Errorf("no configured owner: exit %d %q", code, errb)
	}
}

// With the switch off the verb does not exist: no dispatch, no help line, no specification entry, no reference page.
func TestPolicyUnreachableWithoutSwitch(t *testing.T) {
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	p := newPolicyEnv(t)
	p.file("p.json", policyGood)
	unknown, uerr, ucode := p.run("frobnicate", "check", "p.json")
	for _, features := range []string{"", "events", "policyx", " "} {
		p.env["MASH_FEATURES"] = features
		out, errb, code := p.run("policy", "check", "p.json")
		if code != 2 || out != "" || errb != "error: unknown command \"policy\"\nhint: mashctl --help\n" || unknown != "" || ucode != code || strings.ReplaceAll(uerr, "frobnicate", "policy") != errb {
			t.Errorf("MASH_FEATURES=%q: exit %d stdout %q stderr %q (an unknown command gives %d %q)", features, code, out, errb, ucode, uerr)
		}
		for _, args := range [][]string{{"policy"}, {"policy", "check"}, {"policy", "show"}, {"policy", "--help"}} {
			if _, errb, code := p.run(args...); code != 2 || !strings.HasPrefix(errb, "error: unknown command \"policy\"") {
				t.Errorf("%v: exit %d %q", args, code, errb)
			}
		}
	}
	// the JSON face of an unknown command is the same
	p.env["MASH_FEATURES"] = ""
	wo, we, wc := p.run("frobnicate", "check", "p.json", "--json")
	if out, errb, code := p.run("policy", "check", "p.json", "--json"); code != 2 || out != strings.ReplaceAll(wo, "frobnicate", "policy") || errb != strings.ReplaceAll(we, "frobnicate", "policy") || wc != code {
		t.Errorf("--json: exit %d %q %q", code, out, errb)
	}
	// help, the verb list and the specification never name it, switch on or off
	for _, features := range []string{"", "policy"} {
		p.env["MASH_FEATURES"] = features
		if out, _, _ := p.run("--help"); strings.Contains(out, "policy") {
			t.Errorf("MASH_FEATURES=%q: mashctl --help names policy:\n%s", features, out)
		}
	}
	if isVerb("policy") {
		t.Error("policy is a verb of the command tree")
	}
	for _, f := range []string{"spec/mashctl.json", "docs/mashctl.md"} {
		b, err := os.ReadFile(filepath.Join(root, f))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(strings.ToLower(string(b)), "mashctl policy") {
			t.Errorf("%s describes mashctl policy", f)
		}
	}
	refs, _ := filepath.Glob(filepath.Join(root, "docs", "reference", "mashctl*"))
	for _, f := range refs {
		if strings.Contains(filepath.Base(f), "policy") {
			t.Errorf("%s is a reference page for policy", f)
		}
	}
}

// Each source of the switch turns the command on: the variable, and config.json "features".
func TestPolicySwitchSources(t *testing.T) {
	p := newPolicyEnv(t)
	p.file("p.json", policyGood)
	p.env["MASH_FEATURES"] = "events, policy"
	if _, errb, code := p.run("policy", "check", "p.json"); code != 0 || errb != "" {
		t.Errorf("variable: exit %d %q", code, errb)
	}
	p.env["MASH_FEATURES"] = ""
	cfg := t.TempDir()
	if err := os.WriteFile(filepath.Join(cfg, "config.json"), []byte(`{"features": ["policy"]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	p.env["MASH_CONFIG_DIR"] = cfg
	if _, errb, code := p.run("policy", "check", "p.json"); code != 0 || errb != "" {
		t.Errorf("config.json: exit %d %q", code, errb)
	}
	// the variable outranks the file as a whole list (ADR 0214)
	p.env["MASH_FEATURES"] = "events"
	if _, errb, code := p.run("policy", "check", "p.json"); code != 2 || !strings.Contains(errb, "unknown command") {
		t.Errorf("variable without policy: exit %d %q", code, errb)
	}
	if out, _, code := p.run("policy", "--help"); code != 2 || out != "" {
		t.Errorf("help is as unknown too: %d %q", code, out)
	}
	p.env["MASH_FEATURES"] = "policy"
	if out, _, code := p.run("policy", "--help"); code != 0 || !strings.HasPrefix(out, "Usage: mashctl policy check FILE") {
		t.Errorf("help with the switch on: %d %q", code, out)
	}
}

// A configuration that does not load is refused: with no owner known, a file owned by anyone would pass.
func TestCheckRefusesConfigurationThatDoesNotLoad(t *testing.T) {
	p := newPolicyEnv(t)
	cfg := filepath.Join(p.env["HOME"], ".config", "mash")
	if err := os.MkdirAll(cfg, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfg, "config.json"), []byte(`{"owner":"globex","idle_wake":"soon"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	f := p.file("p.json", `{"schema":"mash.groups/1","owner":"acme","rules":[],"exceptions":[]}`)
	out, errb, code := p.run("policy", "check", f)
	if code == 0 || !strings.Contains(errb, "idle_wake") {
		t.Errorf("exit %d, want non-zero naming idle_wake: %q %q", code, out, errb)
	}
}

// The minimal file is for the configured owner, so copying it gives a file that check accepts.
func TestCheckMinimalFileUsesConfiguredOwner(t *testing.T) {
	p := newPolicyEnv(t)
	cfg := filepath.Join(p.env["HOME"], ".config", "mash")
	if err := os.MkdirAll(cfg, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfg, "config.json"), []byte(`{"owner":"globex"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	_, errb, code := p.run("policy", "check")
	if code != 2 || !strings.Contains(errb, `"owner": "globex"`) || !strings.Contains(errb, "globex.ops.alice") || strings.Contains(errb, "acme") {
		t.Errorf("exit %d: %q", code, errb)
	}
}

// The contract's check examples are the program's output: these two files print, line for line, what the contract shows
// for bad.json and notes.json (stderr, then the summary on stdout).
const contractBadFile = `{
  "schema": "mash.groups/1",
  "owner": "acme",
  "rules": [
    { "verb": ["mail", "prompt"], "from": "ops", "to": "dev" },
    { "verbs": ["mail"], "from": "acme.ops", "to": "dev" }
  ],
  "exceptions": [
    { "from": "acme.ops.alice", "to": "globex.ops.zoe", "effect": "allow",
      "note": "shared on-call bridge" }
  ]
}
`

const contractNotesFile = `{
  "schema": "mash.groups/1",
  "owner": "acme",
  "rules": [
    { "verbs": ["mail"], "from": "ops", "to": "dev" },
    { "verbs": ["mail"], "from": "ops", "to": "dev" },
    { "verbs": ["mail"], "from": "dev", "to": "ops", "effect": "deny" }
  ],
  "exceptions": [
    { "from": "acme.dev.bob", "to": "acme.ops.eve", "effect": "allow" },
    { "from": "acme.dev.carol", "to": "acme.ops.dave", "effect": "allow" },
    { "from": "acme.dev.carol", "to": "acme.ops.dave", "effect": "deny" }
  ]
}
`

// contractExample returns the lines the contract prints under "$ mashctl policy check <file>", up to the next blank line.
func contractExample(t *testing.T, contractPath, file string) []string {
	t.Helper()
	raw, err := os.ReadFile(contractPath)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	in := false
	for _, l := range strings.Split(string(raw), "\n") {
		switch {
		case strings.HasPrefix(l, "$ mashctl policy check "+file+" "):
			in = true
		case in && (l == "" || strings.HasPrefix(l, "```")):
			return got
		case in:
			got = append(got, l)
		}
	}
	t.Fatalf("the contract has no example for policy check %s", file)
	return nil
}

func TestPolicyCheckPrintsTheContractExamples(t *testing.T) {
	contractPath, err := filepath.Abs(filepath.Join("..", "..", "contracts", "0.6.0-security-policy.md")) // before the env changes folder
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		file, body string
		code       int
	}{{"bad.json", contractBadFile, 1}, {"notes.json", contractNotesFile, 0}} {
		p := newPolicyEnv(t)
		p.file(c.file, c.body)
		out, errb, code := p.run("policy", "check", c.file)
		got := strings.Split(strings.TrimRight(errb+out, "\n"), "\n")
		want := contractExample(t, contractPath, c.file)
		// the diagnostics go to stderr and the one summary line to stdout; the exit codes are the headings'
		if code != c.code || strings.Count(out, "\n") != 1 || strings.Join(got, "\n") != strings.Join(want, "\n") {
			t.Errorf("%s: the program prints\n%s\nthe contract shows\n%s", c.file, strings.Join(got, "\n"), strings.Join(want, "\n"))
		}
	}
}
