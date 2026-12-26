package delivery

// ClaudeSessionID is the session id of the Claude Code session that started this process, from
// CLAUDE_CODE_SESSION_ID (ADR 0092); empty when it is not set.
func ClaudeSessionID(env func(string) string) string {
	return env("CLAUDE_CODE_SESSION_ID")
}
