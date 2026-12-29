package record

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"time"
)

// SchemaVersion is the version of the record file that this package writes and reads.
const SchemaVersion = 1

// Status is the outcome of one check.
type Status string

// The statuses. A check that ran and could not be made is a Fail; NotRun is a check the run never got to.
const (
	Pass   Status = "PASS"
	Fail   Status = "FAIL"
	NotRun Status = "NOT RUN"
)

// Result is the outcome of a run.
type Result string

// The results. Pass and Fail are spelled like the statuses.
const (
	Passed         Result = "PASS"
	Failed         Result = "FAIL"
	CouldNotDecide Result = "COULD NOT DECIDE"
)

// ExitCode is the exit code of a run with this result: 0 PASS, 1 FAIL, 4 anything else.
func (r Result) ExitCode() int {
	switch r {
	case Passed:
		return 0
	case Failed:
		return 1
	}
	return 4
}

// Check is one of the six checks of a run.
type Check struct {
	ID     Phase  `json:"id"`
	Status Status `json:"status"`
	Detail string `json:"detail,omitempty"` // the whole of it: the output may cut a long list, the record does not
}

// NewChecks returns the six checks, none run yet.
func NewChecks() []Check {
	var out []Check
	for _, ph := range Phases() {
		out = append(out, Check{ID: ph, Status: NotRun})
	}
	return out
}

// Verdict is the result that six checks give: FAIL if any failed, PASS if all six passed, else COULD NOT DECIDE. A run
// that was interrupted or could not be set up may still say COULD NOT DECIDE when all passed.
func Verdict(checks []Check) Result {
	passed := map[Phase]bool{}
	for _, c := range checks {
		switch c.Status {
		case Fail:
			return Failed
		case Pass:
			passed[c.ID] = true
		}
	}
	for _, ph := range Phases() {
		if !passed[ph] {
			return CouldNotDecide
		}
	}
	return Passed
}

// Machine is one machine that held endpoints. Which ones is what Endpoints says for the profile.
type Machine struct {
	Number int    `json:"number"` // 1 to Profile.Machines
	Host   string `json:"host"`   // the host it ran on
}

// Measurement is something the run reports and does not judge, such as the peak memory of a container.
type Measurement struct {
	Name  string `json:"name"`
	Value string `json:"value"`
	Unit  string `json:"unit,omitempty"`
}

// Record is the record file of one run.
type Record struct {
	Schema       int               `json:"schema"`
	Commit       string            `json:"commit"`   // the full commit id, 40 hex digits
	Binaries     map[string]string `json:"binaries"` // name to sha256 of each binary that ran
	RunID        string            `json:"run_id"`
	Profile      Profile           `json:"profile"`
	Machines     []Machine         `json:"machines"`
	Start        time.Time         `json:"start"`
	End          time.Time         `json:"end"`
	Checks       []Check           `json:"checks"` // the six, in the order of Phases
	Result       Result            `json:"result"`
	Measurements []Measurement     `json:"measurements,omitempty"`
}

// Validate reports a record that does not hang together. It does not say whether a record is good enough for a release:
// the commit, the binaries and the profile are for the release check to compare.
func (r Record) Validate() error {
	if r.Schema != SchemaVersion {
		return fmt.Errorf("record: schema %d, want %d", r.Schema, SchemaVersion)
	}
	if !isHex(r.Commit, 40) {
		return errors.New("record: commit is not a full commit id")
	}
	if r.RunID == "" {
		return errors.New("record: no run id")
	}
	if err := r.Profile.Validate(); err != nil {
		return fmt.Errorf("record: %w", err)
	}
	for name, sum := range r.Binaries {
		if name == "" || !isSHA256(sum) {
			return fmt.Errorf("record: binary %q has no sha256", name)
		}
	}
	if r.Start.IsZero() || r.End.Before(r.Start) {
		return errors.New("record: no start, or an end before it")
	}
	if !slices.EqualFunc(r.Checks, Phases(), func(c Check, ph Phase) bool { return c.ID == ph }) {
		return errors.New("record: the checks are not the six, in order")
	}
	for _, c := range r.Checks {
		if c.Status != Pass && c.Status != Fail && c.Status != NotRun {
			return fmt.Errorf("record: check %s has status %q", c.ID, c.Status)
		}
	}
	switch v := Verdict(r.Checks); {
	case r.Result != Passed && r.Result != Failed && r.Result != CouldNotDecide:
		return fmt.Errorf("record: result %q", r.Result)
	case r.Result == Passed && v != Passed:
		return errors.New("record: PASS with a check that did not pass")
	case v == Failed && r.Result != Failed:
		return errors.New("record: a check failed and the result is not FAIL")
	}
	seen := map[int]bool{}
	for _, m := range r.Machines {
		if m.Number < 1 || m.Number > r.Profile.Machines || seen[m.Number] || m.Host == "" {
			return fmt.Errorf("record: machine %d on host %q: out of range, listed twice or no host", m.Number, m.Host)
		}
		seen[m.Number] = true
	}
	if r.Result == Passed && (len(r.Binaries) == 0 || len(seen) != r.Profile.Machines) {
		return errors.New("record: PASS without binaries or every machine")
	}
	return nil
}

func encodeRecord(r Record) ([]byte, error) {
	r.Start, r.End = r.Start.UTC(), r.End.UTC()
	b, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return nil, err
	}
	// As for a ledger line: text that is not valid UTF-8 changes on the first pass.
	var again Record
	if err := decodeStrict(b, &again); err != nil {
		return nil, err
	}
	b, err = json.MarshalIndent(again, "", "  ")
	return append(b, '\n'), err
}

// WriteFile writes the record so that path holds the old content or the whole new one, never a part. It sets Schema.
// A record that does not validate is not written.
func WriteFile(path string, r Record) (err error) {
	r.Schema = SchemaVersion
	if err := r.Validate(); err != nil {
		return err
	}
	data, err := encodeRecord(r)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".record-*")
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_ = tmp.Close()
			_ = os.Remove(tmp.Name())
		}
	}()
	if _, err = tmp.Write(data); err != nil {
		return err
	}
	if err = tmp.Chmod(0o644); err != nil {
		return err
	}
	if err = tmp.Sync(); err != nil {
		return err
	}
	if err = tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// ReadFile reads a record. It refuses another schema version, a file that is not exactly as WriteFile writes it (torn,
// edited by hand, with an unknown or repeated field) and a record that does not validate.
func ReadFile(path string) (Record, error) {
	var r Record
	data, err := os.ReadFile(path)
	if err != nil {
		return r, err
	}
	var head struct {
		Schema int `json:"schema"`
	}
	if err := json.Unmarshal(data, &head); err != nil {
		return r, fmt.Errorf("%s: %w", path, err)
	}
	if head.Schema != SchemaVersion {
		return r, fmt.Errorf("%s: schema %d, want %d", path, head.Schema, SchemaVersion)
	}
	if err := decodeStrict(data, &r); err != nil {
		return Record{}, fmt.Errorf("%s: %w", path, err)
	}
	want, err := encodeRecord(r)
	if err != nil {
		return Record{}, fmt.Errorf("%s: %w", path, err)
	}
	if !bytes.Equal(data, want) {
		return Record{}, fmt.Errorf("%s: not as the writer writes it", path)
	}
	if err := r.Validate(); err != nil {
		return Record{}, fmt.Errorf("%s: %w", path, err)
	}
	return r, nil
}
