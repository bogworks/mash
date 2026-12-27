package cmds_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/bogworks/mash/internal/cliframe"
	"github.com/bogworks/mash/internal/cmdcore"
	"github.com/bogworks/mash/internal/cmdcore/cmds"
	"github.com/bogworks/mash/internal/config"
	"github.com/bogworks/mash/internal/features"
)

type fakeHealth struct {
	rep cmds.HealthReport
	err error
}

func (f *fakeHealth) Health(context.Context) (cmds.HealthReport, error) { return f.rep, f.err }

func ok(name, detail string) cmds.HealthCheck {
	return cmds.HealthCheck{Name: name, State: cmds.CheckOK, Detail: detail}
}

// allWell is the report of the specification's "All well" case.
func allWell() *fakeHealth {
	return &fakeHealth{rep: cmds.HealthReport{Endpoint: "acme.demo.bob", Checks: []cmds.HealthCheck{
		ok("config", ""), ok("creds", ""), ok("server", "tls://myserver:4222"), ok("sign-in", ""), ok("delivery", ""), ok("refused", "no mail was refused")}}}
}

// refusedSignIn is the report of the specification's "A problem, with one hint" case: three messages were refused, two
// of them not verified, and the refused row is ok whatever it counts (CHG-14).
func refusedSignIn() *fakeHealth {
	return &fakeHealth{rep: cmds.HealthReport{Endpoint: "acme.demo.bob", Refused: cmds.RefusedCounts{Total: 3, ByClass: map[string]int{"not verified": 2, "time not in UTC": 1}}, Checks: []cmds.HealthCheck{
		ok("config", ""), ok("creds", ""), ok("server", "tls://myserver:4222"),
		{Name: "sign-in", State: cmds.CheckFail, Detail: "the server refused these credentials", Reason: "the server refused its credentials", Fix: cmds.JoinReplaceFix},
		{Name: "delivery", State: cmds.CheckSkip, Detail: "needs sign-in"},
		ok("refused", "3 messages were refused")}}}
}

// refusedFour is the report of the specification's "Mail was refused" case.
func refusedFour() *fakeHealth {
	f := allWell()
	f.rep.Refused = cmds.RefusedCounts{Total: 4, ByClass: map[string]int{"not verified": 2, "time not in UTC": 1, "two sender headers": 1}}
	f.rep.Checks[len(f.rep.Checks)-1] = ok("refused", "4 messages were refused")
	return f
}

// deletedEndpoint is the report of the specification's "The endpoint was deleted, seen from another machine" case.
func deletedEndpoint() *fakeHealth {
	return report("acme.demo.bob", false, ok("config", ""), ok("creds", ""), ok("server", "tls://myserver:4222"),
		cmds.HealthCheck{Name: "sign-in", State: cmds.CheckFail, Detail: cmds.ReasonEndpointDeleted, Fix: cmds.EndpointDeletedFix, Code: cmds.CodeEndpointDeleted},
		cmds.HealthCheck{Name: "delivery", State: cmds.CheckSkip, Detail: "needs sign-in"},
		cmds.HealthCheck{Name: "refused", State: cmds.CheckOK, Detail: "no mail was refused"})
}

// deletedOnThisMachine is the report of the specification's "The endpoint was deleted, on the machine that deleted it" case.
func deletedOnThisMachine() *fakeHealth {
	return report("acme.demo.bob", false, ok("config", ""),
		cmds.HealthCheck{Name: "creds", State: cmds.CheckFail, Detail: cmds.ReasonEndpointDeleted, Fix: cmds.EndpointDeletedFix, Code: cmds.CodeEndpointDeleted},
		ok("server", "tls://myserver:4222"), skip("sign-in", "creds"),
		cmds.HealthCheck{Name: "delivery", State: cmds.CheckSkip, Detail: "needs sign-in"},
		cmds.HealthCheck{Name: "refused", State: cmds.CheckOK, Detail: "no mail was refused"})
}

// skippedAfterServer is the report of the specification's "A check that could not run" case.
func skippedAfterServer() *fakeHealth {
	return report("acme.demo.bob", false, ok("config", ""), ok("creds", ""),
		cmds.HealthCheck{Name: "server", State: cmds.CheckFail, Detail: "the server did not answer: tls://myserver:4222"},
		skip("sign-in", "server"), skip("delivery", "server"), ok("refused", "no mail was refused"))
}

func healthEnv(svc any) cmdcore.EnvFunc {
	return func(context.Context) (*cmdcore.Env, error) { return &cmdcore.Env{Svc: svc}, nil }
}

func runStatus(svc any, g cliframe.Global, args ...string) (code int, out, errs string) {
	var o, e bytes.Buffer
	code = cmdcore.CLI(cmds.Status, healthEnv(svc))(args, strings.NewReader(""), &o, &e, g)
	return code, o.String(), e.String()
}

func runDoctor(svc any, g cliframe.Global, args ...string) (code int, out, errs string) {
	var o, e bytes.Buffer
	code = cmdcore.CLI(cmds.Doctor, healthEnv(svc))(args, strings.NewReader(""), &o, &e, g)
	return code, o.String(), e.String()
}

// noSessionEndpoint is what a session that names no endpoint reports: the config row fails and the rest cannot run.
func noSessionEndpoint() *fakeHealth {
	return report("", false, cmds.HealthCheck{Name: "config", State: cmds.CheckFail, Detail: cmds.ReasonNoSessionEndpoint, Fix: cmds.SessionEndpointFix},
		skip("creds", "config"), skip("server", "config"), skip("sign-in", "config"), skip("delivery", "config"), skip("refused", "config"))
}

// leaseReport is the report of a session that does not hold its endpoint: every row is fine.
func leaseReport(lease, cause string) *fakeHealth {
	return &fakeHealth{rep: cmds.HealthReport{Endpoint: "acme.demo.bob", Online: true, Lease: lease, LeaseCause: cause,
		Checks: []cmds.HealthCheck{ok("config", ""), ok("creds", ""), ok("server", "tls://myserver:4222"), ok("sign-in", "")}}}
}

func skip(name, needs string) cmds.HealthCheck {
	return cmds.HealthCheck{Name: name, State: cmds.CheckSkip, Detail: "needs the " + needs}
}

func report(endpoint string, online bool, checks ...cmds.HealthCheck) *fakeHealth {
	return &fakeHealth{rep: cmds.HealthReport{Endpoint: endpoint, Online: online, Checks: checks}}
}

// Every status case of the specification: the line on stdout, the hint on stderr, the exit code.
func TestStatusMatchesSpec(t *testing.T) {
	c, meta := specCommand(t, "status")
	norm := func(s string) string { return strings.Join(strings.Fields(s), " ") }
	var o, e bytes.Buffer
	cmdcore.CLI(cmds.Status, nil)([]string{"--help"}, nil, &o, &e, cliframe.Global{})
	help := o.String()
	if !strings.Contains(norm(help), norm(c["description"].(string))) {
		t.Errorf("status --help lacks the spec's description")
	}
	for _, ex := range c["examples"].([]any) {
		if !strings.Contains(help, "\n  "+ex.(string)+"\n") {
			t.Errorf("status --help lacks the spec's example %q", ex)
		}
	}
	if got := cmdcore.MCPTool(cmds.Status, nil).Description; got != specTool(t, "status")["description"] || got != c["description"] {
		t.Errorf("tool description %q", got)
	}
	if cmds.Status.Group != meta["x-group"] {
		t.Errorf("group %q, spec %v", cmds.Status.Group, meta["x-group"])
	}
	// the one parameter is detail, which the tool takes because status has a fuller answer
	sp := specTool(t, "status")["params"].([]any)
	if len(sp) != 1 || sp[0].(map[string]any)["name"] != cliframe.DetailParam || sp[0].(map[string]any)["description"] != cmdcore.DetailParamDescription {
		t.Errorf("spec params %v", sp)
	}
	tp := cmdcore.MCPTool(cmds.Status, nil).Schema["properties"].(map[string]any)
	if d, _ := tp[cliframe.DetailParam].(map[string]any); len(tp) != 1 || d["type"] != "boolean" || d["description"] != sp[0].(map[string]any)["description"] {
		t.Errorf("status tool params: %v", tp)
	}
	// the object
	st := runStatusObject(t, report("acme.demo.bob", true, ok("config", ""), ok("creds", ""), ok("server", "tls://myserver:4222"), ok("sign-in", "")))
	if !sameJSON(t, st, string(mustJSON(meta["x-json"]))) || !sameJSON(t, st, string(mustJSON(specTool(t, "status")["structured"]))) {
		t.Errorf("object %s, spec %v", st, meta["x-json"])
	}
	// the fuller object contains the usual one, and is the specification's
	inSession := func() *fakeHealth {
		f := report("acme.demo.bob", true, ok("config", ""), ok("creds", ""), ok("server", "tls://myserver:4222"), ok("sign-in", ""))
		none := 0
		f.rep.Session = &cmds.SessionState{HoldsEndpoint: true, Hooks: cmds.HooksRan, Storage: cmds.StorageOK, ChannelWrites: &none}
		return f
	}
	if _, js, _ := runStatus(inSession(), cliframe.Global{JSON: true, Detail: true}); !sameJSON(t, js+"\n", string(mustJSON(specTool(t, "status")["structured_detail"]))) || !sameJSON(t, js+"\n", string(mustJSON(meta["x-json-detail"]))) {
		t.Errorf("fuller object %s", js)
	}
	fails := map[string]*fakeHealth{
		"Not working": report("acme.demo.bob", false, ok("config", ""), ok("creds", ""), ok("server", "tls://myserver:4222"),
			cmds.HealthCheck{Name: "sign-in", State: cmds.CheckFail, Detail: "the server refused these credentials", Reason: "the server refused its credentials", Code: cmds.CodeCredsRefused}),
		"The server does not answer": report("acme.demo.bob", false, ok("config", ""), ok("creds", ""),
			cmds.HealthCheck{Name: "server", State: cmds.CheckFail, Detail: "the server did not answer: tls://myserver:4222"}),
		"After the endpoint was deleted, on the machine that deleted it": report("acme.demo.bob", false, ok("config", ""),
			cmds.HealthCheck{Name: "creds", State: cmds.CheckFail, Detail: cmds.ReasonEndpointDeleted, Fix: cmds.EndpointDeletedFix, Code: cmds.CodeEndpointDeleted}),
		"In a session, when another session holds this endpoint": leaseReport(cmds.LeaseOther, ""),
		"In a session that a newer session replaced":             leaseReport(cmds.LeaseLost, ""),
		"In a session that could not take the endpoint":          leaseReport(cmds.LeaseFailed, "the server did not answer: tls://myserver:4222"),
	}
	for _, x := range meta["x-output"].([]any) {
		oc := x.(map[string]any)
		text := oc["text"].(string)
		var code int
		var out, errs string
		switch oc["case"] {
		case "Working, nothing holding it open":
			code, out, errs = runStatus(report("acme.demo.bob", false, ok("config", ""), ok("sign-in", "")), cliframe.Global{})
		case "Just after a session starts, before it has registered":
			f := report("acme.demo.bob", false, ok("config", ""), ok("sign-in", ""))
			f.rep.Starting = true
			code, out, errs = runStatus(f, cliframe.Global{})
		case "Working, an agent session is holding it open":
			code, out, errs = runStatus(report("acme.demo.bob", true, ok("config", ""), ok("sign-in", "")), cliframe.Global{})
		case "Inside a session whose hooks have delivered mail":
			f := inSession()
			f.rep.Session.MainHook = true
			code, out, errs = runStatus(f, cliframe.Global{})
		case "Inside a session whose hooks are not delivering mail":
			f := inSession()
			f.rep.Session.Hooks = cmds.HooksSuspected
			code, out, errs = runStatus(f, cliframe.Global{})
		case "With --detail, inside a session":
			code, out, errs = runStatus(inSession(), cliframe.Global{Detail: true})
		case "With --detail, inside a session, after a wake that no hook has followed":
			f := inSession()
			n, last, note := 1, "2026-12-21T20:28:41Z", cmds.ChannelNoteNoHook
			f.rep.Session.Hooks = cmds.HooksNotRun
			f.rep.Session.ChannelWrites, f.rep.Session.LastChannelWrite, f.rep.Session.ChannelNote = &n, &last, &note
			code, out, errs = runStatus(f, cliframe.Global{Detail: true})
		case "With --detail, inside a session, after the connection has run an hour":
			f := inSession()
			f.rep.Session.Traffic = &cmds.TrafficState{LastHour: cmds.TrafficCount{InMsgs: 1554, OutMsgs: 1554, InBytes: 795000, OutBytes: 145000}, WindowS: 3600, BytesAreMessagesOnly: true}
			code, out, errs = runStatus(f, cliframe.Global{Detail: true})
		case "With --detail, at a shell with no session":
			code, out, errs = runStatus(report("acme.demo.bob", false, ok("config", ""), ok("sign-in", "")), cliframe.Global{Detail: true})
		case "With --detail, one class refused", "With --detail, several classes refused":
			f := inSession()
			f.rep.Refused = cmds.RefusedCounts{Total: 1, ByClass: map[string]int{"time not in UTC": 1}}
			if oc["case"] == "With --detail, several classes refused" {
				f.rep.Refused = cmds.RefusedCounts{Total: 4, ByClass: map[string]int{"two sender headers": 1, "not verified": 2, "time not in UTC": 1}}
			}
			code, out, errs = runStatus(f, cliframe.Global{Detail: true})
		case "With more to say":
			f := report("acme.demo.bob", false, ok("config", ""), ok("sign-in", ""))
			age := int64(7200)
			f.rep.Notes = []cmds.Note{
				{Note: cmds.NoteRefused, Count: 3, NotVerified: 2, Malformed: 1, NewestSeconds: &age, ByClass: map[string]int{"not verified": 2, "time not in UTC": 1}},
				{Note: cmds.NoteWaiting, Count: 22, OldestSeconds: &age},
				{Note: cmds.NoteInboxFull, Percent: 94},
				{Note: cmds.NoteLost, AtLeast: 9, New: 4},
			}
			code, out, errs = runStatus(f, cliframe.Global{})
		case "With --detail, more to say":
			f := report("acme.demo.bob", false, ok("config", ""), ok("sign-in", ""))
			age := int64(7200)
			f.rep.Refused = cmds.RefusedCounts{Total: 1, ByClass: map[string]int{"not verified": 1}}
			f.rep.Notes = []cmds.Note{{Note: cmds.NoteWaiting, Count: 22, OldestSeconds: &age}, {Note: cmds.NoteLost, AtLeast: 4}}
			code, out, errs = runStatus(f, cliframe.Global{Detail: true})
		case "With --detail, while the stored-mail check is skipped":
			f := inSession()
			f.rep.StoredSkipDir = "~/.local/state/mash/acme.demo.bob"
			code, out, errs = runStatus(f, cliframe.Global{Detail: true})
		case "In a session that cannot store arriving mail on this machine":
			held := &fakeHealth{rep: cmds.HealthReport{Endpoint: "acme.demo.bob", MailHeld: true, Checks: []cmds.HealthCheck{ok("config", ""), ok("sign-in", "")}}}
			code, out, errs = runStatus(held, cliframe.Global{})
		case "In a session whose credentials file now holds another key":
			f := inSession()
			f.rep.Restart = cmds.ReasonNewCredentials
			code, out, errs = runStatus(f, cliframe.Global{})
		case "In a session whose connection was closed for good":
			f := inSession()
			f.rep.Restart = cmds.ReasonConnectionClosed
			code, out, errs = runStatus(f, cliframe.Global{})
		case "While stored mail is checked before delivery":
			f := inSession()
			f.rep.StoredScan = true
			code, out, errs = runStatus(f, cliframe.Global{})
		case "No endpoint chosen and several installed":
			// the specification's own text for addresses in order, then the hint when they come in no particular order (below)
			code, out, errs = runStatus(&fakeHealth{err: &config.SeveralEndpointsError{Addresses: []string{"acme.demo.alice", "acme.demo.bob"}}}, cliframe.Global{})
			if code != 2 || out != "" || errs != text+"\n" || code != int(oc["exit"].(float64)) {
				t.Errorf("%s: %d %q %q, spec %q", oc["case"], code, out, errs, text)
			}
			_, _, errs = runStatus(&fakeHealth{err: &config.SeveralEndpointsError{Addresses: []string{"acme.demo.bob", "acme.demo.alice"}}}, cliframe.Global{})
			if !strings.HasSuffix(errs, "\nhint: mash status --endpoint acme.demo.alice\n") {
				t.Errorf("unsorted addresses: %q", errs)
			}
			continue
		case "With an experimental feature on":
			f := report("acme.demo.bob", false, ok("config", ""))
			f.rep.Features = []features.On{{Name: "events", Source: "MASH_FEATURES"}}
			code, out, errs = runStatus(f, cliframe.Global{})
			if code != 0 || out != text+"\n" || errs != "" {
				t.Errorf("%s: %d %q %q, spec %q", oc["case"], code, out, errs, text)
			}
			continue
		case "No endpoint installed":
			code, out, errs = runStatus(&fakeHealth{err: cmds.ErrNoEndpointInstalled}, cliframe.Global{})
			if code != 1 || out != "" || errs != text+"\n" || code != int(oc["exit"].(float64)) {
				t.Errorf("%s: %d %q %q, spec %q", oc["case"], code, out, errs, text)
			}
			continue
		case "As an MCP tool in a session with no endpoint named":
			// exit 1, so an error result: the text block is the line, then the hint on the next line
			rep := noSessionEndpoint()
			reg := cmdcore.NewRegistry(healthEnv(rep), cmdcore.Register(cmds.Status))
			e, _ := reg.Lookup("status")
			_, _, err := e.Tool(reg.Env).CallStructured(context.Background(), nil)
			se, isRes := err.(interface{ Structured() any })
			if err == nil || !isRes || err.Error() != text {
				t.Fatalf("%s: %v, spec %q", oc["case"], err, text)
			}
			structured := se.Structured()
			if b, _ := json.Marshal(structured); string(b) != `{"endpoint":null,"ready":false,"online":false,"reason":"no endpoint is chosen for this session"}` {
				t.Errorf("%s: structured %s", oc["case"], b)
			}
			continue
		default:
			f, found := fails[oc["case"].(string)]
			if !found {
				t.Errorf("unknown spec case %v", oc["case"])
				continue
			}
			code, out, errs = runStatus(f, cliframe.Global{})
		}
		stdout, hint, _ := strings.Cut(text, "\nhint: ")
		wantErrs := ""
		if hint != "" {
			wantErrs = "hint: " + hint + "\n"
		}
		if out != stdout+"\n" || errs != wantErrs || code != int(oc["exit"].(float64)) {
			t.Errorf("%s: %d %q %q, spec %q (exit %v)", oc["case"], code, out, errs, text, oc["exit"])
		}
	}
}

func runStatusObject(t *testing.T, f *fakeHealth) string {
	t.Helper()
	code, out, _ := runStatus(f, cliframe.Global{JSON: true})
	if code != 0 {
		t.Fatalf("exit %d", code)
	}
	return out
}

func TestStatusStates(t *testing.T) {
	// not ready, with each failing row; the first one that fails gives the reason; the refused row never does
	f := report("a.b.c", true, ok("config", ""),
		cmds.HealthCheck{Name: "creds", State: cmds.CheckFail, Detail: "the creds file is missing: /x"},
		cmds.HealthCheck{Name: "server", State: cmds.CheckFail, Detail: "the server did not answer: tls://h:1"})
	code, out, errs := runStatus(f, cliframe.Global{})
	if code != 1 || out != "a.b.c: not ready: the creds file is missing: /x\n" || errs != "hint: mash doctor\n" {
		t.Errorf("%d %q %q", code, out, errs)
	}
	code, out, _ = runStatus(f, cliframe.Global{JSON: true})
	if code != 1 || out != `{"endpoint":"a.b.c","ready":false,"online":false,"reason":"the creds file is missing: /x","features":[]}`+"\n" {
		t.Errorf("json: %d %q", code, out)
	}
	// warnings and the refused row do not make it not ready
	code, out, errs = runStatus(report("a.b.c", true, ok("config", ""), cmds.HealthCheck{Name: "server", State: cmds.CheckWarn, Detail: "plain"},
		cmds.HealthCheck{Name: "refused", State: cmds.CheckFail, Detail: "x"}), cliframe.Global{})
	if code != 0 || out != "a.b.c: ready, online\n" || errs != "" {
		t.Errorf("warn: %d %q %q", code, out, errs)
	}
	// a session with no endpoint named: its own line and hint, the endpoint is null
	code, out, errs = runStatus(noSessionEndpoint(), cliframe.Global{})
	if code != 1 || out != "No endpoint is chosen for this session.\n" || errs != "hint: start the session with MASH_ENDPOINT=<address>\n" {
		t.Errorf("no endpoint: %d %q %q", code, out, errs)
	}
	// any other row that fails with no endpoint (a config that does not load): named "mash"
	code, out, errs = runStatus(report("", false, cmds.HealthCheck{Name: "config", State: cmds.CheckFail, Detail: "config.json is not valid"}), cliframe.Global{})
	if code != 1 || out != "mash: not ready: config.json is not valid\n" || errs != "hint: mash doctor\n" {
		t.Errorf("no endpoint, bad config: %d %q %q", code, out, errs)
	}
	_, out, _ = runStatus(report("", false, cmds.HealthCheck{Name: "config", State: cmds.CheckFail, Detail: "d"}), cliframe.Global{JSON: true})
	if out != `{"endpoint":null,"ready":false,"online":false,"reason":"d","features":[]}`+"\n" {
		t.Errorf("no endpoint json: %q", out)
	}
	// a control character in a recorded name or reason does not reach the terminal
	_, out, _ = runStatus(report("a.b.c", false, cmds.HealthCheck{Name: "creds", State: cmds.CheckFail, Detail: "bad\x1b[31m"}), cliframe.Global{})
	if strings.ContainsRune(out, 0x1b) {
		t.Errorf("raw escape in %q", out)
	}
}

func TestStatusAndDoctorErrors(t *testing.T) {
	for _, cmd := range []string{"status", "doctor"} {
		run := map[string]func(any, cliframe.Global, ...string) (int, string, string){"status": runStatus, "doctor": runDoctor}[cmd]
		if code, out, errs := run(&fakeHealth{err: errors.New("boom")}, cliframe.Global{}); code != 1 || out != "" || errs != "error: boom\n" {
			t.Errorf("%s error: %d %q %q", cmd, code, out, errs)
		}
		if code, _, errs := run(allWell(), cliframe.Global{}, "extra"); code != 2 || !strings.HasSuffix(errs, "\nhint: mash "+cmd+" --help\n") {
			t.Errorf("%s extra: %d %q", cmd, code, errs)
		}
		if code, _, _ := run(nil, cliframe.Global{}); code != 1 {
			t.Errorf("%s no service: %d", cmd, code)
		}
		// --json of a several-installed error is the error object, exit 2
		code, out, errs := run(&fakeHealth{err: &config.SeveralEndpointsError{Addresses: []string{"a.b.c", "a.b.d"}}}, cliframe.Global{JSON: true})
		if code != 2 || errs != "" || out != `{"error":"more than one endpoint is installed here: a.b.c, a.b.d","hint":"mash `+cmd+` --endpoint a.b.c"}`+"\n" {
			t.Errorf("%s several, json: %d %q %q", cmd, code, out, errs)
		}
	}
}

// withClaude puts the claude row right after config: every doctor report has it (the command adds it) and the spec shows it.
func withClaude(f *fakeHealth, row cmds.HealthCheck) *fakeHealth {
	f.rep.Checks = append(f.rep.Checks[:1:1], append([]cmds.HealthCheck{row}, f.rep.Checks[1:]...)...)
	return f
}

// reportOfSpecText is the report a doctor case's text shows: a row per line (name in 10 columns, state in 6, then the
// detail), and the hint line, if any, as the fix of the first problem.
func reportOfSpecText(t *testing.T, text string) *fakeHealth {
	t.Helper()
	body, hint, _ := strings.Cut(text, "\nhint: ")
	body, _, _ = strings.Cut(body, "\n\n")
	states := map[string]string{"ok": cmds.CheckOK, "warn": cmds.CheckWarn, "FAIL": cmds.CheckFail, "skip": cmds.CheckSkip}
	var rows []cmds.HealthCheck
	for _, l := range strings.Split(body, "\n") {
		if len(l) < 16 {
			l += strings.Repeat(" ", 16-len(l))
		}
		st, ok := states[strings.TrimSpace(l[10:16])]
		if !ok {
			t.Fatalf("row %q has no state", l)
		}
		c := cmds.HealthCheck{Name: strings.TrimSpace(l[:10]), State: st, Detail: strings.TrimSpace(l[16:])}
		if st == cmds.CheckFail && hint != "" && !hintGiven(rows) {
			c.Fix = hint
		}
		rows = append(rows, c)
	}
	return report("acme.demo.bob", false, rows...)
}

func hintGiven(rows []cmds.HealthCheck) bool {
	for _, r := range rows {
		if r.Fix != "" {
			return true
		}
	}
	return false
}

// Every doctor case of the specification, word for word.
func TestDoctorMatchesSpec(t *testing.T) {
	c, meta := specCommand(t, "doctor")
	norm := func(s string) string { return strings.Join(strings.Fields(s), " ") }
	var o, e bytes.Buffer
	cmdcore.CLI(cmds.Doctor, nil)([]string{"--help"}, nil, &o, &e, cliframe.Global{})
	help := o.String()
	if !strings.Contains(norm(help), norm(c["description"].(string))) {
		t.Errorf("doctor --help lacks the spec's description")
	}
	for _, ex := range c["examples"].([]any) {
		if !strings.Contains(help, "\n  "+ex.(string)+"\n") {
			t.Errorf("doctor --help lacks the spec's example %q", ex)
		}
	}
	if got := cmdcore.MCPTool(cmds.Doctor, nil).Description; got != specTool(t, "doctor")["description"] || got != c["description"] {
		t.Errorf("tool description %q", got)
	}
	if cmds.Doctor.Group != meta["x-group"] {
		t.Errorf("group %q, spec %v", cmds.Doctor.Group, meta["x-group"])
	}
	props := cmdcore.Schema[cmds.DoctorParams]()["properties"].(map[string]any)
	sp := specTool(t, "doctor")["params"].([]any)
	if len(props) != 1 || len(sp) != 1 || props["strict"] == nil || sp[0].(map[string]any)["name"] != "strict" || sp[0].(map[string]any)["type"] != "boolean" {
		t.Errorf("doctor takes only strict: %v", props)
	}
	for _, x := range meta["x-output"].([]any) {
		oc := x.(map[string]any)
		var f *fakeHealth
		noClaude := cmds.HealthCheck{Name: "claude", State: cmds.CheckSkip, Detail: "no claude command found"}
		claudeOK := ok("claude", "2.1.320")
		switch oc["case"] {
		case "All well":
			f = withClaude(allWell(), claudeOK)
		case "A problem, with one hint":
			f = withClaude(refusedSignIn(), noClaude)
		case "Mail was refused":
			f = withClaude(refusedFour(), claudeOK)
		case "The stored-mail check was skipped":
			f = withSkip(withClaude(allWell(), claudeOK), "~/.local/state/mash/acme.demo.bob")
		case "Server not answering":
			f = withClaude(skippedAfterServer(), noClaude)
		case "Arriving mail cannot be stored here", "Another session holds the endpoint", "A newer session replaced this one",
			"The certificate is not trusted", "The server does not offer TLS", "The server address is not tls://",
			"A creds file is missing", "The server refused the credentials", "The creds file is not a creds file", "The creds file can be read by others":
			// the report the spec's text describes, row by row, with the hint as the fix of its first problem
			f = reportOfSpecText(t, oc["text"].(string))
		case "In a session with no endpoint chosen":
			// the doctor tool's answer; cmd/mash's serve tests hold the program to this text
			if oc["text"] != "No endpoint is chosen for this session." {
				t.Errorf("%s: %q", oc["case"], oc["text"])
			}
			continue
		case "--json: the one hint is a field":
			// the object is checked below against x-json, which is this text
			var a, b any
			if json.Unmarshal([]byte(oc["text"].(string)), &a) != nil || json.Unmarshal(mustJSON(meta["x-json"]), &b) != nil || !reflect.DeepEqual(a, b) {
				t.Errorf("%s: the case is not the spec's x-json", oc["case"])
			}
			continue
		case "At a shell, where there is no session to deliver to":
			_, out, _ := runDoctor(report("acme.demo.bob", false, ok("config", ""),
				cmds.HealthCheck{Name: "delivery", State: cmds.CheckSkip, Detail: "checked only inside a Claude Code session"}), cliframe.Global{})
			if !strings.Contains(out, oc["text"].(string)+"\n") {
				t.Errorf("%s: %q lacks %q", oc["case"], out, oc["text"])
			}
			continue
		case "In a session whose hooks have not delivered yet", "In a session whose hooks are failing":
			// the spec gives the delivery row alone: warn for hooks that have not run, FAIL for hooks that are failing
			state, detail, fix := cmds.CheckWarn, cmds.ReasonHooksNotRun, ""
			if oc["case"] == "In a session whose hooks are failing" {
				state, detail, fix = cmds.CheckFail, cmds.ReasonHooksFailing, cmds.HooksFailingFix
			}
			_, out, errs := runDoctor(report("acme.demo.bob", false, ok("config", ""),
				cmds.HealthCheck{Name: "delivery", State: state, Detail: detail, Fix: fix}), cliframe.Global{})
			// the spec's text carries the hint line, which the command line prints on standard error
			if hint, _, _ := strings.Cut(errs, "\n"); hint != "" {
				out += hint + "\n"
			}
			if !strings.Contains(out, oc["text"].(string)+"\n") {
				t.Errorf("%s: %q lacks %q", oc["case"], out, oc["text"])
			}
			continue
		case "While stored mail is checked before delivery":
			_, out, _ := runDoctor(report("acme.demo.bob", false, ok("config", ""),
				cmds.HealthCheck{Name: "delivery", State: cmds.CheckFail, Detail: cmds.ReasonStoredScan}), cliframe.Global{})
			if !strings.Contains(out, "delivery  FAIL  mail is waiting while stored mail is checked\n\n1 problem.\n") || oc["text"] != "delivery  FAIL  "+cmds.ReasonStoredScan+"\n\n1 problem." {
				t.Errorf("%s: %q, spec %q", oc["case"], out, oc["text"])
			}
			continue
		case "The endpoint was deleted, seen from another machine, with one hint", "The endpoint was deleted, on the machine that deleted it, with one hint":
			f = withClaude(deletedEndpoint(), noClaude)
			if oc["case"] == "The endpoint was deleted, on the machine that deleted it, with one hint" {
				f = withClaude(deletedOnThisMachine(), noClaude)
			}
			// the tool says the same words, as an error result carrying the report
			mcp := ""
			for _, m := range specTool(t, "doctor")["errors"].([]any) {
				if m.(map[string]any)["case"] == oc["case"] {
					mcp, _ = m.(map[string]any)["text"].(string)
				}
			}
			if mcp != oc["text"] {
				t.Errorf("%s: mcp spec text %q, cli spec text %q", oc["case"], mcp, oc["text"])
			}
		case "Several endpoints installed here and none chosen, all well", "Several endpoints installed here, one with a problem", "Several endpoints installed here, --json",
			"Several endpoints installed here, none failed, some checks skipped":
			// made by the command from every installed endpoint (cmd/mash/doctor_several_test.go), not by one report
			continue
		case "Claude Code is recent enough", "Claude Code is too old", "Claude Code is newer than tested", "No claude command", "The version of claude is unreadable":
			// the claude row is made by the command (cmd/mash/claudecheck_test.go), not by the report this package renders
			continue
		case "At a shell, when the state folder cannot be created", "At a shell, with no spool setting, when the state folder cannot be created":
			// the row is made by the command from the folder on disk (cmd/mash/status_shell_folder_test.go), not by this package
			continue
		case "Started by the plugin, running its own mash", "Started by the plugin, running the mash from PATH", "The plugin's own mash runs, and the mash on PATH differs":
			// the launcher row is made by the command (cmd/mash/launchercheck_test.go), not by the report this package renders
			continue
		default:
			t.Errorf("unknown spec case %v", oc["case"])
			continue
		}
		stdout, hint, _ := strings.Cut(oc["text"].(string), "\nhint: ")
		wantErrs := ""
		if hint != "" {
			wantErrs = "hint: " + hint + "\n"
		}
		code, out, errs := runDoctor(f, cliframe.Global{})
		if out != stdout+"\n" || errs != wantErrs || code != int(oc["exit"].(float64)) {
			t.Errorf("%s: %d %q %q\nspec %q", oc["case"], code, out, errs, oc["text"])
		}
	}
	// the object: the spec's x-json lists every row, each with the four keys
	_, out, _ := runDoctor(withClaude(refusedSignIn(), ok("claude", "2.1.320")), cliframe.Global{JSON: true})
	var got, spec struct {
		Endpoint string
		Problems int
		Warnings int
		Checks   []map[string]any
		Refused  int
		ByClass  map[string]int `json:"refused_by_class"`
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(mustJSON(meta["x-json"]), &spec); err != nil {
		t.Fatal(err)
	}
	if got.Endpoint != spec.Endpoint || got.Problems != spec.Problems || got.Warnings != spec.Warnings || !reflect.DeepEqual(got.Checks, spec.Checks) ||
		got.Refused != spec.Refused || !reflect.DeepEqual(got.ByClass, spec.ByClass) {
		t.Errorf("object %s, spec x-json %v", out, meta["x-json"])
	}
	// skipped rows are in the object with state skip and the detail, and are neither a problem nor a warning
	_, sk, _ := runDoctor(skippedAfterServer(), cliframe.Global{JSON: true})
	if !strings.Contains(sk, `"problems":1,"warnings":0`) || !strings.Contains(sk, `{"name":"sign-in","state":"skip","detail":"needs the server","fix":null}`) ||
		!strings.Contains(sk, `{"name":"refused","state":"ok","detail":"no mail was refused","fix":null}`) {
		t.Errorf("skipped rows: %s", sk)
	}
	if !sameJSON(t, string(mustJSON(meta["x-json"])), string(mustJSON(specTool(t, "doctor")["structured"]))) {
		t.Error("spec/mash.json x-json and spec/mash-mcp.json structured differ")
	}
	if !reflect.DeepEqual(orderedKeys(t, []byte(out)), []string{"endpoint", "problems", "warnings", "checks", "refused", "refused_by_class", "hint"}) {
		t.Errorf("key order %v", orderedKeys(t, []byte(out)))
	}
	// every row has the four keys; null where nothing is said
	if !strings.Contains(out, `{"name":"config","state":"ok","detail":null,"fix":null}`) || !strings.Contains(out, `{"name":"server","state":"ok","detail":"tls://myserver:4222","fix":null}`) {
		t.Errorf("rows: %s", out)
	}
}

// A session that names no endpoint: doctor says so in the one line, with the fix as its hint, and the object lists every row.
func TestDoctorNoSessionEndpoint(t *testing.T) {
	code, out, errs := runDoctor(noSessionEndpoint(), cliframe.Global{})
	if code != 1 || out != "No endpoint is chosen for this session.\n" || errs != "hint: start the session with MASH_ENDPOINT=<address>\n" {
		t.Errorf("%d %q %q", code, out, errs)
	}
	_, out, _ = runDoctor(noSessionEndpoint(), cliframe.Global{JSON: true})
	if !strings.HasPrefix(out, `{"endpoint":null,"problems":1,"warnings":0,"checks":[{"name":"config","state":"fail",`) || strings.Count(out, `"name"`) != 6 {
		t.Errorf("object %s", out)
	}
	if code, out, errs := runDoctor(&fakeHealth{err: cmds.ErrNoEndpointInstalled}, cliframe.Global{}); code != 1 || out != "" ||
		errs != "error: no endpoint is installed here (set mash up with the setup skill: see the quick start)\n" {
		t.Errorf("none installed: %d %q %q", code, out, errs)
	}
	if code, out, errs := runDoctor(&fakeHealth{err: cmds.ErrNoEndpointInstalled}, cliframe.Global{JSON: true}); code != 1 || errs != "" ||
		out != `{"error":"no endpoint is installed here (set mash up with the setup skill: see the quick start)"}`+"\n" {
		t.Errorf("none installed, json: %d %q %q", code, out, errs)
	}
}

// What the command is called with is the caller's context, so a cancelled call stops what the checks wait on.
type ctxHealth struct{ got context.Context }

func (c *ctxHealth) Health(ctx context.Context) (cmds.HealthReport, error) {
	c.got = ctx
	return cmds.HealthReport{}, ctx.Err()
}

func TestStatusAndDoctorPassTheCallersContext(t *testing.T) {
	type key struct{}
	for _, name := range []string{"status", "doctor"} {
		f := &ctxHealth{}
		reg := cmdcore.NewRegistry(healthEnv(f), cmdcore.Register(cmds.Status), cmdcore.Register(cmds.Doctor))
		e, _ := reg.Lookup(name)
		ctx, cancel := context.WithCancel(context.WithValue(context.Background(), key{}, 1))
		cancel()
		if _, _, err := e.Tool(reg.Env).CallStructured(ctx, nil); err == nil {
			t.Errorf("%s: a cancelled call answered", name)
		}
		if f.got == nil || f.got.Value(key{}) != 1 || f.got.Err() == nil {
			t.Errorf("%s: the service got a context that is not the caller's: %v", name, f.got)
		}
	}
}

func TestDoctorSummaryAndHint(t *testing.T) {
	warn := cmds.HealthCheck{Name: "delivery", State: cmds.CheckWarn, Detail: "hooks have not run in this session yet"}
	fail := func(fix string) cmds.HealthCheck {
		return cmds.HealthCheck{Name: "creds", State: cmds.CheckFail, Detail: "the creds file is missing: /x", Fix: fix}
	}
	for _, tc := range []struct {
		name    string
		checks  []cmds.HealthCheck
		summary string
		code    int
		hint    string
	}{
		{"warnings only", []cmds.HealthCheck{ok("config", ""), warn}, "1 warning.", 0, ""},
		{"two warnings", []cmds.HealthCheck{warn, warn}, "2 warnings.", 0, ""},
		{"two problems", []cmds.HealthCheck{fail(""), fail("")}, "2 problems.", 1, ""},
		{"two problems and warnings", []cmds.HealthCheck{fail(""), fail(""), warn, warn}, "2 problems, 2 warnings.", 1, ""},
		{"a command", []cmds.HealthCheck{fail("mash join <file>")}, "1 problem.", 1, "mash join <file>"},
		{"a command is given as it is", []cmds.HealthCheck{fail("mashctl endpoint reissue a.b.c")}, "1 problem.", 1, "mashctl endpoint reissue a.b.c"},
		{"a check is never a hint", []cmds.HealthCheck{fail("mash doctor")}, "1 problem.", 1, ""},
		{"the first problem only", []cmds.HealthCheck{fail(""), fail("mash join <file>"), fail("mash x")}, "3 problems.", 1, ""},
		{"the first problem's command, not a later one's", []cmds.HealthCheck{fail("mash join <file>"), fail("mash x")}, "2 problems.", 1, "mash join <file>"},
		{"a skip is neither a problem nor a warning", []cmds.HealthCheck{fail("mash join <file>"), skip("sign-in", "creds"), skip("refused", "creds")}, "1 problem.", 1, "mash join <file>"},
		{"a warning with a command gives the hint", []cmds.HealthCheck{{Name: "refused", State: cmds.CheckWarn, Detail: "w", Fix: "mash y"}}, "1 warning.", 0, "mash y"},
		{"warnings with no command give none", []cmds.HealthCheck{warn, warn}, "2 warnings.", 0, ""},
		{"the first warning that has a command", []cmds.HealthCheck{warn, {Name: "claude", State: cmds.CheckWarn, Detail: "w", Fix: "mash y"}, {Name: "x", State: cmds.CheckWarn, Detail: "w", Fix: "mash z"}}, "3 warnings.", 0, "mash y"},
		{"a check-only warning command is passed over", []cmds.HealthCheck{{Name: "claude", State: cmds.CheckWarn, Detail: "w", Fix: "mash doctor"}, {Name: "x", State: cmds.CheckWarn, Detail: "w", Fix: "mash z"}}, "2 warnings.", 0, "mash z"},
		{"warnings then a problem with no command give none", []cmds.HealthCheck{{Name: "claude", State: cmds.CheckWarn, Detail: "w", Fix: "mash y"}, fail("")}, "1 problem, 1 warning.", 1, ""},
		{"a problem outranks an earlier warning", []cmds.HealthCheck{{Name: "refused", State: cmds.CheckWarn, Detail: "w", Fix: "mash y"}, fail("mash join <file>")}, "1 problem, 1 warning.", 1, "mash join <file>"},
	} {
		code, out, errs := runDoctor(report("a.b.c", false, tc.checks...), cliframe.Global{})
		if !strings.HasSuffix(out, "\n\n"+tc.summary+"\n") || code != tc.code {
			t.Errorf("%s: %d %q", tc.name, code, out)
		}
		want := ""
		if tc.hint != "" {
			want = "hint: " + tc.hint + "\n"
		}
		if errs != want {
			t.Errorf("%s: stderr %q, want %q", tc.name, errs, want)
		}
		// --json carries the same one hint in its "hint" field, null when there is none, and lists every row
		_, js, _ := runDoctor(report("a.b.c", false, tc.checks...), cliframe.Global{JSON: true})
		wantJSON := `"hint":null}`
		if tc.hint != "" {
			wantJSON = `"hint":"` + tc.hint + `"}`
		}
		if !strings.HasSuffix(js, wantJSON+"\n") || strings.Count(js, `"name"`) != len(tc.checks) {
			t.Errorf("%s: json %s", tc.name, js)
		}
	}
	// the layout: name in 10 columns, state in 6, then the detail; no trailing spaces
	_, out, _ := runDoctor(report("a.b.c", false, ok("sign-in", ""), cmds.HealthCheck{Name: "server", State: cmds.CheckFail, Detail: "d"}), cliframe.Global{})
	if out != "sign-in   ok\nserver    FAIL  d\n\n1 problem.\n" {
		t.Errorf("layout %q", out)
	}
	// a skipped row with no failure is said in the count; a failure leaves the count as it was
	sk := cmds.HealthCheck{Name: "claude", State: cmds.CheckSkip, Detail: "no claude command found"}
	if code, out, _ := runDoctor(report("a.b.c", false, ok("sign-in", ""), sk, sk), cliframe.Global{}); code != 0 || !strings.HasSuffix(out, "\n\nNo problems. 2 checks were skipped.\n") {
		t.Errorf("skips: exit %d %q", code, out)
	}
	if _, out, _ := runDoctor(report("a.b.c", false, sk), cliframe.Global{}); !strings.HasSuffix(out, "\n\nNo problems. 1 check was skipped.\n") {
		t.Errorf("one skip: %q", out)
	}
	// no rows at all still says No problems.
	if _, out, _ := runDoctor(report("", false), cliframe.Global{}); out != "\nNo problems.\n" {
		t.Errorf("empty %q", out)
	}
}

// The doors agree: --json is the structured result, and the MCP text is the stdout followed by the stderr hint.
func TestStatusAndDoctorDoorsAgree(t *testing.T) {
	for _, tc := range []struct {
		name string
		cmd  string
		f    *fakeHealth
	}{
		{"status ready", "status", allWell()},
		{"status online", "status", &fakeHealth{rep: cmds.HealthReport{Endpoint: "a.b.c", Online: true, Checks: allWell().rep.Checks}}},
		{"status not ready", "status", refusedSignIn()},
		{"doctor well", "doctor", allWell()},
		{"doctor problem", "doctor", refusedSignIn()},
		{"doctor no endpoint", "doctor", noSessionEndpoint()},
		{"status no endpoint", "status", noSessionEndpoint()},
		{"doctor skipped rows", "doctor", skippedAfterServer()},
		{"doctor deleted", "doctor", deletedEndpoint()},
		{"doctor delivery fail", "doctor", report("a.b.c", false, ok("config", ""), cmds.HealthCheck{Name: "delivery", State: cmds.CheckFail, Detail: cmds.ReasonMailHeld + ": ~/.local/state/mash/a.b.c"})},
		{"status mail held", "status", &fakeHealth{rep: cmds.HealthReport{Endpoint: "a.b.c", MailHeld: true, Checks: allWell().rep.Checks}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reg := cmdcore.NewRegistry(healthEnv(tc.f), cmdcore.Register(cmds.Status), cmdcore.Register(cmds.Doctor))
			var jo, jerr, to, terr bytes.Buffer
			jcode := reg.RunCLI(tc.cmd, nil, strings.NewReader(""), &jo, &jerr, cliframe.Global{JSON: true})
			tcode := reg.RunCLI(tc.cmd, nil, strings.NewReader(""), &to, &terr, cliframe.Global{})
			if jcode != tcode || jerr.Len() != 0 {
				t.Errorf("exit %d and %d, stderr with --json %q", jcode, tcode, jerr.String())
			}
			e, _ := reg.Lookup(tc.cmd)
			text, structured, err := e.Tool(reg.Env).CallStructured(context.Background(), nil)
			// a result that exits nonzero is a report marked an error: its text and structured result are the same
			if (err != nil) != (tcode != 0) {
				t.Fatalf("tool error %v, exit %d", err, tcode)
			}
			if err != nil {
				se, ok := err.(interface{ Structured() any })
				if !ok {
					t.Fatalf("tool error %v is not a report", err)
				}
				text, structured = err.Error(), se.Structured()
			}
			b, _ := json.Marshal(structured)
			if !sameJSON(t, string(b), jo.String()) {
				t.Errorf("structured %s, --json %s", b, jo.String())
			}
			want := strings.TrimSuffix(to.String(), "\n")
			if terr.Len() > 0 {
				want += "\n" + strings.TrimSuffix(terr.String(), "\n")
			}
			if text != want {
				t.Errorf("mcp text %q, cli %q", text, want)
			}
		})
	}
}

// A held folder: the delivery row is a problem with the path under the detail column; status says not ready, in the spec's words.
func TestDoctorDeliveryFailIsAProblem(t *testing.T) {
	f := report("acme.demo.bob", false, ok("sign-in", ""),
		cmds.HealthCheck{Name: "delivery", State: cmds.CheckFail, Detail: cmds.ReasonMailHeld + ": ~/.local/state/mash/acme.demo.bob"})
	code, out, errs := runDoctor(f, cliframe.Global{})
	want := "sign-in   ok\ndelivery  FAIL  mail is held: its folder cannot be written:\n                ~/.local/state/mash/acme.demo.bob\n\n1 problem.\n"
	if code != 1 || out != want || errs != "" {
		t.Errorf("%d %q %q", code, out, errs)
	}
	if strings.Contains(out, "spool") {
		t.Errorf("the word spool in %q", out)
	}
}

// A session that could not take its endpoint says why on the next line; the cause is in the JSON reason after a colon.
func TestStatusAndDoctorCouldNotTake(t *testing.T) {
	f := leaseReport(cmds.LeaseFailed, "the server did not answer: tls://myserver:4222")
	_, out, _ := runStatus(f, cliframe.Global{JSON: true})
	if out != `{"endpoint":"acme.demo.bob","ready":false,"online":false,"reason":"this session could not take this endpoint: the server did not answer: tls://myserver:4222","features":[]}`+"\n" {
		t.Errorf("status json: %s", out)
	}
	for _, c := range []struct{ lease, reason string }{{cmds.LeaseOther, "another session holds this endpoint"}, {cmds.LeaseLost, "this session lost this endpoint to a newer one"}} {
		_, out, _ = runStatus(leaseReport(c.lease, ""), cliframe.Global{JSON: true})
		if !strings.Contains(out, `"ready":false,"online":false,"reason":"`+c.reason+`"`) {
			t.Errorf("%s: %s", c.lease, out)
		}
	}
	_, out, _ = runDoctor(&fakeHealth{rep: cmds.HealthReport{Endpoint: "acme.demo.bob", Checks: []cmds.HealthCheck{ok("config", ""),
		{Name: "delivery", State: cmds.CheckFail, Detail: cmds.ReasonCouldNotTake + ": the server did not answer: tls://myserver:4222"}}}}, cliframe.Global{})
	if !strings.Contains(out, "delivery  FAIL  this session could not take this endpoint:\n                the server did not answer: tls://myserver:4222\n") {
		t.Errorf("doctor: %q", out)
	}
}

func TestDoctorStrict(t *testing.T) {
	warn := cmds.HealthCheck{Name: "delivery", State: cmds.CheckWarn, Detail: "hooks have not run in this session yet"}
	for _, tc := range []struct {
		args []string
		code int
	}{{nil, 0}, {[]string{"--strict"}, 1}} {
		code, out, _ := runDoctor(report("a.b.c", false, ok("config", ""), warn), cliframe.Global{}, tc.args...)
		if code != tc.code || !strings.HasSuffix(out, "\n\n1 warning.\n") {
			t.Errorf("%v: %d %q", tc.args, code, out)
		}
	}
	if code, _, _ := runDoctor(report("a.b.c", false, ok("config", "")), cliframe.Global{}, "--strict"); code != 0 {
		t.Errorf("--strict with nothing wrong: %d", code)
	}
}

// A strict doctor with only a warning is an error result in a tool, with the report and the structured result kept; without
// strict the same report is a normal result.
func TestDoctorToolStrictMarksTheResultAnError(t *testing.T) {
	warn := cmds.HealthCheck{Name: "delivery", State: cmds.CheckWarn, Detail: "hooks have not run in this session yet"}
	reg := cmdcore.NewRegistry(healthEnv(report("a.b.c", false, ok("config", ""), warn)), cmdcore.Register(cmds.Doctor))
	e, _ := reg.Lookup("doctor")
	tool := e.Tool(reg.Env)
	text, structured, err := tool.CallStructured(context.Background(), json.RawMessage(`{}`))
	if err != nil || structured == nil || !strings.Contains(text, "1 warning.") {
		t.Fatalf("without strict: %q %v %v", text, structured, err)
	}
	_, _, err = tool.CallStructured(context.Background(), json.RawMessage(`{"strict":true}`))
	se, ok := err.(interface{ Structured() any })
	if err == nil || !ok {
		t.Fatalf("strict with a warning is an error result, got %v", err)
	}
	if !strings.HasSuffix(err.Error(), "1 warning.") || strings.HasPrefix(err.Error(), "error:") { // this warning has no command, so no hint
		t.Errorf("the report is kept as it is: %q", err.Error())
	}
	b, _ := json.Marshal(se.Structured())
	if !strings.Contains(string(b), `"warnings":1`) {
		t.Errorf("structured %s", b)
	}
	if _, _, err := tool.CallStructured(context.Background(), json.RawMessage(`{"strict":false}`)); err != nil {
		t.Errorf("strict false: %v", err)
	}
}

func TestStatusDetailReasonCode(t *testing.T) {
	f := report("acme.demo.bob", false, ok("config", ""), ok("creds", ""), ok("server", "tls://myserver:4222"),
		cmds.HealthCheck{Name: "sign-in", State: cmds.CheckFail, Detail: "the server refused these credentials", Reason: "the server refused its credentials", Code: cmds.CodeCredsRefused})
	_, js, _ := runStatus(f, cliframe.Global{JSON: true, Detail: true})
	if !strings.Contains(js, `"reason_code":"creds_refused"`) || !strings.Contains(js, `"session":null`) {
		t.Errorf("%s", js)
	}
	if _, usual, _ := runStatus(f, cliframe.Global{JSON: true}); strings.Contains(usual, "reason_code") {
		t.Errorf("usual object has reason_code: %s", usual)
	}
	lr := leaseReport(cmds.LeaseLost, "")
	if _, js, _ = runStatus(lr, cliframe.Global{JSON: true, Detail: true}); !strings.Contains(js, `"reason_code":"endpoint_lost"`) {
		t.Errorf("%s", js)
	}
}

// #2110: a session that took its endpoint moments ago is "starting", not "offline"; the usual object is unchanged and
// --detail --json adds starting. Online wins over starting, and a not-ready answer is never starting.
func TestStatusStarting(t *testing.T) {
	f := allWell()
	f.rep.Starting = true
	code, out, _ := runStatus(f, cliframe.Global{})
	if code != 0 || out != "acme.demo.bob: ready, starting; online by itself in a few seconds\n" {
		t.Errorf("text: %d %q", code, out)
	}
	for _, l := range strings.Split(out, "\n") {
		if len(l) >= 80 {
			t.Errorf("line of %d columns: %q", len(l), l)
		}
	}
	if _, js, _ := runStatus(f, cliframe.Global{JSON: true}); js != `{"endpoint":"acme.demo.bob","ready":true,"online":false,"reason":null,"features":[]}`+"\n" {
		t.Errorf("usual object: %s", js)
	}
	if _, js, _ := runStatus(f, cliframe.Global{JSON: true, Detail: true}); !strings.Contains(js, `"online":false,"starting":true,"reason":null`) {
		t.Errorf("detail object: %s", js)
	}
	f.rep.Online = true
	if _, out, _ := runStatus(f, cliframe.Global{}); out != "acme.demo.bob: ready, online\n" {
		t.Errorf("online: %q", out)
	}
	bad := refusedSignIn()
	bad.rep.Starting = true
	if _, out, _ := runStatus(bad, cliframe.Global{}); strings.Contains(out, "starting") {
		t.Errorf("not ready said starting: %q", out)
	}
}

// claudeHealth is a health service that can also check claude; calls counts how often it was asked.
type claudeHealth struct {
	*fakeHealth
	calls int
}

func (c *claudeHealth) ClaudeCheck(context.Context) cmds.HealthCheck {
	c.calls++
	return cmds.HealthCheck{Name: cmds.CheckClaude, State: cmds.CheckWarn, Detail: "9.0.0 is above the tested 2.1"}
}

// Only doctor asks for the claude row, and it sits right after config; status (the command line and the tool) never asks.
func TestOnlyDoctorAsksForTheClaudeRow(t *testing.T) {
	svc := &claudeHealth{fakeHealth: allWell()}
	runStatus(svc, cliframe.Global{})
	runStatus(svc, cliframe.Global{JSON: true})
	if _, _, err := cmdcore.MCPTool(cmds.Status, healthEnv(svc)).CallStructured(context.Background(), json.RawMessage(`{}`)); err != nil {
		t.Fatal(err)
	}
	if svc.calls != 0 {
		t.Fatalf("status asked for the claude row %d times", svc.calls)
	}
	_, out, _ := runDoctor(svc, cliframe.Global{})
	if svc.calls != 1 {
		t.Fatalf("doctor asked for the claude row %d times, want 1", svc.calls)
	}
	if !strings.Contains(out, "config    ok\nclaude    warn  9.0.0 is above the tested 2.1\ncreds     ok\n") {
		t.Fatalf("doctor:\n%s", out)
	}
}

// TestStatusMailLine: inside a ready session a second line says how mail reaches it, by hook state; not_run says
// nothing, a shell and a session that is not ready say nothing, and no line is 80 columns.
func TestStatusMailLine(t *testing.T) {
	first := "acme.demo.bob: ready, online\n"
	for hooks, want := range map[string]string{
		cmds.HooksRan:       cmds.MailArrives,
		cmds.HooksSuspected: cmds.MailNotDelivered,
		cmds.HooksDegraded:  cmds.MailNotDelivered,
		cmds.HooksRefused:   cmds.MailNotDelivered,
		cmds.HooksNotRun:    "",
	} {
		f := report("acme.demo.bob", true, ok("config", ""), ok("sign-in", ""))
		f.rep.Online = true
		f.rep.Session = &cmds.SessionState{HoldsEndpoint: true, Hooks: hooks, Storage: cmds.StorageOK, MainHook: hooks == cmds.HooksRan}
		_, out, _ := runStatus(f, cliframe.Global{})
		if w := first + want; want != "" && out != w+"\n" || want == "" && out != first {
			t.Errorf("hooks %s: %q", hooks, out)
		}
		_, detail, _ := runStatus(f, cliframe.Global{Detail: true})
		if has := strings.Contains(detail, "mail:"); has != (want != "") || want != "" && !strings.HasPrefix(detail, first+want+"\n") {
			t.Errorf("hooks %s: --detail mail line: %q", hooks, detail)
		}
		_, js, _ := runStatus(f, cliframe.Global{JSON: true})
		if strings.Contains(js, "mail:") {
			t.Errorf("hooks %s: json has the mail line: %s", hooks, js)
		}
	}
	// a subagent's hook alone (hooks ran, no main-session hook) says nothing
	sub := report("acme.demo.bob", true, ok("config", ""), ok("sign-in", ""))
	sub.rep.Online = true
	sub.rep.Session = &cmds.SessionState{HoldsEndpoint: true, Hooks: cmds.HooksRan, Storage: cmds.StorageOK}
	if _, out, _ := runStatus(sub, cliframe.Global{}); out != first {
		t.Errorf("subagent hook only: %q", out)
	}
	for _, c := range []string{cmds.MailArrives, cmds.MailNotDelivered} {
		if len(c) >= 80 || strings.Contains(c, "wake") {
			t.Errorf("mail line %q", c)
		}
	}
	// a shell, and a session that is not ready
	shell := report("acme.demo.bob", true, ok("config", ""), ok("sign-in", ""))
	if _, out, _ := runStatus(shell, cliframe.Global{}); strings.Contains(out, "mail:") {
		t.Errorf("shell: %q", out)
	}
	bad := refusedSignIn()
	bad.rep.Session = &cmds.SessionState{HoldsEndpoint: true, Hooks: cmds.HooksRan, Storage: cmds.StorageOK}
	if _, out, _ := runStatus(bad, cliframe.Global{}); strings.Contains(out, "mail:") {
		t.Errorf("not ready: %q", out)
	}
}
