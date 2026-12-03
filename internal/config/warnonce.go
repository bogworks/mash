package config

import (
	"fmt"
	"io"
	"os"
	"sync"
)

// NewOnceWarner returns a function that writes "warning: <text>" and a newline to w the first time it is given a
// distinct text, and nothing after that. A check that runs again in one process, on the same folder or file, so
// speaks once. The function is safe for concurrent use.
func NewOnceWarner(w io.Writer) func(format string, args ...any) {
	var mu sync.Mutex
	seen := map[string]bool{}
	return func(format string, args ...any) {
		msg := fmt.Sprintf(format, args...)
		mu.Lock()
		defer mu.Unlock()
		if seen[msg] {
			return
		}
		seen[msg] = true
		fmt.Fprintf(w, "warning: %s\n", msg)
	}
}

// Warnf reports a protection that guards only the person from their own setup (decision 330): it prints a warning
// on standard error, once per distinct text per process, and the operation goes ahead. A test replaces it.
var Warnf = NewOnceWarner(os.Stderr)
