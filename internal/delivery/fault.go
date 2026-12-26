package delivery

import (
	"fmt"
	"sync"
)

// SpoolFault is the spool failure in force, for the status tool and the report callback. Its zero value is ready. It
// holds a mutex: never copy it.
type SpoolFault struct {
	mu     sync.Mutex
	err    string
	report func(msg string) // called once when a fault starts
}

// OnStart registers report, called with the plain-text notice each time a spool fault starts.
func (f *SpoolFault) OnStart(report func(msg string)) {
	f.mu.Lock()
	f.report = report
	f.mu.Unlock()
}

// Note records that the spool is failing with err, which is not nil, and reports it once per spell.
func (f *SpoolFault) Note(err error) {
	f.mu.Lock()
	first := f.err == ""
	f.err = err.Error()
	report := f.report
	f.mu.Unlock()
	if first && report != nil {
		report(SpoolFaultText(err))
	}
}

// Clear ends the spell: the spool works again.
func (f *SpoolFault) Clear() {
	f.mu.Lock()
	f.err = ""
	f.mu.Unlock()
}

// Line is the status tool's line for a failing spool. ok is false when the spool is not failing.
func (f *SpoolFault) Line() (line string, ok bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err == "" {
		return "", false
	}
	return "spool: FAILING - " + SpoolFaultText(fmt.Errorf("%s", f.err)), true
}

// SpoolFaultText is the notice for a spool failing with err.
func SpoolFaultText(err error) string {
	return fmt.Sprintf("mail is being held unacked in the inbox because the spool is failing: %v; read it with the inbox and read tools; it is delivered once the spool recovers", err)
}
