//go:build policy

package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bogworks/mash/internal/ctlkeys"
	"github.com/bogworks/mash/internal/listset"
)

func TestPlanOfflineGoodFile(t *testing.T) {
	p := newPolicyEnv(t)
	p.file("policy.json", policyGood)
	out, errb, code := p.run("policy", "plan", "policy.json", "--offline")
	want := `policy.json compiles to these NATS lines, besides each endpoint's fixed ones:
  each ops endpoint: pub allow agents.mail.acme.dev.*
                     pub allow agents.prompt.acme.dev.*
  acme.ops.alice:    pub deny  agents.mail.acme.dev.carol
                     pub deny  agents.prompt.acme.dev.carol
size: not measured offline; plan without --offline prints the size and room left
nothing was changed
`
	if code != 0 || out != want {
		t.Errorf("exit %d\n got %q\nwant %q", code, out, want)
	}
	if errb != "warning: offline: nothing compared with the servers; nothing was changed\n" {
		t.Errorf("stderr %q", errb)
	}
	for _, l := range strings.Split(out, "\n")[1:] { // the header is as long as the contract's
		if len(l) > 80 {
			t.Errorf("line over 80 columns: %q", l)
		}
	}
}

func TestPlanWithoutServerSaysSo(t *testing.T) {
	p := newPolicyEnv(t)
	p.file("policy.json", policyGood)
	p.env["MASH_POLICY_BUCKET"], p.env["MASH_ENDPOINT"] = "t_{owner}_policy", "acme.dev.x"
	p.env["MASH_KEYS_DIR"] = filepath.Join(p.dir, "keys") // plan with servers needs the operator key (REQ-013)
	ka, err := ctlkeys.Open(p.env["MASH_KEYS_DIR"], "")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := ka.InitOperator(); err != nil {
		t.Fatal(err)
	}
	out, errb, code := p.run("policy", "plan", "policy.json")
	if code != 1 || out != "" || !strings.HasPrefix(errb, "error: ") || !strings.Contains(errb, "no server") {
		t.Errorf("exit %d\nstdout %q\nstderr %q", code, out, errb)
	}
}

func TestPlanInvalidFilePrintsCheckDiagnostics(t *testing.T) {
	p := newPolicyEnv(t)
	p.file("bad.json", policyBad)
	cout, cerr, _ := p.run("policy", "check", "bad.json")
	for _, args := range [][]string{{"policy", "plan", "bad.json"}, {"policy", "plan", "bad.json", "--offline"}} {
		out, errb, code := p.run(args...)
		if code != 1 || out != cout || errb != cerr {
			t.Errorf("%v: exit %d\nstdout %q\nstderr %q\nwant %q %q", args, code, out, errb, cout, cerr)
		}
	}
}

func TestPlanNoFileExitsTwoLikeCheck(t *testing.T) {
	p := newPolicyEnv(t)
	cout, cerr, _ := p.run("policy", "check")
	out, errb, code := p.run("policy", "plan")
	if code != 2 || out != cout {
		t.Errorf("exit %d stdout %q", code, out)
	}
	wantErr := strings.Replace(cerr, "check needs a policy file: mashctl policy check FILE", "plan needs a policy file: mashctl policy plan FILE", 1)
	if errb != wantErr {
		t.Errorf("stderr %q\nwant %q", errb, wantErr)
	}
}

func TestPlanRefusesConfigurationThatDoesNotLoad(t *testing.T) {
	p := newPolicyEnv(t)
	cfg := filepath.Join(p.env["HOME"], ".config", "mash")
	if err := os.MkdirAll(cfg, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfg, "config.json"), []byte(`{"owner":"globex","idle_wake":"soon"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	f := p.file("p.json", policyGood)
	out, errb, code := p.run("policy", "plan", f, "--offline")
	if code == 0 || out != "" || !strings.Contains(errb, "idle_wake") {
		t.Errorf("exit %d: %q %q", code, out, errb)
	}
}

func TestPlanOfflineJSONHasNonNilSlices(t *testing.T) {
	p := newPolicyEnv(t)
	p.file("policy.json", policyGood)
	out, errb, code := p.run("policy", "plan", "policy.json", "--offline", "--json")
	if code != 0 || errb != "" {
		t.Fatalf("exit %d stderr %q", code, errb)
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(out), &m); err != nil {
		t.Fatalf("not JSON: %v: %q", err, out)
	}
	if m["valid"] != true || m["offline"] != true || m["compared_with_servers"] != false || m["changed"] != false {
		t.Errorf("flags: %v", m)
	}
	for _, k := range []string{"warnings", "groups", "endpoints"} {
		if _, ok := m[k].([]any); !ok {
			t.Errorf("%s is %v, want an array", k, m[k])
		}
	}
	eps := m["endpoints"].([]any)
	if len(eps) == 0 || eps[0].(map[string]any)["lines"] == nil {
		t.Errorf("endpoints: %v", eps)
	}
	// A file with no rules and no exceptions: still arrays, never null.
	p.file("empty.json", `{"schema":"mash.groups/1","owner":"acme","rules":[],"exceptions":[]}`)
	out, _, code = p.run("policy", "plan", "empty.json", "--offline", "--json")
	if code != 0 || strings.Contains(out, "null") {
		t.Errorf("exit %d: %q", code, out)
	}
}

func TestPlanDetailAndWarningsPrinted(t *testing.T) {
	p := newPolicyEnv(t)
	p.file("notes.json", policyNotes)
	_, errb, code := p.run("policy", "plan", "notes.json", "--offline")
	if code != 0 || !strings.Contains(errb, "notes.json:6:5: warning:") || !strings.Contains(errb, "warning: offline:") {
		t.Errorf("exit %d stderr %q", code, errb)
	}
}

// A file read alone names an endpoint only as an exception's sender, which covers its group, so no file gives an
// uncovered group offline; the wording is the engine's and appears once per group.
func TestPlanUncoveredGroupLines(t *testing.T) {
	us := []listset.Uncovered{{Group: "qa", Endpoints: []string{"acme.qa.frank"}}}
	got := uncoveredLines(us, false)
	if len(got) != 1 || got[0] != "warning: group qa is in no rule: 1 endpoint denied mail and prompt both ways" {
		t.Errorf("%q", got)
	}
	got = uncoveredLines(us, true)
	if len(got) != 2 || got[1] != "in qa: acme.qa.frank" {
		t.Errorf("%q", got)
	}
}

func TestPlanHelpAndUnknownCommand(t *testing.T) {
	p := newPolicyEnv(t)
	out, _, code := p.run("policy", "plan", "--help")
	if code != 0 || !strings.Contains(out, "policy plan FILE") {
		t.Errorf("exit %d %q", code, out)
	}
	_, errb, code := p.run("policy", "bogus")
	if code != 2 || errb != "error: unknown command \"bogus\"\nhint: mashctl policy --help\n" {
		t.Errorf("exit %d %q", code, errb)
	}
	for _, l := range strings.Split(policyUsage, "\n") {
		if len(l) > 80 {
			t.Errorf("usage line over 80 columns: %q", l)
		}
	}
}
