package endpoint

import (
	"fmt"
	"time"

	"github.com/bogworks/mash/internal/sap"
)

// NotOnlineError is a prompt's discovery that no registration answered. Cause is the context's error when the context
// ended the wait, else nil; the text, which the commands print, is the same.
type NotOnlineError struct {
	Name  string // the recipient's directory key
	Cause error
}

func (e *NotOnlineError) Error() string {
	return fmt.Sprintf("mash: %s is not online (no SAP registration answered)", sap.Display(e.Name))
}

func (e *NotOnlineError) Unwrap() error { return e.Cause }

// PromptUnsentError is a prompt that was not published because the caller's context had ended. Only an endpoint opened
// with ClientOptions.EndDiscoveryWithContext returns it.
type PromptUnsentError struct{ Err error }

func (e *PromptUnsentError) Error() string { return "mash: the prompt was not sent: " + e.Err.Error() }

func (e *PromptUnsentError) Unwrap() error { return e.Err }

// PromptRefusedError is the error chunk the other side ended a prompt with. Both fields are the other side's text.
type PromptRefusedError struct{ Code, Desc string }

func (e *PromptRefusedError) Error() string {
	return fmt.Sprintf("mash: prompt refused: %s %s", e.Code, e.Desc)
}

// PromptSilentError is a published prompt whose answer did not come to its end. Err is why the wait ended; Ctx is the
// context's error when the context ended it, else nil. The other side may have got the prompt.
type PromptSilentError struct {
	Wait     time.Duration
	Err, Ctx error
}

func (e *PromptSilentError) Error() string {
	return fmt.Sprintf("mash: prompt: no reply chunk within %s: %v", e.Wait, e.Err)
}

func (e *PromptSilentError) Unwrap() []error {
	if e.Ctx == nil {
		return []error{e.Err}
	}
	return []error{e.Err, e.Ctx}
}
