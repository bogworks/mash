//go:build policy

package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/bogworks/mash/internal/listset"
	"github.com/bogworks/mash/internal/policyapply"
)

const (
	alice = "acme.ops.alice"
	carol = "acme.dev.carol"
	bob   = "acme.dev.bob"
)

func firstWord(s string) string {
	w, _, _ := strings.Cut(s, ":")
	return w
}

func TestExplainVerdictFirstExitCodes(t *testing.T) {
	p := newPolicyEnv(t)
	p.file("p.json", policyGood)
	p.file("bad.json", policyBad)
	// every answer, whichever way it goes, starts with its verdict word and exits 0
	for _, c := range []struct{ from, to, verb, word string }{
		{alice, carol, "mail", "denied"}, // the exception
		{bob, carol, "mail", "denied"},   // no rule lets dev mail dev
		{"acme.ops.dave", carol, "prompt", "allowed"},
		{alice, carol, "status", "allowed"},
	} {
		out, errb, code := p.run("policy", "explain", c.from, c.to, "--verb", c.verb, "--file", "p.json")
		if code != 0 || errb != "" || firstWord(out) != c.word {
			t.Errorf("%v: exit %d stdout %q stderr %q", c, code, out, errb)
		}
	}
	// it cannot answer: 1, and no verdict is printed
	for _, args := range [][]string{
		{"policy", "explain", alice, carol, "--file", "missing.json"},
		{"policy", "explain", alice, carol, "--file", "bad.json"},
		{"policy", "explain", alice, "globex.dev.zoe", "--file", "p.json"},
		{"policy", "explain", "globex.ops.zoe", "globex.dev.yan", "--file", "p.json"},
	} {
		out, errb, code := p.run(args...)
		if code != 1 || out != "" || !strings.HasPrefix(errb, "error: ") && !strings.Contains(errb, "\nerror: ") {
			t.Errorf("%v: exit %d stdout %q stderr %q", args, code, out, errb)
		}
	}
	// a wrong command line: 2
	for _, args := range [][]string{
		{"policy", "explain"},
		{"policy", "explain", alice},
		{"policy", "explain", alice, carol, bob},
		{"policy", "explain", alice, carol, "--verb", "post", "--file", "p.json"},
		{"policy", "explain", alice, carol, "--verb"},
		{"policy", "explain", "alice", carol, "--file", "p.json"},
		{"policy", "explain", alice, carol, "--bogus"},
		{"policy", "explain", alice, carol, "--file", "p.json", "--server", "nats://127.0.0.1:1"},
	} {
		out, errb, code := p.run(args...)
		if code != 2 || out != "" || !strings.HasPrefix(errb, "error: ") {
			t.Errorf("%v: exit %d stdout %q stderr %q", args, code, out, errb)
		}
	}
	// the invalid file's own lines come first, then the one error
	_, errb, _ := p.run("policy", "explain", alice, carol, "--file", "bad.json")
	if !strings.Contains(errb, `bad.json:5:7: error: rule ops -> dev: unknown field "verb"`) || !strings.HasSuffix(errb, "error: bad.json does not check, so nothing was judged\nhint: mashctl policy check bad.json\n") {
		t.Errorf("%q", errb)
	}
}

func TestExplainFileAnswerAndAllVerbs(t *testing.T) {
	p := newPolicyEnv(t)
	p.file("p.json", policyGood)
	out, errb, code := p.run("policy", "explain", alice, carol, "--verb", "mail", "--file", "p.json")
	want := `denied: acme.ops.alice -> acme.dev.carol, mail
  decided by exception acme.ops.alice -> acme.dev.carol (deny)
  over rule ops -> dev (allows mail, prompt): a denial always wins
source: file p.json
`
	if code != 0 || errb != "" || out != want {
		t.Errorf("exit %d\nstdout %q\nstderr %q", code, out, errb)
	}
	// no verb: all four, each with its verdict first, one source line
	out, _, code = p.run("policy", "explain", alice, carol, "--file", "p.json")
	if code != 0 || strings.Count(out, "source:") != 1 || !strings.HasSuffix(out, "source: file p.json\n") {
		t.Fatalf("exit %d %q", code, out)
	}
	var heads []string
	for _, l := range strings.Split(out, "\n") {
		if l != "" && !strings.HasPrefix(l, " ") && !strings.HasPrefix(l, "source:") {
			heads = append(heads, l)
		}
	}
	if len(heads) != 4 || !strings.HasPrefix(heads[0], "denied: ") || !strings.HasSuffix(heads[0], ", mail") || !strings.HasSuffix(heads[1], ", prompt") ||
		!strings.HasPrefix(heads[2], "allowed: ") || !strings.HasSuffix(heads[3], ", heartbeat") {
		t.Errorf("%q", heads)
	}
	// --verb=V is the same as --verb V
	out2, _, _ := p.run("policy", "explain", alice, carol, "--file=p.json", "--verb=mail")
	if out2 != want {
		t.Errorf("%q", out2)
	}
}

func TestDenyRuleBeatsAllowException(t *testing.T) {
	p := newPolicyEnv(t)
	p.file("n.json", policyNotes) // rule 3 denies mail dev -> ops; bob -> alice is allowed by exception
	out, errb, code := p.run("policy", "explain", bob, alice, "--verb", "mail", "--file", "n.json")
	want := `denied: acme.dev.bob -> acme.ops.alice, mail
  decided by rule dev -> ops (denies mail)
  over exception acme.dev.bob -> acme.ops.alice (allow): a denial always wins
source: file n.json
`
	if code != 0 || out != want {
		t.Errorf("exit %d\nstdout %q\nstderr %q", code, out, errb)
	}
	out, _, _ = p.run("policy", "explain", bob, alice, "--verb", "mail", "--file", "n.json", "--json")
	var j struct {
		Verdict   string
		DecidedBy struct {
			Kind, From, To string
			Denies         []string
		} `json:"decided_by"`
		Overrides []struct{ Kind, Effect string }
	}
	if err := json.Unmarshal([]byte(out), &j); err != nil || j.Verdict != "denied" || j.DecidedBy.Kind != "rule" || j.DecidedBy.From != "dev" || j.DecidedBy.To != "ops" ||
		len(j.Overrides) != 1 || j.Overrides[0].Kind != "exception" || j.Overrides[0].Effect != "allow" {
		t.Errorf("%v: %q", err, out)
	}
}

func TestRuleMatchesPairFromToStar(t *testing.T) {
	p := newPolicyEnv(t)
	body := func(from, to string) string {
		return `{"schema":"mash.groups/1","owner":"acme","rules":[{"verbs":["mail"],"from":"` + from + `","to":"` + to + `"}],"exceptions":[]}`
	}
	cases := []struct {
		from, to string
		allowed  bool
		rule     string
	}{
		{"ops", "dev", true, "rule ops -> dev (allows mail)"},
		{"*", "dev", true, "rule * -> dev (allows mail)"},
		{"ops", "*", true, "rule ops -> * (allows mail)"},
		{"*", "*", true, "rule * -> * (allows mail)"},
		{"dev", "dev", false, ""},
		{"ops", "qa", false, ""},
	}
	for i, c := range cases {
		f := p.file("s.json", body(c.from, c.to))
		out, errb, code := p.run("policy", "explain", alice, carol, "--verb", "mail", "--file", f)
		word := map[bool]string{true: "allowed", false: "denied"}[c.allowed]
		if code != 0 || !strings.HasPrefix(out, word+": ") || (c.allowed && !strings.Contains(out, "decided by "+c.rule)) || (!c.allowed && !strings.Contains(out, "decided by the default")) {
			t.Errorf("case %d %v: exit %d stdout %q stderr %q", i, c, code, out, errb)
		}
	}
}

func TestPolicyMailPromptDeniedUnlessAllowed(t *testing.T) {
	p := newPolicyEnv(t)
	p.file("p.json", `{"schema":"mash.groups/1","owner":"acme","rules":[{"verbs":["mail"],"from":"ops","to":"dev"}],"exceptions":[{"from":"acme.qa.erin","to":"acme.dev.carol","effect":"allow"}]}`)
	for _, c := range []struct{ from, to, verb, word, by string }{
		{alice, carol, "mail", "allowed", "decided by rule ops -> dev (allows mail)"},
		{alice, carol, "prompt", "denied", "decided by the default: mail and prompt denied unless allowed"},
		{"acme.qa.erin", carol, "prompt", "allowed", "decided by exception acme.qa.erin -> acme.dev.carol (allow)"},
		{carol, alice, "mail", "denied", "decided by the default: mail and prompt denied unless allowed"},
	} {
		out, errb, code := p.run("policy", "explain", c.from, c.to, "--verb", c.verb, "--file", "p.json")
		if code != 0 || !strings.HasPrefix(out, c.word+": ") || !strings.Contains(out, "\n  "+c.by+"\n") {
			t.Errorf("%v: exit %d stdout %q stderr %q", c, code, out, errb)
		}
	}
}

func TestPolicyStatusHeartbeatAllowedUnlessDenyRule(t *testing.T) {
	p := newPolicyEnv(t)
	p.file("p.json", `{"schema":"mash.groups/1","owner":"acme","rules":[{"verbs":["status","heartbeat"],"from":"dev","to":"ops","effect":"deny"}],"exceptions":[]}`)
	for _, verb := range []string{"status", "heartbeat"} {
		out, _, code := p.run("policy", "explain", alice, carol, "--verb", verb, "--file", "p.json")
		if code != 0 || !strings.HasPrefix(out, "allowed: ") || !strings.Contains(out, "decided by the default: status and heartbeat allowed unless denied\n") {
			t.Errorf("%s: %d %q", verb, code, out)
		}
		out, _, code = p.run("policy", "explain", carol, alice, "--verb", verb, "--file", "p.json")
		want := "denied: acme.dev.carol -> acme.ops.alice, " + verb + "\n  decided by rule dev -> ops (denies status, heartbeat)\n  over the default: status and heartbeat allowed unless denied\nsource: file p.json\n"
		if code != 0 || out != want {
			t.Errorf("%s: %d %q", verb, code, out)
		}
	}
}

func TestExplainJSON(t *testing.T) {
	p := newPolicyEnv(t)
	p.file("p.json", policyGood)
	out, errb, code := p.run("policy", "explain", alice, carol, "--verb", "mail", "--file", "p.json", "--json")
	want := `{"verdict":"denied","from":"acme.ops.alice","to":"acme.dev.carol","verb":"mail",` +
		`"decided_by":{"kind":"exception","from":"acme.ops.alice","to":"acme.dev.carol","effect":"deny"},` +
		`"overrides":[{"kind":"rule","from":"ops","to":"dev","allows":["mail","prompt"]}],"source":"file","file":"p.json"}`
	if code != 0 || errb != "" || strings.TrimSpace(out) != want {
		t.Errorf("exit %d\n got %q\nwant %q\nstderr %q", code, out, want, errb)
	}
	// without --verb: one object with the four answers
	out, _, _ = p.run("--json", "policy", "explain", alice, carol, "--file", "p.json")
	var all struct {
		From, To string
		Verbs    []struct{ Verdict, Verb string }
		Source   string
	}
	if err := json.Unmarshal([]byte(out), &all); err != nil || all.From != alice || len(all.Verbs) != 4 || all.Verbs[0].Verb != "mail" || all.Verbs[2].Verdict != "allowed" || all.Source != "file" {
		t.Errorf("%v %q", err, out)
	}
	// an error in JSON is the usual object, on stdout, and nothing on stderr
	out, errb, code = p.run("policy", "explain", alice, carol, "--file", "nope.json", "--json")
	if code != 1 || errb != "" || !strings.Contains(out, `"error":"cannot read nope.json`) {
		t.Errorf("exit %d %q %q", code, out, errb)
	}
}

func TestExplainLinesUnder80ColsAndWords(t *testing.T) {
	p := newPolicyEnv(t)
	p.file("p.json", policyGood)
	p.file("n.json", policyNotes)
	for _, args := range [][]string{
		{alice, carol, "--file", "p.json"},
		{bob, alice, "--file", "n.json"},
		{"acme.ops.dave", "acme.dev.erin", "--file", "p.json", "--detail"},
	} {
		out, errb, code := p.run(append([]string{"policy", "explain"}, args...)...)
		if code != 0 {
			t.Fatalf("%v: %d %q", args, code, errb)
		}
		for _, l := range strings.Split(out, "\n") {
			if len([]rune(l)) >= 80 {
				t.Errorf("%v: a line of %d columns: %q", args, len([]rune(l)), l)
			}
			// "deny" is a file's effect value, in "(deny)"; the answer says denied
			if strings.Contains(strings.ReplaceAll(l, "(deny)", ""), "deny ") || strings.Contains(l, "deny:") {
				t.Errorf("%v: the word deny in %q", args, l)
			}
		}
	}
	out, _, _ := p.run("policy", "explain", "--help")
	for _, l := range strings.Split(out, "\n") {
		if len([]rune(l)) >= 80 {
			t.Errorf("usage line of %d columns: %q", len([]rune(l)), l)
		}
	}
}

// With the switch off, explain is as absent as the rest of policy.
func TestPolicyExplainUnreachableWithoutSwitch(t *testing.T) {
	p := newPolicyEnv(t)
	p.file("p.json", policyGood)
	unknown, uerr, ucode := p.run("frobnicate", "explain", alice, carol)
	for _, features := range []string{"", "events", "policyx"} {
		p.env["MASH_FEATURES"] = features
		out, errb, code := p.run("policy", "explain", alice, carol, "--file", "p.json")
		if code != 2 || out != "" || unknown != "" || ucode != code || errb != strings.ReplaceAll(uerr, "frobnicate", "policy") || errb != "error: unknown command \"policy\"\nhint: mashctl --help\n" {
			t.Errorf("MASH_FEATURES=%q: exit %d %q %q", features, code, out, errb)
		}
		if _, errb, code := p.run("policy", "explain", "--help"); code != 2 || !strings.HasPrefix(errb, "error: unknown command \"policy\"") {
			t.Errorf("MASH_FEATURES=%q --help: exit %d %q", features, code, errb)
		}
	}
	p.env["MASH_FEATURES"] = "policy"
	if out, _, code := p.run("--help"); code != 0 || strings.Contains(out, "explain") {
		t.Errorf("mashctl --help names explain with the switch on: %q", out)
	}
	if out, _, code := p.run("policy", "explain", "--help"); code != 0 || !strings.HasPrefix(out, "Usage: mashctl policy explain FROM TO") {
		t.Errorf("help with the switch on: %d %q", code, out)
	}
}

const explainBucketPattern = "test_{owner}_policy"

// policyBucketFor makes the owner's policy bucket on the test server, as operations does, and returns a ledger on it.
func policyLedgerFor(t *testing.T, h *fleetEnv) *policyapply.KVLedger {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	js, err := jetstream.New(h.e.Conn(t, h.e.AdminCreds))
	if err != nil {
		t.Fatal(err)
	}
	bucket, err := policyapply.PolicyBucket(explainBucketPattern, h.e.Owner)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := js.CreateKeyValue(ctx, jetstream.KeyValueConfig{Bucket: bucket, History: 8}); err != nil {
		t.Fatal(err)
	}
	account, err := credsAccountKey(h.e.AdminCreds)
	if err != nil {
		t.Fatal(err)
	}
	l, err := policyapply.NewKVLedger(ctx, js, account, policyapply.KVLedgerOptions{Bucket: bucket})
	if err != nil {
		t.Fatal(err)
	}
	return l
}

// commitFirst puts ls in force as generation 1, as an apply would.
func commitFirst(t *testing.T, l *policyapply.KVLedger, ls listset.ListSet) {
	t.Helper()
	rec, _, err := listset.Accept(listset.Record{}, ls, []byte("explain test"))
	if err != nil {
		t.Fatal(err)
	}
	if err := l.CompareAndCommitDetail(0, rec, policyapply.InForceDetail{ListSet: &ls}); err != nil {
		t.Fatal(err)
	}
}

// What is in force on the servers is read over NATS, in the owner's policy bucket, and answered by the same engine.
func TestExplainReadsWhatIsInForceOnTheServers(t *testing.T) {
	h := newFleetEnv(t)
	h.env["MASH_FEATURES"] = "policy"
	h.env["MASH_POLICY_BUCKET"] = explainBucketPattern
	o := h.e.Owner
	a, c := o+".ops.alice", o+".dev.carol"

	// no bucket yet: it cannot answer
	out, errb, code := h.run("policy", "explain", a, c)
	if code != 1 || out != "" || !strings.HasPrefix(errb, "error: ") || !strings.Contains(errb, "bucket") {
		t.Errorf("no bucket: exit %d %q %q", code, out, errb)
	}

	// a bucket with nothing in force: everything is open, said as the open default (no scoped key)
	l := policyLedgerFor(t, h)
	out, errb, code = h.run("policy", "explain", a, c, "--verb", "mail")
	want := "allowed: " + a + " -> " + c + ", mail\n  decided by the default: no policy is in force, so it is open\nsource: the servers in config.json, no policy in force\n"
	if code != 0 || out != want {
		t.Errorf("nothing in force: exit %d\nstdout %q\nstderr %q", code, out, errb)
	}
	out, _, _ = h.run("policy", "explain", a, c, "--json")
	if !strings.Contains(out, `"source":"servers"`) || strings.Count(out, `"verdict":"allowed"`) != 4 || strings.Contains(out, "generation") {
		t.Errorf("%q", out)
	}

	// a policy in force
	good := strings.ReplaceAll(policyGood, "acme", o)
	gf, err := listset.DecodeGroups([]byte(good))
	if err != nil {
		t.Fatal(err)
	}
	ls, err := listset.Lower(gf, []string{a, c, o + ".dev.bob"})
	if err != nil {
		t.Fatal(err)
	}
	commitFirst(t, l, ls)
	out, errb, code = h.run("policy", "explain", a, c, "--verb", "mail")
	want = "denied: " + a + " -> " + c + ", mail\n  decided by exception " + a + " -> " + c + " (deny)\n  over rule ops -> dev (allows mail, prompt): a denial always wins\nsource: the servers in config.json, generation 1\n"
	if code != 0 || out != want {
		t.Errorf("in force: exit %d\n got %q\nwant %q\nstderr %q", code, out, want, errb)
	}
	// the same pair judged from a file gives the same answer
	f := filepath.Join(h.dir, "p.json")
	if err := os.WriteFile(f, []byte(good), 0o600); err != nil {
		t.Fatal(err)
	}
	fo, _, fcode := h.run("policy", "explain", a, c, "--verb", "mail", "--file", f)
	if fcode != 0 || strings.Split(fo, "source:")[0] != strings.Split(out, "source:")[0] {
		t.Errorf("file answer differs: %q", fo)
	}
	// --server given: the source does not say config.json; --detail shows the state
	out, _, code = h.run("policy", "explain", a, c, "--verb", "prompt", "--server", h.e.URL, "--detail")
	if code != 0 || !strings.Contains(out, "source: the servers, generation 1\nin force: generation 1\n") {
		t.Errorf("exit %d %q", code, out)
	}
	// a sender the list set does not know cannot be judged
	out, errb, code = h.run("policy", "explain", o+".ops.zed", c)
	if code != 1 || out != "" || !strings.Contains(errb, "error: cannot answer: ") {
		t.Errorf("unknown sender: exit %d %q %q", code, out, errb)
	}
}

func TestExplainRefusesAnotherOwnersLedger(t *testing.T) {
	h := newFleetEnv(t)
	h.env["MASH_FEATURES"] = "policy"
	h.env["MASH_POLICY_BUCKET"] = explainBucketPattern
	policyLedgerFor(t, h)
	other := "zz" + h.e.Owner
	for _, args := range [][]string{
		{"policy", "explain", other + ".ops.alice", other + ".dev.carol"},
		{"policy", "explain", other + ".ops.alice", other + ".dev.carol", "--json"},
	} {
		out, errb, code := h.run(args...)
		all := out + errb
		if code != 1 || !strings.Contains(all, "error") || !strings.Contains(all, other) || !strings.Contains(all, "configured owner is "+h.e.Owner) ||
			strings.Contains(all, "verdict") || !strings.Contains(all, "config.json") {
			t.Errorf("%v: exit %d stdout %q stderr %q", args, code, out, errb)
		}
	}
}

func TestExplainPendingGenerationShowsInEveryMode(t *testing.T) {
	h := newFleetEnv(t)
	h.env["MASH_FEATURES"] = "policy"
	h.env["MASH_POLICY_BUCKET"] = explainBucketPattern
	o := h.e.Owner
	a, c := o+".ops.alice", o+".dev.carol"
	l := policyLedgerFor(t, h)
	ctx := context.Background()
	// a first apply that reached one server of two: generation 1 is pending, nothing is committed
	unlock, err := l.Lock(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := l.SetPending(listset.Record{Generation: 1, Received: listset.Digest{4}, Content: listset.Digest{5}, Signed: listset.Digest{6}}); err != nil {
		t.Fatal(err)
	}
	g1 := uint64(1)
	st := policyapply.Status{Generation: 1, State: policyapply.StatePartial, UpdatedAt: time.Now().UTC().Format(time.RFC3339),
		Servers: []policyapply.ServerGeneration{{Server: "nats1", Generation: &g1}, {Server: "nats2"}}}
	if err := l.WriteStatus(ctx, st); err != nil {
		t.Fatal(err)
	}
	unlock()
	for _, args := range [][]string{{"policy", "explain", a, c}, {"policy", "explain", a, c, "--json"}, {"policy", "explain", a, c, "--verb", "mail", "--json"}} {
		out, errb, code := h.run(args...)
		if code != 0 || !strings.Contains(errb, "warning: partial application") || !strings.Contains(errb, "generation 1 is pending") {
			t.Errorf("%v: exit %d stdout %q stderr %q", args, code, out, errb)
		}
		if slices.Contains(args, "--json") {
			var m struct {
				Pending *uint64 `json:"pending_generation"`
				Partial bool    `json:"partial"`
				Notice  string  `json:"notice"`
			}
			if err := json.Unmarshal([]byte(out), &m); err != nil || m.Pending == nil || *m.Pending != 1 || !m.Partial || m.Notice == "" {
				t.Errorf("%v: marker %+v %v\n%s", args, m, err, out)
			}
		}
	}
}

func TestExplainNamesStarRuleAsWritten(t *testing.T) {
	h := newFleetEnv(t)
	h.env["MASH_FEATURES"] = "policy"
	h.env["MASH_POLICY_BUCKET"] = explainBucketPattern
	o := h.e.Owner
	a, c := o+".ops.alice", o+".dev.carol"
	l := policyLedgerFor(t, h)
	body := `{"schema":"mash.groups/1","owner":"` + o + `","rules":[{"verbs":["mail"],"from":"*","to":"dev"}],"exceptions":[]}`
	gf, err := listset.DecodeGroups([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	ls, err := listset.Lower(gf, []string{a, c, o + ".dev.bob"})
	if err != nil {
		t.Fatal(err)
	}
	commitFirst(t, l, ls)
	out, errb, code := h.run("policy", "explain", a, c, "--verb", "mail")
	if code != 0 || !strings.Contains(out, "decided by rule * -> dev (allows mail)\n") || strings.Contains(errb, "warning") {
		t.Errorf("servers: exit %d %q %q", code, out, errb)
	}
	f := filepath.Join(h.dir, "star.json")
	if err := os.WriteFile(f, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	fo, _, fcode := h.run("policy", "explain", a, c, "--verb", "mail", "--file", f)
	if fcode != 0 || !strings.Contains(fo, "decided by rule * -> dev (allows mail)\n") {
		t.Errorf("file: exit %d %q", fcode, fo)
	}
}
