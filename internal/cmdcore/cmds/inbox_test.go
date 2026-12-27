package cmds_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/bogworks/mash/internal/cliframe"
	"github.com/bogworks/mash/internal/cmdcore"
	"github.com/bogworks/mash/internal/cmdcore/cmds"
	"github.com/bogworks/mash/internal/sapsdk"
)

// fakeBox is a Mailbox over a fixed inbox: it applies the query the way the service does (after, new, newest-limit).
type fakeBox struct {
	view  cmds.InboxView
	asked []cmds.InboxQuery
	err   error
}

func (f *fakeBox) Inbox(_ context.Context, q cmds.InboxQuery) (cmds.InboxView, error) {
	f.asked = append(f.asked, q)
	if f.err != nil {
		return cmds.InboxView{}, f.err
	}
	v := f.view
	var ms []cmds.MailItem
	for _, m := range v.Messages {
		if m.Number > q.After && (!q.OnlyNew || m.New) {
			ms = append(ms, m)
		}
	}
	if len(ms) > q.Limit {
		if q.After > 0 || q.FromStart {
			ms = ms[:q.Limit]
		} else {
			ms = ms[len(ms)-q.Limit:]
		}
	}
	v.Messages = ms
	return v, nil
}

func (f *fakeBox) Message(_ context.Context, n int) (cmds.ReadView, error) {
	if f.err != nil {
		return cmds.ReadView{}, f.err
	}
	for i := range f.view.Messages {
		if f.view.Messages[i].Number == n {
			return cmds.ReadView{Endpoint: f.view.Endpoint, Message: &f.view.Messages[i]}, nil
		}
	}
	return cmds.ReadView{Endpoint: f.view.Endpoint}, nil
}

var specNow = time.Date(2026, 11, 19, 9, 44, 12, 0, time.UTC)

func ago(d time.Duration) time.Time { return specNow.Add(-d) }

// specBox is the inbox of the specification's examples: bob's two messages, 10 s and 8 s old.
func specBox() *fakeBox {
	return &fakeBox{view: cmds.InboxView{Endpoint: "acme.demo.alice", Total: 2, Waiting: 2, NewUrgent: 1, OldestWaiting: ago(10 * time.Second),
		WakeCount: 15, WakeAge: time.Hour, WakeAgeText: "1h",
		Messages: []cmds.MailItem{
			{Number: 1, From: "acme.demo.bob", Sent: ago(10 * time.Second), New: true, Kind: "task", Trust: "verified", Size: 14, Body: "lunch at noon?"},
			{Number: 2, From: "acme.demo.bob", Sent: ago(8 * time.Second), New: true, Urgent: true, Kind: "question", Trust: "verified", Size: 6, Body: "ready?"},
		}}}
}

func mailEnv(svc any) cmdcore.EnvFunc {
	return func(context.Context) (*cmdcore.Env, error) {
		return &cmdcore.Env{Svc: svc, Now: func() time.Time { return specNow }}, nil
	}
}

func runInbox(svc any, g cliframe.Global, args ...string) (code int, out, errs string) {
	var o, e bytes.Buffer
	code = cmdcore.CLI(cmds.Inbox, mailEnv(svc))(args, strings.NewReader(""), &o, &e, g)
	return code, o.String(), e.String()
}

func runRead(svc any, g cliframe.Global, args ...string) (code int, out, errs string) {
	var o, e bytes.Buffer
	code = cmdcore.CLI(cmds.Read, mailEnv(svc))(args, strings.NewReader(""), &o, &e, g)
	return code, o.String(), e.String()
}

// tablePart is the text from the table's header on.
func tablePart(s string) string {
	_, t, _ := strings.Cut(s, "\n\n")
	return strings.TrimRight(t, "\n")
}

func TestInboxText(t *testing.T) {
	code, out, errs := runInbox(specBox(), cliframe.Global{})
	want := "2 messages for acme.demo.alice, 2 new, 1 urgent.\n\n" +
		"NUMBER  FROM           SENT     STATE  URGENT  KIND      MESSAGE\n" +
		"1       acme.demo.bob  10s ago  new    no      task      lunch at noon?\n" +
		"2       acme.demo.bob  8s ago   new    yes     question  ready?\n"
	if code != 0 || out != want || errs != "" {
		t.Errorf("messages: %d %q %q", code, out, errs)
	}
	_, out, _ = runInbox(specBox(), cliframe.Global{}, "--wide")
	want = "2 messages for acme.demo.alice, 2 new, 1 urgent.\n\n" +
		"NUMBER  FROM           SENT     STATE  URGENT  KIND      TRUST     SIZE  MESSAGE\n" +
		"1       acme.demo.bob  10s ago  new    no      task      verified  14 B  lunch at noon?\n" +
		"2       acme.demo.bob  8s ago   new    yes     question  verified  6 B   ready?\n"
	if out != want {
		t.Errorf("wide: %q", out)
	}
	// singular
	b := specBox()
	b.view.Total, b.view.Waiting, b.view.NewUrgent, b.view.Messages = 1, 1, 0, b.view.Messages[:1]
	if _, out, _ = runInbox(b, cliframe.Global{}); !strings.HasPrefix(out, "1 message for acme.demo.alice, 1 new, 0 urgent.\n\n") {
		t.Errorf("singular: %q", out)
	}
	// read messages are not counted as new or urgent
	b = specBox()
	b.view.Waiting, b.view.NewUrgent = 0, 0
	b.view.OldestWaiting = time.Time{}
	b.view.Messages[1].New, b.view.Messages[0].New = false, false
	_, out, _ = runInbox(b, cliframe.Global{})
	if !strings.HasPrefix(out, "2 messages for acme.demo.alice, 0 new, 0 urgent.\n\n") || !strings.Contains(out, "2       acme.demo.bob  8s ago   read   yes") {
		t.Errorf("read: %q", out)
	}
	// empty
	_, out, _ = runInbox(&fakeBox{view: cmds.InboxView{Endpoint: "acme.demo.alice"}}, cliframe.Global{})
	if out != "No messages for acme.demo.alice.\n" {
		t.Errorf("empty: %q", out)
	}
	// a listing that selects nothing out of a full inbox: the summary, no table
	_, out, _ = runInbox(specBox(), cliframe.Global{}, "--after", "2")
	if out != "2 messages for acme.demo.alice, 2 new, 1 urgent.\n" {
		t.Errorf("nothing after 2: %q", out)
	}
}

func TestInboxLongMessageAndOutsideGroup(t *testing.T) {
	long := "The build passed on all four runners, and the release notes are ready for review"
	b := &fakeBox{view: cmds.InboxView{Endpoint: "acme.demo.alice", Total: 1, Waiting: 1, OldestWaiting: ago(time.Minute), WakeCount: 15, WakeAge: time.Hour, WakeAgeText: "1h",
		Messages: []cmds.MailItem{{Number: 3, From: "acme.demo.bob", Sent: ago(time.Minute), New: true, Kind: "result", Trust: "verified", Body: long + "\nsecond line"}}}}
	_, out, _ := runInbox(b, cliframe.Global{})
	want := "NUMBER  FROM           SENT    STATE  URGENT  KIND    MESSAGE\n3       acme.demo.bob  1m ago  new    no      result  The build passed on all \u2026"
	if tablePart(out) != want {
		t.Errorf("long: %q", tablePart(out))
	}
	for _, line := range strings.Split(strings.TrimRight(out, "\n"), "\n") {
		if n := len([]rune(line)); n > 79 {
			t.Errorf("a line of %d columns: %q", n, line)
		}
	}
	// only the first line shows, and the JSON carries the same cut text
	_, js, _ := runInbox(b, cliframe.Global{JSON: true})
	if !strings.Contains(js, `"preview":"The build passed on all \u2026"`) && !strings.Contains(js, `"preview":"The build passed on all …"`) {
		t.Errorf("preview: %s", js)
	}
	// a wide terminal shows more of it
	b.view.Messages[0].Body = "short"
	b = &fakeBox{view: b.view}
	b.view.Messages = []cmds.MailItem{{Number: 3, From: "acme.ops.carol", Sent: ago(2 * time.Minute), New: true, Kind: "fyi", Trust: "verified", Body: "deploy finished"}}
	_, out, _ = runInbox(b, cliframe.Global{})
	want = "NUMBER  FROM            SENT    STATE  URGENT  KIND  MESSAGE\n3       acme.ops.carol  2m ago  new    no      fyi   deploy finished"
	if tablePart(out) != want {
		t.Errorf("outside group: %q", tablePart(out))
	}
	// the same owner but another group is not "in your group"
	b.view.Messages[0].From = "acme.lab.carol"
	if _, out, _ = runInbox(b, cliframe.Global{}); !strings.Contains(out, "acme.lab.carol") {
		t.Errorf("another group: %q", out)
	}
	// wide keeps a long message whole
	b.view.Messages[0].Body = strings.Repeat("word ", 30)
	_, out, _ = runInbox(b, cliframe.Global{}, "--wide")
	if strings.Contains(out, "\u2026") {
		t.Errorf("wide cut a message: %q", out)
	}
}

func TestInboxWakeLines(t *testing.T) {
	b := specBox()
	b.view.Total, b.view.Waiting, b.view.OldestWaiting = 3, 3, ago(72*time.Minute)
	_, out, _ := runInbox(b, cliframe.Global{})
	if !strings.HasPrefix(out, "3 messages for acme.demo.alice, 3 new, 1 urgent.\nThe oldest has waited 1h 12m.\n\nNUMBER  ") {
		t.Errorf("age: %q", out)
	}
	b = specBox()
	b.view.Total, b.view.Waiting = 17, 17
	_, out, _ = runInbox(b, cliframe.Global{})
	if !strings.HasPrefix(out, "17 messages for acme.demo.alice, 17 new, 1 urgent.\nMore than 15 are waiting.\n\nNUMBER  ") {
		t.Errorf("count: %q", out)
	}
	// both: the count line first
	b.view.OldestWaiting = ago(2 * time.Hour)
	_, out, _ = runInbox(b, cliframe.Global{})
	if !strings.HasPrefix(out, "17 messages for acme.demo.alice, 17 new, 1 urgent.\nMore than 15 are waiting.\nThe oldest has waited 2h.\n\nNUMBER  ") {
		t.Errorf("both: %q", out)
	}
	// exactly at the count, and exactly at the age, is not over; off is never over
	b = specBox()
	b.view.Waiting, b.view.WakeCount, b.view.OldestWaiting = 15, 15, ago(time.Hour)
	_, js, _ := runInbox(b, cliframe.Global{JSON: true})
	if !strings.Contains(js, `"over_wake_count":false`) || !strings.Contains(js, `"over_wake_age":false`) {
		t.Errorf("at the limits: %s", js)
	}
	b.view.Waiting, b.view.WakeCount, b.view.WakeAge, b.view.WakeAgeText, b.view.OldestWaiting = 500, 0, 0, "0", ago(100*time.Hour)
	_, js, _ = runInbox(b, cliframe.Global{JSON: true})
	for _, w := range []string{`"wake_count":0`, `"wake_age":"0"`, `"over_wake_count":false`, `"over_wake_age":false`, `"oldest_waiting":"4d 4h"`} {
		if !strings.Contains(js, w) {
			t.Errorf("off: missing %s in %s", w, js)
		}
	}
	// nothing waiting: null
	b = specBox()
	b.view.Waiting, b.view.OldestWaiting = 0, time.Time{}
	if _, js, _ = runInbox(b, cliframe.Global{JSON: true}); !strings.Contains(js, `"oldest_waiting":null`) {
		t.Errorf("none waiting: %s", js)
	}
}

func TestInboxOptions(t *testing.T) {
	b := specBox()
	runInbox(b, cliframe.Global{})
	runInbox(b, cliframe.Global{}, "--new", "--limit", "5", "--after", "1")
	runInbox(b, cliframe.Global{}, "--limit=100")
	want := []cmds.InboxQuery{{Limit: 20}, {OnlyNew: true, Limit: 5, After: 1, FromStart: true}, {Limit: 100}}
	if !reflect.DeepEqual(b.asked, want) {
		t.Errorf("queries %+v, want %+v", b.asked, want)
	}
	runInbox(b, cliframe.Global{}, "--after", "0")
	if got := b.asked[len(b.asked)-1]; !got.FromStart || got.After != 0 {
		t.Errorf("--after 0: %+v, want FromStart", got)
	}
	_, out, _ := runInbox(b, cliframe.Global{}, "--after", "1")
	if strings.Contains(out, "\n1  ") || !strings.Contains(out, "\n2  ") {
		t.Errorf("--after 1: %q", out)
	}
	_, out, _ = runInbox(b, cliframe.Global{}, "--limit", "1")
	if strings.Contains(out, "\n1  ") || !strings.Contains(out, "\n2  ") { // newest last: the newest one
		t.Errorf("--limit 1: %q", out)
	}
	for _, bad := range []string{"0", "101", "-1", "1000", "x"} {
		n := len(b.asked)
		code, out, errs := runInbox(b, cliframe.Global{}, "--limit", bad)
		wantErr := "error: --limit must be a whole number from 1 to 100\nhint: mash inbox --help\n"
		if bad == "x" {
			wantErr = "error: --limit must be a whole number\nhint: mash inbox --help\n"
		}
		if code != 2 || out != "" || errs != wantErr || len(b.asked) != n {
			t.Errorf("--limit %s: %d %q %q", bad, code, out, errs)
		}
	}
	if code, _, errs := runInbox(b, cliframe.Global{}, "--after", "-1"); code != 2 || !strings.Contains(errs, "unknown flag") && !strings.Contains(errs, "--after") {
		t.Errorf("--after -1: %d %q", code, errs)
	}
	if code, _, errs := runInbox(b, cliframe.Global{}, "--after", "x"); code != 2 || errs != "error: --after must be a whole number\nhint: mash inbox --help\n" {
		t.Errorf("--after x: %d %q", code, errs)
	}
	if code, _, errs := runInbox(b, cliframe.Global{}, "3"); code != 2 || !strings.Contains(errs, "unexpected argument") {
		t.Errorf("an argument: %d %q", code, errs)
	}
}

func TestInboxToolLimit(t *testing.T) {
	b := specBox()
	tool := cmdcore.MCPTool(cmds.Inbox, mailEnv(b))
	for _, c := range []struct{ args, want string }{
		{`{"limit":101}`, "error: limit must be a whole number from 1 to 100"},
		{`{"limit":0}`, "error: limit must be a whole number from 1 to 100"},
		{`{"after":-1}`, "error: after must be a whole number of 0 or more"},
		{`{"lines":true}`, "error: unknown argument lines"},
	} {
		_, _, err := tool.CallStructured(context.Background(), json.RawMessage(c.args))
		if err == nil || !strings.HasPrefix(err.Error(), c.want) {
			t.Errorf("%s: %v", c.args, err)
		}
	}
	if _, _, err := tool.CallStructured(context.Background(), json.RawMessage(`{"limit":100,"after":0,"new":false,"wide":false}`)); err != nil {
		t.Error(err)
	}
	props := tool.Schema["properties"].(map[string]any)["limit"].(map[string]any)
	if props["minimum"] != 1 || props["maximum"] != 100 {
		t.Errorf("limit schema %v", props)
	}
}

func TestInboxFailure(t *testing.T) {
	code, out, errs := runInbox(&fakeBox{err: cmdcore.ServerNotAnswering("tls://x:4222")}, cliframe.Global{})
	if code != 1 || out != "" || errs != "error: the server did not answer: tls://x:4222\nhint: mash doctor\n" {
		t.Errorf("failure: %d %q %q", code, out, errs)
	}
	code, _, errs = runInbox(struct{}{}, cliframe.Global{})
	if code != 1 || !strings.HasPrefix(errs, "error: internal:") {
		t.Errorf("no service: %d %q", code, errs)
	}
}

func readBox() *fakeBox {
	return &fakeBox{view: cmds.InboxView{Endpoint: "acme.demo.alice", Messages: []cmds.MailItem{
		{Number: 2, From: "acme.demo.bob", Sent: ago(8 * time.Second), New: true, Urgent: true, Kind: "question", Trust: "verified", Body: "ready?"},
		{Number: 5, From: "acme.demo.alice", Sent: ago(time.Minute), Kind: "result", Trust: "verified", ReplyTo: 42, Body: "yes"},
		{Number: 6, From: "acme.demo.bob", Sent: ago(time.Hour), Kind: "fyi", Trust: "claimed", Relay: "acme.demo.carol #3", Body: "line one\nline two\n"},
	}}}
}

func TestReadText(t *testing.T) {
	code, out, errs := runRead(readBox(), cliframe.Global{}, "2")
	want := "number:   2\nfrom:     acme.demo.bob\nsent:     8s ago\ntrust:    verified\nkind:     question\nurgent:   yes\n\n> ready?\n"
	if code != 0 || out != want || errs != "" {
		t.Errorf("message: %d %q %q", code, out, errs)
	}
	_, out, _ = runRead(readBox(), cliframe.Global{}, "5")
	want = "number:   5\nfrom:     acme.demo.alice\nsent:     1m ago\ntrust:    verified\nkind:     result\nurgent:   no\nreply to: 42\n\n> yes\n"
	if out != want {
		t.Errorf("reply: %q", out)
	}
	_, out, _ = runRead(readBox(), cliframe.Global{}, "6")
	want = "number:   6\nfrom:     acme.demo.bob\nsent:     1h ago\ntrust:    claimed\nkind:     fyi\nurgent:   no\nrelay:    acme.demo.carol #3\n\n> line one\n> line two\n"
	if out != want {
		t.Errorf("relay and lines: %q", out)
	}
	code, out, errs = runRead(readBox(), cliframe.Global{}, "9")
	if code != 1 || out != "" || errs != "error: no message 9\nhint: mash inbox\n" {
		t.Errorf("no such message: %d %q %q", code, out, errs)
	}
	code, out, _ = runRead(readBox(), cliframe.Global{JSON: true}, "9")
	if code != 1 || out != "{\"error\":\"no message 9\",\"hint\":\"mash inbox\"}\n" {
		t.Errorf("no such message, json: %d %q", code, out)
	}
	rb := readBox()
	rb.err = cmdcore.RefusedMessage(12)
	code, out, errs = runRead(rb, cliframe.Global{}, "12")
	if code != 1 || out != "" || errs != "error: message 12 was refused: it was not verified\nhint: mash doctor\n" {
		t.Errorf("refused message: %d %q %q", code, out, errs)
	}
	code, out, _ = runRead(rb, cliframe.Global{JSON: true}, "12")
	if code != 1 || out != "{\"error\":\"message 12 was refused: it was not verified\",\"hint\":\"mash doctor\"}\n" {
		t.Errorf("refused message, json: %d %q", code, out)
	}
	for _, bad := range [][]string{{}, {"0"}, {"x"}, {"#2"}, {"2", "3"}} {
		if code, out, errs := runRead(readBox(), cliframe.Global{}, bad...); code != 2 || out != "" || !strings.HasPrefix(errs, "error: ") || !strings.HasSuffix(errs, "hint: mash read --help\n") {
			t.Errorf("%v: %d %q %q", bad, code, out, errs)
		}
	}
}

func TestReadJSON(t *testing.T) {
	_, out, _ := runRead(readBox(), cliframe.Global{JSON: true}, "2")
	want := `{"number":2,"from":"acme.demo.bob","sent":"2026-11-19T09:44:04Z","trust":"verified","kind":"question","urgent":true,"reply_to":null,"relay":null,"body":"ready?"}` + "\n"
	if out != want {
		t.Errorf("json %q", out)
	}
	_, out, _ = runRead(readBox(), cliframe.Global{JSON: true}, "5")
	if !strings.Contains(out, `"reply_to":42,"relay":null`) {
		t.Errorf("reply_to: %q", out)
	}
	_, out, _ = runRead(readBox(), cliframe.Global{JSON: true}, "6")
	if !strings.Contains(out, `"relay":"acme.demo.carol #3"`) || !strings.Contains(out, `"body":"line one\nline two\n"`) {
		t.Errorf("relay: %q", out)
	}
}

// Both doors return the same object, and the tool's text is the command line's.
func TestInboxAndReadDoorsAgree(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct {
		name  string
		cli   func(svc any, g cliframe.Global, args ...string) (int, string, string)
		tool  cmdcore.Tool
		boxes func() *fakeBox
		argv  []string
		json  string
	}{
		{"inbox", runInbox, cmdcore.MCPTool(cmds.Inbox, mailEnv(specBox())), specBox, nil, `{}`},
		{"inbox new", runInbox, cmdcore.MCPTool(cmds.Inbox, mailEnv(specBox())), specBox, []string{"--new", "--limit", "1"}, `{"new":true,"limit":1}`},
		{"inbox wide", runInbox, cmdcore.MCPTool(cmds.Inbox, mailEnv(specBox())), specBox, []string{"--wide"}, `{"wide":true}`},
		{"inbox after", runInbox, cmdcore.MCPTool(cmds.Inbox, mailEnv(specBox())), specBox, []string{"--after", "1"}, `{"after":1}`},
		{"read", runRead, cmdcore.MCPTool(cmds.Read, mailEnv(readBox())), readBox, []string{"5"}, `{"number":5}`},
		{"read relay", runRead, cmdcore.MCPTool(cmds.Read, mailEnv(readBox())), readBox, []string{"6"}, `{"number":6}`},
	} {
		_, jout, _ := c.cli(c.boxes(), cliframe.Global{JSON: true}, c.argv...)
		_, tout, _ := c.cli(c.boxes(), cliframe.Global{}, c.argv...)
		text, structured, err := c.tool.CallStructured(ctx, json.RawMessage(c.json))
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		b, _ := json.Marshal(structured)
		if jout != string(b)+"\n" {
			t.Errorf("%s: cli --json %q, tool %s", c.name, jout, b)
		}
		if tout != text+"\n" {
			t.Errorf("%s: cli text %q, tool text %q", c.name, tout, text)
		}
	}
}

func TestInboxReadMatchSpec(t *testing.T) {
	norm := func(s string) string { return strings.Join(strings.Fields(s), " ") }
	for _, name := range []string{"inbox", "read"} {
		var o, e bytes.Buffer
		if name == "inbox" {
			cmdcore.CLI(cmds.Inbox, nil)([]string{"--help"}, nil, &o, &e, cliframe.Global{})
		} else {
			cmdcore.CLI(cmds.Read, nil)([]string{"--help"}, nil, &o, &e, cliframe.Global{})
		}
		help := o.String()
		c, meta := specCommand(t, name)
		want := []string{c["description"].(string)}
		for _, a := range append(anyList(c["arguments"]), anyList(c["options"])...) {
			want = append(want, a["description"].(string))
		}
		for _, w := range want {
			if !strings.Contains(norm(help), norm(w)) {
				t.Errorf("%s --help lacks the spec's text %q", name, w)
			}
		}
		for _, ex := range c["examples"].([]any) {
			if !strings.Contains(help, "\n  "+ex.(string)+"\n") {
				t.Errorf("%s --help lacks the spec's example %q", name, ex)
			}
		}
		var tool cmdcore.Tool
		var group string
		var props map[string]any
		var x string
		switch name {
		case "inbox":
			tool, group, props = cmdcore.MCPTool(cmds.Inbox, nil), cmds.Inbox.Group, cmdcore.Schema[cmds.InboxParams]()["properties"].(map[string]any)
			_, x, _ = runInbox(specBox(), cliframe.Global{JSON: true})
		case "read":
			tool, group, props = cmdcore.MCPTool(cmds.Read, nil), cmds.Read.Group, cmdcore.Schema[cmds.ReadParams]()["properties"].(map[string]any)
			_, x, _ = runRead(readBox(), cliframe.Global{JSON: true}, "2")
		}
		if tool.Description != specTool(t, name)["description"] {
			t.Errorf("%s: tool description %q", name, tool.Description)
		}
		if group != meta["x-group"] {
			t.Errorf("%s: group %q, spec %v", name, group, meta["x-group"])
		}
		var specNames, names []string
		for _, p := range specTool(t, name)["params"].([]any) {
			pm := p.(map[string]any)
			specNames = append(specNames, pm["name"].(string))
			got, ok := props[pm["name"].(string)].(map[string]any)
			if !ok || got["description"] != pm["description"] || got["type"] != map[string]string{"string": "string", "boolean": "boolean", "integer": "integer"}[pm["type"].(string)] {
				t.Errorf("%s param %v: schema %v", name, pm["name"], got)
			}
		}
		for n := range props {
			names = append(names, n)
		}
		sort.Strings(names)
		sort.Strings(specNames)
		if !reflect.DeepEqual(names, specNames) {
			t.Errorf("%s: schema properties %v, spec %v", name, names, specNames)
		}
		if req := tool.Schema["required"].([]string); (name == "read") != (len(req) == 1) {
			t.Errorf("%s: required %v", name, req)
		}
		sx := string(mustJSON(meta["x-json"]))
		if !sameJSON(t, string(mustJSON(specTool(t, name)["structured"])), sx) {
			t.Errorf("%s: spec/mash.json x-json and spec/mash-mcp.json structured differ", name)
		}
		// the object for the spec's example, field for field (the inbox example lists one of its messages)
		if name == "inbox" {
			var got, spec map[string]any
			json.Unmarshal([]byte(x), &got)
			json.Unmarshal([]byte(sx), &spec)
			msgs := got["messages"].([]any)
			got["messages"] = msgs[:1]
			if !reflect.DeepEqual(got, spec) {
				t.Errorf("inbox object %v, spec x-json %v", got, spec)
			}
		} else if !sameJSON(t, x, sx) {
			t.Errorf("read object %s, spec x-json %s", x, sx)
		}
	}
}

func TestInboxAndReadMatchesSpec(t *testing.T) {
	_, meta := specCommand(t, "inbox")
	long := "The build passed on all four runners, and the rest of the line"
	for _, x := range meta["x-output"].([]any) {
		oc := x.(map[string]any)
		want := oc["text"].(string)
		b := specBox()
		var argv []string
		var got string
		switch oc["case"] {
		case "Messages":
			_, got, _ = runInbox(b, cliframe.Global{})
			got = strings.TrimRight(got, "\n")
		case "With --wide":
			_, got, _ = runInbox(b, cliframe.Global{}, "--wide")
			got = strings.TrimRight(got, "\n")
		case "A refused message":
			_, got, _ = runInbox(refusedBox(), cliframe.Global{})
			got = strings.TrimRight(got, "\n")
		case "A refused message that says who it is from":
			_, got, _ = runInbox(&fakeBox{view: cmds.InboxView{Endpoint: "acme.demo.alice", Total: 1, Refused: 1, WakeCount: 15, WakeAge: time.Hour, WakeAgeText: "1h",
				Messages: []cmds.MailItem{{Number: 1, From: "?", ClaimedFrom: "acme.demo.bob", Sent: ago(time.Hour), Refused: "not verified"}}}}, cliframe.Global{})
			got = strings.TrimRight(got, "\n")
		case "Every kind side by side":
			_, got, _ = runInbox(everyKindBox(), cliframe.Global{})
			got = strings.TrimRight(got, "\n")
		case "--json, a refused message":
			_, js, _ := runInbox(refusedBox(), cliframe.Global{JSON: true})
			var ind bytes.Buffer
			if err := json.Indent(&ind, []byte(js), "", " "); err != nil {
				t.Fatalf("%s: %v %s", oc["case"], err, js)
			}
			got = ind.String()
		case "A credential delivery":
			_, got, _ = runInbox(credentialBox(), cliframe.Global{})
			got = strings.TrimRight(got, "\n")
		case "--json, a credential delivery":
			_, js, _ := runInbox(credentialBox(), cliframe.Global{JSON: true})
			var ind bytes.Buffer
			if err := json.Indent(&ind, []byte(js), "", " "); err != nil {
				t.Fatalf("%s: %v %s", oc["case"], err, js)
			}
			got = ind.String()
		case "The class strings":
			got = strings.Join(frozenClasses(), "\n")
		case "Empty":
			_, got, _ = runInbox(&fakeBox{view: cmds.InboxView{Endpoint: "acme.demo.alice"}}, cliframe.Global{})
			got = strings.TrimRight(got, "\n")
		case "A long message, or one of several lines":
			b.view.Messages = []cmds.MailItem{{Number: 3, From: "acme.demo.bob", Sent: ago(time.Minute), New: true, Kind: "result", Trust: "verified", Body: long + "\nmore"}}
			_, got, _ = runInbox(b, cliframe.Global{}, argv...)
			got = tablePart(got)
		case "The oldest has waited longer than the wake age":
			b.view.Total, b.view.Waiting, b.view.NewUrgent, b.view.OldestWaiting = 3, 3, 0, ago(72*time.Minute)
			b.view.Messages = []cmds.MailItem{{Number: 3, From: "acme.demo.bob", Sent: ago(72 * time.Minute), New: true, Kind: "task", Trust: "verified", Body: "x"}}
			_, got, _ = runInbox(b, cliframe.Global{})
			got, _, _ = strings.Cut(got, "NUMBER")
			want, _, _ = strings.Cut(want, "NUMBER")
		case "More waiting than the wake count":
			b.view.Total, b.view.Waiting, b.view.NewUrgent = 17, 17, 0
			b.view.Messages = []cmds.MailItem{{Number: 3, From: "acme.demo.bob", Sent: ago(time.Minute), New: true, Kind: "task", Trust: "verified", Body: "x"}}
			_, got, _ = runInbox(b, cliframe.Global{})
			got, _, _ = strings.Cut(got, "NUMBER")
			want, _, _ = strings.Cut(want, "NUMBER")
		case "A sender outside your group":
			b.view.Messages = []cmds.MailItem{{Number: 3, From: "acme.ops.carol", Sent: ago(2 * time.Minute), New: true, Kind: "fyi", Trust: "verified", Body: "deploy finished"}}
			_, got, _ = runInbox(b, cliframe.Global{})
			got = tablePart(got)
		case "A deleted endpoint here":
			continue // a stderr failure: cmd/mash/deleted_here_test.go (TestEverydayCommandsDeletedHereMatchSpec) compares it
		case "Counts include mail read out of order, with --detail":
			b.view.OutOfOrder, b.view.Waiting = true, 1 // message 2 was read out of order: the server holds 1 waiting
			_, got, _ = runInbox(b, cliframe.Global{Detail: true})
			got = strings.TrimRight(got, "\n")
		case "Counts without serve running", "Counts without serve running, with --detail":
			b.view.NoServe = true
			_, got, _ = runInbox(b, cliframe.Global{Detail: strings.HasSuffix(oc["case"].(string), "--detail")})
			got = strings.TrimRight(got, "\n")
		case "Counts are capped", "Counts are capped, with --detail", "Counts are capped and serve is not running, with --detail":
			b.view.Total, b.view.Waiting, b.view.NewUrgent = 1000, 90, 4
			b.view.WakeCount = 1000 // the wake line is not part of these cases
			b.view.Capped = "only the oldest 1000 messages were checked"
			b.view.NoServe = strings.Contains(oc["case"].(string), "serve is not running")
			_, got, _ = runInbox(b, cliframe.Global{Detail: strings.HasSuffix(oc["case"].(string), "--detail")})
			got = strings.TrimRight(got, "\n")
			if oc["case"] == "Counts are capped" { // the spec shows the count line alone
				got, _, _ = strings.Cut(got, "\n\n")
			}
		default:
			t.Errorf("unknown spec case %v", oc["case"])
			continue
		}
		if oc["case"] == "A long message, or one of several lines" {
			want = strings.Replace(want, "The build passed on all four runn\u2026", "The build passed on all four runn\u2026", 1)
		}
		if got != want {
			t.Errorf("inbox output %q:\n got %q\nwant %q", oc["case"], got, want)
		}
	}
	_, meta = specCommand(t, "read")
	for _, x := range meta["x-output"].([]any) {
		oc := x.(map[string]any)
		var code int
		var out, errs string
		switch oc["case"] {
		case "A message":
			code, out, errs = runRead(readBox(), cliframe.Global{}, "2")
		case "An answer to something you sent":
			code, out, errs = runRead(readBox(), cliframe.Global{}, "5")
		case "No such message":
			code, out, errs = runRead(readBox(), cliframe.Global{}, "9")
		case "A message that was refused":
			rb := readBox()
			rb.err = cmdcore.RefusedMessage(12)
			code, out, errs = runRead(rb, cliframe.Global{}, "12")
		case "A message refused for its header":
			rb := readBox()
			rb.err = cmdcore.RefusedFor(3, "control character in name")
			code, out, errs = runRead(rb, cliframe.Global{}, "3")
		case "A shell reports what serve delivered":
			continue // a description in round brackets, not output: internal/endpoint/refuse_delivered_test.go holds the behaviour
		case "A deleted endpoint here":
			continue // a stderr failure: cmd/mash/deleted_here_test.go (TestEverydayCommandsDeletedHereMatchSpec) compares it
		default:
			t.Errorf("unknown spec case %v", oc["case"])
			continue
		}
		text := out
		if oc["stream"] == "stderr" {
			text = errs
		}
		if text != oc["text"].(string)+"\n" || code != int(oc["exit"].(float64)) {
			t.Errorf("read output %q: exit %d %q, spec %q", oc["case"], code, text, oc["text"])
		}
	}
}

func TestReadServiceFailure(t *testing.T) {
	code, _, errs := runRead(&fakeBox{err: errors.New("boom")}, cliframe.Global{}, "1")
	if code != 1 || errs != "error: boom\n" {
		t.Errorf("%d %q", code, errs)
	}
}

func TestReadQuotesEveryLineEmptyOnesToo(t *testing.T) {
	r := cmds.ReadResult{Number: 1, From: "a.b.c", Trust: "verified", Kind: "fyi", Body: "one\n\nthree\n"}
	if got := r.Text(cmdcore.Opts{}); !strings.HasSuffix(got, "\n\n> one\n> \n> three") {
		t.Errorf("text: %q", got)
	}
}

// Every line of a read's text starts with "> ", an empty one too, as the hook quotes it (rules.json).
func TestReadQuotesEveryLineWithASpace(t *testing.T) {
	out := cmds.ReadResult{Number: 1, Body: "one\n\nthree\n"}.Text(cmdcore.Opts{})
	_, body, _ := strings.Cut(out, "\n\n")
	if want := "> one\n> \n> three"; body != want {
		t.Fatalf("body %q, want %q", body, want)
	}
}

// #958, REQ-011: a count that is not exact says so once, at the end of the count line (#2649). --detail gives the
// reason, --json carries "exact". An exact count prints what it always did.
func TestInboxCountExactness(t *testing.T) {
	const capped = "only the oldest 1000 messages were checked"
	const noServe = "mash serve is not running, so duplicate mail may be counted as new"
	const outOfOrder = "mail read out of order may still be counted as urgent"
	table := "\n\nNUMBER  FROM           SENT     STATE  URGENT  KIND      MESSAGE\n" +
		"1       acme.demo.bob  10s ago  new    no      task      lunch at noon?\n" +
		"2       acme.demo.bob  8s ago   new    yes     question  ready?\n"
	for _, c := range []struct {
		name        string
		capped      string
		noServe     bool
		outOfOrder  bool
		summary     string
		exact       bool
		detailExtra string
	}{
		{"exact", "", false, false, "2 messages for acme.demo.alice, 2 new, 1 urgent.", true, ""},
		{"capped", capped, false, false, "2 messages for acme.demo.alice, 2 new, 1 urgent (counts may be off).", false, "exact: no (" + capped + ")"},
		{"serve not running", "", true, false, "2 messages for acme.demo.alice, 2 new, 1 urgent (counts may be off).", false, "exact: no (" + noServe + ")"},
		{"both, one line each, the cap first", capped, true, false, "2 messages for acme.demo.alice, 2 new, 1 urgent (counts may be off).", false, "exact: no (" + capped + ")\nexact: no (" + noServe + ")"},
		{"read out of order", "", false, true, "2 messages for acme.demo.alice, 2 new, 1 urgent (counts may be off).", false, "exact: no (" + outOfOrder + ")"},
		{"all three, one line each, in order", capped, true, true, "2 messages for acme.demo.alice, 2 new, 1 urgent (counts may be off).", false, "exact: no (" + capped + ")\nexact: no (" + noServe + ")\nexact: no (" + outOfOrder + ")"},
	} {
		b := specBox()
		b.view.Capped, b.view.NoServe, b.view.OutOfOrder = c.capped, c.noServe, c.outOfOrder
		code, out, errs := runInbox(b, cliframe.Global{})
		if code != 0 || out != c.summary+table || errs != "" {
			t.Errorf("%s: text %d %q %q", c.name, code, out, errs)
		}
		if strings.Contains(out, "approximate") || strings.Contains(out, "partial") {
			t.Errorf("%s: a separate line about the count: %q", c.name, out)
		}
		_, out, _ = runInbox(b, cliframe.Global{Detail: true})
		want := c.summary + table
		if c.detailExtra != "" { // directly under the count line
			want = c.summary + "\n" + c.detailExtra + table
		}
		if out != want {
			t.Errorf("%s: --detail %q, want %q", c.name, out, want)
		}
		for _, l := range strings.Split(out, "\n") { // #1415: no printed line runs past 80 columns
			if n := len([]rune(l)); n > 80 {
				t.Errorf("%s: --detail line of %d columns: %q", c.name, n, l)
			}
		}
		_, out, _ = runInbox(b, cliframe.Global{JSON: true})
		var got map[string]any
		if err := json.Unmarshal([]byte(out), &got); err != nil || got["exact"] != c.exact {
			t.Errorf("%s: --json exact = %v (%v) in %s", c.name, got["exact"], err, out)
		}
	}
	// no mail: nothing to verify, nothing capped; "No messages" is exact whether or not serve runs
	b := &fakeBox{view: cmds.InboxView{Endpoint: "acme.demo.alice", NoServe: true}}
	if _, out, _ := runInbox(b, cliframe.Global{}); out != "No messages for acme.demo.alice.\n" {
		t.Errorf("empty inbox: %q", out)
	}
	if _, out, _ := runInbox(b, cliframe.Global{JSON: true}); !strings.Contains(out, `"exact":true`) && !strings.Contains(out, `"exact": true`) {
		t.Errorf("empty inbox json: %s", out)
	}
}

// #2649: the doubt is said once, with the refused count too, and goes on a line of its own when the count line would
// pass 79 columns with it.
func TestInboxInexactCountLineFits(t *testing.T) {
	line := func(endpoint string, refused int) string {
		b := &fakeBox{view: cmds.InboxView{Endpoint: endpoint, Total: 1 + refused, Waiting: 1, Refused: refused, NoServe: true}}
		_, out, _ := runInbox(b, cliframe.Global{})
		return out
	}
	if got, want := line("acme.demo.alice", 0), "1 message for acme.demo.alice, 1 new, 0 urgent (counts may be off).\n"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	if got, want := line("acme.demo.alice", 1), "2 messages for acme.demo.alice, 1 new, 0 urgent, 1 refused (counts may be off).\n"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	fits := "acme.demo." + strings.Repeat("a", 17) // the line is 79 columns
	if got, want := line(fits, 0), "1 message for "+fits+", 1 new, 0 urgent (counts may be off).\n"; got != want || len(got) != 80 {
		t.Errorf("got %q (%d), want %q", got, len(got), want)
	}
	if got, want := line(fits+"a", 0), "1 message for "+fits+"a, 1 new, 0 urgent\n  (counts may be off).\n"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

// frozenClasses are the class strings of REQ-017, in the order of the frozen list.
func frozenClasses() []string {
	return []string{sapsdk.ClassNotVerified, sapsdk.ClassHeaderTooLong, sapsdk.ClassTimeNotUTC, sapsdk.ClassControlChar, sapsdk.ClassNameTooLong,
		sapsdk.ClassBrokenChar, sapsdk.ClassFieldTwice, sapsdk.ClassSpaceInSubject, sapsdk.ClassSigUnreadable, sapsdk.ClassEmpty, sapsdk.ClassTwoHeaders,
		sapsdk.ClassUnreadable, sapsdk.ClassNotJSON, sapsdk.ClassNoVersion, sapsdk.ClassVersionType, sapsdk.ClassFieldType, sapsdk.ClassAccountUser,
		sapsdk.ClassIncomplete, sapsdk.ClassNonce, sapsdk.ClassTimeInvalid}
}

// refusedBox is the inbox of TO-1's first drawing: two messages from bob and a third that was refused for its header.
func refusedBox() *fakeBox {
	return &fakeBox{view: cmds.InboxView{Endpoint: "acme.demo.alice", Total: 3, Waiting: 1, Refused: 1, WakeCount: 15, WakeAge: time.Hour, WakeAgeText: "1h",
		OldestWaiting: ago(10 * time.Second),
		Messages: []cmds.MailItem{
			{Number: 1, From: "acme.demo.bob", Sent: ago(2 * time.Hour), Kind: "task", Trust: "verified", Size: 14, Body: "lunch at noon?"},
			{Number: 2, From: "acme.demo.bob", Sent: ago(10 * time.Second), New: true, Kind: "task", Trust: "verified", Size: 6, Body: "ready?"},
			{Number: 3, From: "?", Sent: ago(time.Hour), Refused: "control character in name"},
		}}}
}

// credentialBox is a credential delivery taken at a shell (ADR 0218): mash's own entry, its body the status line and the
// issue time, never the JWT.
func credentialBox() *fakeBox {
	return &fakeBox{view: cmds.InboxView{Endpoint: "acme.demo.alice", Total: 1, Waiting: 1, WakeCount: 15, WakeAge: time.Hour, WakeAgeText: "1h",
		OldestWaiting: ago(10 * time.Second),
		Messages: []cmds.MailItem{{Number: 1, From: "mash", Sent: ago(10 * time.Second), New: true, Kind: "fyi", Trust: "mash", Size: 41,
			Body: "credential taken\nissued 2026-11-19T09:44:00Z", Credential: &cmds.CredentialNote{Issued: "2026-11-19T09:44:00Z", Taken: true}}}}}
}

// everyKindBox is TO-1's second drawing: the five trust kinds, then a refused message for each of the other classes.
func everyKindBox() *fakeBox {
	ms := []cmds.MailItem{
		{Number: 1, From: "o.dev.alice", Sent: ago(3 * time.Minute), Kind: "task", Trust: "verified", Body: "verified: real mash send from one endpoint to another"},
		{Number: 2, From: "UCNY\u20264UHK", Sent: ago(3 * time.Minute), Kind: "task", Trust: "claimed", Body: "claimed: header without a signature on this endpoint"},
		{Number: 3, From: "UCVG\u20263VVW", Sent: ago(3 * time.Minute), Kind: "task", Trust: "unknown-signer", Body: "unknown-signer: signed by a key nobody here lists"},
		{Number: 4, From: "?", Sent: ago(3 * time.Minute), Kind: "task", Trust: "absent", Body: "absent: no Agent-Sender header at all in this message"},
		{Number: 5, From: "o.dev.frank", Sent: ago(3 * time.Minute), Kind: "task", Trust: "stale", Body: "stale: signed an hour before the message was stored here"},
	}
	for i, class := range frozenClasses()[:12] {
		at := 2 * time.Minute
		if i >= 6 {
			at = time.Minute
		}
		ms = append(ms, cmds.MailItem{Number: 6 + i, From: "?", Sent: ago(at), Refused: class})
	}
	return &fakeBox{view: cmds.InboxView{Endpoint: "o.dev.bob", Total: 17, Refused: 12, WakeCount: 15, WakeAge: time.Hour, WakeAgeText: "1h", Messages: ms}}
}

// A refused entry is a row with the state refused, `?` as sender, `-` for urgent and kind and the class as the message:
// no body, no preview (TO-1). The header counts it after the urgent count, only when there is one.
func TestInboxRefusedRowHasNoBodyOrPreview(t *testing.T) {
	b := refusedBox()
	b.view.Messages[2].Body = "THE-SECRET-BODY" // a view must never carry it, but if one did the row must not show it
	b.view.Messages[2].Size = 99
	code, out, _ := runInbox(b, cliframe.Global{}, "--wide")
	if code != 0 || strings.Contains(out, "THE-SECRET-BODY") || !strings.Contains(out, "refused") || !strings.Contains(out, "control character in name") {
		t.Errorf("wide: %d %q", code, out)
	}
	_, js, _ := runInbox(b, cliframe.Global{JSON: true})
	if strings.Contains(js, "THE-SECRET-BODY") {
		t.Errorf("the JSON carries the body: %s", js)
	}
	var o struct {
		Refused  int
		Messages []map[string]any
	}
	if err := json.Unmarshal([]byte(js), &o); err != nil || o.Refused != 1 || len(o.Messages) != 3 {
		t.Fatalf("%v %s", err, js)
	}
	m := o.Messages[2]
	want := map[string]any{"number": 3.0, "from": "?", "sent": ago(time.Hour).Format(time.RFC3339), "state": "refused", "urgent": false, "kind": "", "trust": "refused", "preview": "", "reason": "control character in name"}
	if !reflect.DeepEqual(m, want) {
		t.Errorf("refused entry %v\nwant %v", m, want)
	}
	if _, has := o.Messages[0]["reason"]; has {
		t.Errorf("a message that was not refused has a reason: %v", o.Messages[0])
	}
	// with none refused: no `, N refused` in the header, and `refused` is 0 in the JSON
	_, out, _ = runInbox(specBox(), cliframe.Global{})
	if strings.Contains(out, "refused") {
		t.Errorf("no refused message, but %q", out)
	}
	_, js, _ = runInbox(specBox(), cliframe.Global{JSON: true})
	if !strings.Contains(js, `"refused":0`) {
		t.Errorf("refused is not always present: %s", js)
	}
}

// A refused message is no part of what is waiting: it is listed and counted in the total, and nowhere else.
func TestInboxRefusedIsNotWaiting(t *testing.T) {
	_, out, _ := runInbox(refusedBox(), cliframe.Global{})
	if !strings.HasPrefix(out, "3 messages for acme.demo.alice, 1 new, 0 urgent, 1 refused.\n") {
		t.Errorf("%q", out)
	}
}

// mash read of a refused message is the refusal and its class, never the body, in both doors (TO-3).
func TestReadRefusedGivesTheClassAlone(t *testing.T) {
	for _, tc := range []struct{ class, want string }{
		{"control character in name", "error: message 3 was refused: control character in name\nhint: mash doctor\n"},
		{"not verified", "error: message 3 was refused: it was not verified\nhint: mash doctor\n"},
		{"", "error: message 3 was refused: it was not verified\nhint: mash doctor\n"},
	} {
		rb := readBox()
		rb.err = cmdcore.RefusedFor(3, tc.class)
		code, out, errs := runRead(rb, cliframe.Global{}, "3")
		if code != 1 || out != "" || errs != tc.want {
			t.Errorf("%q: %d %q %q", tc.class, code, out, errs)
		}
		code, out, errs = runRead(rb, cliframe.Global{JSON: true}, "3")
		if code != 1 || !strings.Contains(out, "was refused") || strings.Contains(out, `"body"`) {
			t.Errorf("%q json: %d %q %q", tc.class, code, out, errs)
		}
	}
}

// A given "after", even 0, reaches the service as FromStart; an absent one does not.
func TestInboxToolAfterZeroIsFromStart(t *testing.T) {
	for _, c := range []struct {
		args string
		want cmds.InboxQuery
	}{
		{`{"after":0}`, cmds.InboxQuery{Limit: 20, FromStart: true}},
		{`{"after":3}`, cmds.InboxQuery{Limit: 20, After: 3, FromStart: true}},
		{`{}`, cmds.InboxQuery{Limit: 20}},
	} {
		b := specBox()
		tool := cmdcore.MCPTool(cmds.Inbox, mailEnv(b))
		if _, _, err := tool.CallStructured(context.Background(), json.RawMessage(c.args)); err != nil {
			t.Fatal(err)
		}
		if len(b.asked) != 1 || b.asked[0] != c.want {
			t.Errorf("%s: asked %+v, want %+v", c.args, b.asked, c.want)
		}
	}
}

// A long address a refused message claims is cut in the table, so that it does not widen the columns until the other
// rows' previews are no longer cut; --json and --wide keep it whole.
func TestInboxLongClaimedAddressIsCutInTheTable(t *testing.T) {
	long := "a-very-long-owner-name.a-very-long-group.a-very-long-name"
	b := specBox()
	b.view.Messages[0].Body = strings.Repeat("word ", 40)
	b.view.Messages[1] = cmds.MailItem{Number: 2, From: "?", Sent: ago(time.Hour), Trust: "refused", Refused: "not verified", ClaimedFrom: long}
	_, out, _ := runInbox(b, cliframe.Global{})
	for _, l := range strings.Split(out, "\n") {
		if utf8.RuneCountInString(l) >= 80 {
			t.Errorf("%d columns: %q", utf8.RuneCountInString(l), l)
		}
	}
	if !strings.Contains(out, "says: a-very-") || strings.Contains(out, long) {
		t.Errorf("table:\n%s", out)
	}
	if _, js, _ := runInbox(b, cliframe.Global{JSON: true}); !strings.Contains(js, `"claimed_from":"`+long+`"`) || !strings.Contains(js, "…") {
		t.Errorf("--json: %s", js)
	}
	if _, wide, _ := runInbox(b, cliframe.Global{}, "--wide"); !strings.Contains(wide, "says: "+long) {
		t.Errorf("--wide:\n%s", wide)
	}
}
