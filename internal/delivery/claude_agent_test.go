package delivery

import "testing"

func TestClaudeAgent(t *testing.T) {
	name, description := ClaudeAgent("acme.dev.alice")
	if name != "claude-code" || description != "Claude Code (mash): acme.dev.alice" {
		t.Fatalf("%q %q", name, description)
	}
}
