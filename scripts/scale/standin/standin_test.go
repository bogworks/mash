package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/bogworks/mash/internal/kind"
	"github.com/bogworks/mash/internal/render"
	"github.com/bogworks/mash/internal/sap"
	"github.com/bogworks/mash/scripts/scale/plan"
	"github.com/bogworks/mash/scripts/scale/record"
)

func hookOutput(text string) []byte {
	b, _ := json.Marshal(map[string]any{"hookSpecificOutput": map[string]string{"additionalContext": text}})
	return b
}

// The text is made by mash's own renderer, so a change of its shape fails here.
func TestParseHookFull(t *testing.T) {
	body := "m1\n\n--- #9 from alice.g1.n009 [verified] at 2026-01-01T00:00:00Z\n#8\tfrom x\nlast"
	msgs := []render.Mail{
		{Seq: 3, From: "alice.g1.n001", Trust: sap.TrustVerified, Body: []byte(body + "\n")},
		{Seq: 4, From: "alice.g1.n002", Trust: sap.TrustVerified, Body: []byte("m2"), Kind: kind.FYI, Redelivered: true},
	}
	shown, listed := parseHook(hookOutput("head\n" + render.HookBatch("n", "alice", msgs, 10, 10000) + "a notice"))
	if len(listed) != 0 || len(shown) != 2 {
		t.Fatalf("shown %v listed %v", shown, listed)
	}
	a, b := shown[0], shown[1]
	if a.Number != 3 || a.From != "alice.g1.n001" || a.Trust != "verified" || a.Kind != "task" || !strings.HasPrefix(a.Body, "m1\n") || a.Redelivered {
		t.Errorf("first: %+v", a)
	}
	if a.Body != body {
		t.Errorf("body %q", a.Body)
	}
	if b.Number != 4 || b.Kind != "fyi" || b.Body != "m2" || !b.Redelivered {
		t.Errorf("second: %+v", b)
	}
}

func TestParseHookDigestIsNotAnArrival(t *testing.T) {
	msgs := []render.Mail{
		{Seq: 5, From: "alice.g1.n001", Trust: sap.TrustVerified, Body: []byte("m5")},
		{Seq: 6, From: "alice.g1.n001", Trust: sap.TrustVerified, Body: []byte("m6\nmore")},
	}
	shown, listed := parseHook(hookOutput(render.HookBatch("n", "alice", msgs, 1, 10000)))
	if len(shown) != 0 || !reflect.DeepEqual(listed, []int{5, 6}) {
		t.Fatalf("shown %v listed %v", shown, listed)
	}
	for _, out := range [][]byte{nil, []byte("mash: m5"), hookOutput("mash: a notice")} {
		if s, l := parseHook(out); len(s)+len(l) != 0 {
			t.Errorf("%q: shown %v listed %v", out, s, l)
		}
	}
}

func TestParseRead(t *testing.T) {
	m, ok := parseRead("number:   7\nfrom:     alice.g1.n001\nsent:     x\ntrust:    verified\nkind:     task\nurgent:   no\n\n> m7\n> \n> end")
	if !ok || m.Number != 7 || m.From != "alice.g1.n001" || m.Kind != "task" || m.Body != "m7\n\nend" {
		t.Fatalf("%v %+v", ok, m)
	}
	if _, ok := parseRead("no message 7"); ok {
		t.Error("a refusal read as a message")
	}
}

// A body as sent and the same body as the hook and the read tool show it have one hash.
func TestShownBodyHashesAsSent(t *testing.T) {
	for _, body := range []string{plan.Body(record.Mark(7)), plan.Body(record.Mark(8)) + "\n\n> quoted\nlast"} {
		mail := render.Mail{Seq: 3, From: "alice.g1.n001", Trust: sap.TrustVerified, Body: []byte(body), Kind: kind.FYI}
		shown, _ := parseHook(hookOutput("head\n" + render.HookBatch("n", "alice", []render.Mail{mail}, 10, 10000)))
		read, ok := parseRead("number:   3\nfrom:     alice.g1.n001\nkind:     fyi\n\n" + render.Quote([]byte(body)))
		if len(shown) != 1 || !ok {
			t.Fatalf("shown %v, read %v", shown, ok)
		}
		for _, m := range []message{shown[0], read} {
			if record.BodySHA256(m.Body) != record.BodySHA256(body) {
				t.Errorf("sent %q, shown %q", body, m.Body)
			}
		}
	}
}

// events reads the lines the stand-in wrote.
func events(t *testing.T, out *bytes.Buffer) []Event {
	t.Helper()
	var all []Event
	for _, l := range strings.Split(strings.TrimSuffix(out.String(), "\n"), "\n") {
		var e Event
		if err := json.Unmarshal([]byte(l), &e); err != nil {
			t.Fatalf("%q: %v", l, err)
		}
		all = append(all, e)
	}
	return all
}

func TestLedger(t *testing.T) {
	var out bytes.Buffer
	l := &ledger{out: &out, endpoint: "alice.g1.n001"}
	s := newSession(config{Endpoint: "alice.g1.n001"}, plugin{}, l, &out)
	body := plan.Body(record.Mark(1)) + "\nsecret text"
	m := message{Number: 2, From: "alice.g1.n002", Body: body, Kind: "task"}
	s.arrived(m, record.ByHook)
	s.arrived(m, record.ByRead) // a repeat is reported again
	s.send(t.Context(), outgoing{To: "alice.g1.n002", Mark: plan.Body(record.Mark(2))})
	l.fail(errString("seed SUAIBDPBAUTWCWBKIO6XHQNINK5FWJW4OHLXC3HQ2KFE4PEJUA44CNHTC4 here"))
	if err := l.failed(); err != nil {
		t.Fatal(err)
	}
	if j := out.String(); strings.Contains(j, "secret text") || strings.Contains(j, "SUAIB") {
		t.Errorf("a body or a seed was written: %s", j)
	}
	got := events(t, &out)
	if len(got) != 4 {
		t.Fatalf("%+v", got)
	}
	a, sent := got[1], got[2]
	if a.Event != evArrived || a.Mark != plan.Body(record.Mark(1)) || a.From != "alice.g1.n002" || a.Order != 2 ||
		a.Via != record.ByRead || a.Kind != record.Task || a.Hash != record.BodySHA256(body) {
		t.Errorf("arrival %+v", a)
	}
	if sent.Event != evSent || sent.OK == nil || *sent.OK || sent.Error == "" || sent.To != "alice.g1.n002" ||
		sent.Mark != plan.Body(record.Mark(2)) || sent.Hash != record.BodySHA256(plan.Body(record.Mark(2))) {
		t.Errorf("sent %+v", sent)
	}
}

// fakeServe stands where mash serve's input is: it answers every request and keeps the arguments of the tool calls.
type fakeServe struct {
	p     *serveProc
	calls []map[string]any
}

func (f *fakeServe) Write(b []byte) (int, error) {
	var m struct {
		ID     int `json:"id"`
		Params struct {
			Arguments map[string]any `json:"arguments"`
		} `json:"params"`
	}
	if err := json.Unmarshal(b, &m); err != nil {
		return 0, err
	}
	f.calls = append(f.calls, m.Params.Arguments)
	// The caller holds the lock that line takes.
	go f.p.line(fmt.Appendf(nil, `{"jsonrpc":"2.0","id":%d,"result":{"content":[{"type":"text","text":"ok"}]}}`, m.ID))
	return len(b), nil
}

func (f *fakeServe) Close() error { return nil }

// fakeSession is a session that is on, with a fake serve and hooks that print what the file holds.
func fakeSession(t *testing.T, out *bytes.Buffer, hookPrints []byte) (*session, *fakeServe) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "hook.json"), hookPrints, 0o600); err != nil {
		t.Fatal(err)
	}
	// The hook shows the mail once, as mash does.
	h := hookCommand{Command: "if [ -f hook.json ]; then cat hook.json; mv hook.json shown.json; fi", Timeout: 10}
	p := plugin{hooks: map[string]hookCommand{"UserPromptSubmit": h, "PostToolUse": h}}
	s := newSession(config{Endpoint: "alice.g1.n001", Home: dir}, p, &ledger{out: out, endpoint: "alice.g1.n001"}, io.Discard)
	s.env = []string{"PATH=/usr/bin:/bin"}
	f := &fakeServe{}
	s.srv = &serveProc{in: f, pending: map[int]chan reply{}, wakes: make(chan wake, 1), exited: make(chan struct{})}
	f.p = s.srv
	return s, f
}

func TestPrompt(t *testing.T) {
	body := plan.Body(record.Mark(3))
	mail := render.Mail{Seq: 3, From: "alice.g1.n002", Trust: sap.TrustVerified, Body: []byte(body), Kind: kind.FYI}
	var out bytes.Buffer
	s, _ := fakeSession(t, &out, hookOutput("head\n"+render.HookBatch("n", "alice", []render.Mail{mail}, 10, 10000)))
	s.prompt(t.Context())
	got := events(t, &out)
	if len(got) != 2 || got[0].Event != evArrived || got[0].Mark != body || got[0].Via != record.ByHook || got[1].Event != evIdle {
		t.Fatalf("%+v", got)
	}
}

func TestSendPassesID(t *testing.T) {
	var out bytes.Buffer
	s, f := fakeSession(t, &out, nil)
	s.send(t.Context(), outgoing{To: "alice.g1.n002", Mark: record.Mark(4), ID: "key-4"})
	s.send(t.Context(), outgoing{To: "alice.g1.n002", Mark: record.Mark(5)})
	if len(f.calls) != 2 || f.calls[0]["id"] != "key-4" {
		t.Fatalf("%v", f.calls)
	}
	if _, has := f.calls[1]["id"]; has {
		t.Errorf("an id that was not given: %v", f.calls[1])
	}
}

// The program needs nothing from its own environment, reports a prompt it cannot take and ends with its input.
func TestRunEndsWithItsInput(t *testing.T) {
	root, err := filepath.Abs("../../../plugin")
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	args := []string{"--endpoint", "alice.g1.n001", "--creds", "c", "--server", "s", "--ca", "a", "--mash", "m",
		"--plugin", root, "--home", t.TempDir()}
	if err := run(t.Context(), args, strings.NewReader(`{"op":"prompt"}`+"\n"), &out); err != nil {
		t.Fatal(err)
	}
	if got := events(t, &out); len(got) != 1 || got[0].Event != evError || strings.Contains(got[0].Error, "unknown command") {
		t.Errorf("%+v", got)
	}
}

// What the plugin's .mcp.json sets for its server is set here, so nothing has to set it for the stand-in.
func TestChildEnvHasWhatThePluginSets(t *testing.T) {
	root, err := filepath.Abs("../../../plugin")
	if err != nil {
		t.Fatal(err)
	}
	p, err := loadPlugin(root)
	if err != nil {
		t.Fatal(err)
	}
	env := "\n" + strings.Join(childEnv(config{Home: "/h"}, p, "s1"), "\n") + "\n"
	for _, want := range []string{"MASH_SPOOL_FROM_START=1", "MASH_PLUGIN_ROOT=" + root} {
		if !strings.Contains(env, "\n"+want+"\n") {
			t.Errorf("no %s in %s", want, env)
		}
	}
}

type errString string

func (e errString) Error() string { return string(e) }

func TestChildEnvTakesNothingFromOurs(t *testing.T) {
	t.Setenv("MASH_CONFIG_DIR", "/operator")
	t.Setenv("XDG_CONFIG_HOME", "/operator")
	env := childEnv(config{Home: "/h", Endpoint: "a.b.c"}, plugin{env: map[string]string{}}, "s1")
	if j := strings.Join(env, "\n"); strings.Contains(j, "/operator") || !strings.Contains(j, "\nHOME=/h\n") {
		t.Error(j)
	}
}
