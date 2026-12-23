package policyapply

import (
	"encoding/json"
	"sort"
	"time"

	"github.com/bogworks/mash/internal/listset"
)

// State is where a generation stands.
type State string

// The states. Gate gives applied or partial; Run gives refused and applying; Apply with DryRun gives dry-run, and unchanged for the content in force.
const (
	// StateRefused: the list set was refused before any push.
	StateRefused State = "refused"
	// StateApplying: a push is in progress.
	StateApplying State = "applying"
	// StateApplied: every check holds and every server holds the generation.
	StateApplied State = "applied"
	// StatePartial: not applied. Servers may differ, or a check failed.
	StatePartial State = "partial"
	// StateDryRun: the list set was planned and nothing was pushed (Apply with DryRun).
	StateDryRun State = "dry-run"
	// StateUnchanged: the list set has the content of the generation in force (REQ-011). Apply uses no generation
	// and pushes nothing; it proved the in-force generation again on every server (partial when it could not).
	StateUnchanged State = "unchanged"
)

// The checks a Failure names.
const (
	CheckServerSet  = "server_set"
	CheckGeneration = "generation"
	CheckWitness    = "witness"
	CheckRefused    = "refused"
	CheckPush       = "push"
	// CheckProvision is a provisioning step that failed after the gate applied (RunOrdered): nothing was committed.
	CheckProvision = "provision"
	// CheckFence: the BeforeWrite hook refused a protected write (the caller's lock may have expired); the
	// detail names the step. Whatever was pushed before it stays as it is and the generation is pending.
	CheckFence = "fence"
	// CheckProof: the server was not proved to apply the record that was pushed (apply.Prove); the detail is the
	// reason. A failure without a server says which servers were proved, and by which record.
	CheckProof = "proof"
)

// NoSignersDetail is the detail of the generation failure when the target has no expected signing keys.
const NoSignersDetail = "no expected signing keys"

// ServerGeneration is the generation one server holds; Generation is nil (JSON null) when it is unknown.
type ServerGeneration struct {
	Server     string  `json:"server"`
	Generation *uint64 `json:"generation"`
}

// Failure is one failed check. Server or Sender is empty when the check does not name one.
type Failure struct {
	Server string `json:"server"`
	Sender string `json:"sender"`
	Check  string `json:"check"`
	Detail string `json:"detail"`
}

// Proof says which servers a write was proved on: ByApplied by the account record each applies, ByStored by the
// stored record, for a server that has not loaded the account. Server names are those of the write proof.
type Proof struct {
	ByApplied []string `json:"by_applied"`
	ByStored  []string `json:"by_stored"`
}

// Status is the applied-policy report. InForce is true only when State is applied: otherwise no account-wide policy
// is in force. Its JSON is stable: snake_case, slices never null and sorted.
type Status struct {
	Generation uint64             `json:"generation"`
	Content    string             `json:"content"`
	Signed     string             `json:"signed"`
	State      State              `json:"state"`
	Refusals   []listset.Refusal  `json:"refusals"`
	Servers    []ServerGeneration `json:"servers"`
	Failing    []Failure          `json:"failing"`
	InForce    bool               `json:"in_force"`
	Proof      *Proof             `json:"proof,omitempty"`
	// Rejected is set when the push of this run was answered with OK and every server that has loaded the account still
	// applies the record before it (PartialWriteError.KeptPrevious). It is not stored.
	Rejected  *PartialWriteError `json:"-"`
	UpdatedAt string             `json:"updated_at"`
}

// MarshalJSON writes the stable form: nil slices become [] and the slices are sorted.
func (s Status) MarshalJSON() ([]byte, error) {
	type plain Status
	p := plain(s)
	p.Refusals = append([]listset.Refusal{}, s.Refusals...)
	p.Servers = append([]ServerGeneration{}, s.Servers...)
	sort.SliceStable(p.Servers, func(i, j int) bool { return p.Servers[i].Server < p.Servers[j].Server })
	p.Failing = append([]Failure{}, s.Failing...)
	sortFailures(p.Failing)
	if s.Proof != nil {
		p.Proof = &Proof{ByApplied: append([]string{}, s.Proof.ByApplied...), ByStored: append([]string{}, s.Proof.ByStored...)}
		sort.Strings(p.Proof.ByApplied)
		sort.Strings(p.Proof.ByStored)
	}
	return json.Marshal(p)
}

func sortFailures(f []Failure) {
	sort.SliceStable(f, func(i, j int) bool {
		a, b := f[i], f[j]
		if a.Server != b.Server {
			return a.Server < b.Server
		}
		if a.Sender != b.Sender {
			return a.Sender < b.Sender
		}
		if a.Check != b.Check {
			return a.Check < b.Check
		}
		return a.Detail < b.Detail
	})
}

func newStatus(rec listset.Record, state State, now func() time.Time) Status {
	if now == nil {
		now = time.Now
	}
	return Status{
		Generation: rec.Generation,
		Content:    rec.Content.String(),
		Signed:     rec.Signed.String(),
		State:      state,
		UpdatedAt:  now().UTC().Format(time.RFC3339),
	}
}
