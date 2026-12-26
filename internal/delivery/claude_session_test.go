package delivery

import "testing"

func TestClaudeSessionID(t *testing.T) {
	env := func(vars map[string]string) func(string) string {
		return func(k string) string { return vars[k] }
	}
	if got := ClaudeSessionID(env(map[string]string{"CLAUDE_CODE_SESSION_ID": "sess-1"})); got != "sess-1" {
		t.Fatalf("session id %q", got)
	}
	if got := ClaudeSessionID(env(nil)); got != "" {
		t.Fatalf("session id without the variable %q", got)
	}
}
