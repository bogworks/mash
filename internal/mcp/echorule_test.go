package mcp

import (
	"encoding/json"
	"strings"
	"testing"
)

// An unknown tool, method or events argument an agent names goes through the echo rule. All fake.
func TestUnknownNamesNeverPrintASecret(t *testing.T) {
	const w = "eyJFAKEnotarealtoken"
	h := start(t, []Tool{echoTool()})
	h.initialize(t)
	for _, msg := range []string{
		`{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"` + w + `"}}`,
		`{"jsonrpc":"2.0","id":8,"method":"` + w + `"}`,
	} {
		h.send(t, msg)
		b, err := json.Marshal(h.next(t))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(strings.ToUpper(string(b)), "FAKE") {
			t.Errorf("%s: %s", msg, b)
		}
	}
	if _, err := parseArgs(json.RawMessage(`{"` + w + `":1}`)); err == nil || strings.Contains(strings.ToUpper(err.Error()), "FAKE") {
		t.Errorf("events argument: %v", err)
	}
}
