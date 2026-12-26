package delivery

import "github.com/bogworks/mash/internal/sap"

// ClaudeAgent is the agent name and description a Claude Code session's SAP service shows. address is the endpoint's.
func ClaudeAgent(address string) (name, description string) {
	return sap.AgentName, "Claude Code (mash): " + address
}
