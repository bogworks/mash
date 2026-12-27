package endpoint

import (
	"context"

	"github.com/bogworks/mash/internal/delivery"
)

// StartService is StartServiceAs as `mash serve` calls it, for Claude Code.
func (e *Endpoint) StartService(ctx context.Context, onPrompt func(PromptEvent)) error {
	name, description := delivery.ClaudeAgent(e.Display())
	return e.StartServiceAs(ctx, Agent{Name: name, Description: description}, onPrompt)
}
