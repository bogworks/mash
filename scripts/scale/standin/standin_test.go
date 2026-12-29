package main

import (
	"bytes"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/bogworks/mash/internal/kind"
	"github.com/bogworks/mash/internal/render"
	"github.com/bogworks/mash/internal/sap"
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
	if a.Number != 3 || a.From != "alice.g1.n001" || a.Trust != "verified" || a.Kind != "task" || a.mark() != "m1" || a.Redelivered {
		t.Errorf("first: %+v", a)
	}
	if bodyHash(a.Body) != bodyHash(body) {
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
	if !ok || m.Number != 7 || m.From != "alice.g1.n001" || m.Kind != "task" || m.Body != "m7\n\nend" || m.mark() != "m7" {
		t.Fatalf("%v %+v", ok, m)
	}
	if _, ok := parseRead("no message 7"); ok {
		t.Error("a refusal read as a message")
	}
}

func TestLedger(t *testing.T) {
	var b bytes.Buffer
	l := &ledger{w: &b, endpoint: "alice.g1.n001"}
	s := newSession(config{Endpoint: "alice.g1.n001"}, plugin{}, l, &b)
	m := message{Number: 2, From: "alice.g1.n002", Body: "m\nsecret text"}
	s.arrived(m, "hook")
	s.arrived(m, "read") // a repeat is recorded again
	l.fail(errString("seed SUAIBDPBAUTWCWBKIO6XHQNINK5FWJW4OHLXC3HQ2KFE4PEJUA44CNHTC4 here"))
	lines := strings.Split(strings.TrimSpace(b.String()), "\n")
	if len(lines) != 3 {
		t.Fatalf("%q", b.String())
	}
	var e Event
	if err := json.Unmarshal([]byte(lines[1]), &e); err != nil {
		t.Fatal(err)
	}
	if e.Event != evArrived || e.Order != 2 || e.Mark != "m" || e.Hash != bodyHash(m.Body) || e.To != "alice.g1.n001" || e.Via != "read" {
		t.Errorf("%+v", e)
	}
	if strings.Contains(b.String(), "secret text") || strings.Contains(b.String(), "SUAIB") {
		t.Errorf("a body or a seed is in the ledger: %s", b.String())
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
