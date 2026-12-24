package apply

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/nats-io/jwt/v2"

	"github.com/bogworks/mash/internal/config"
)

// Applied is one server's answer to the account INFO request ($SYS.REQ.ACCOUNT.<account>.INFO): the account record
// the server is applying now, from its running state.
type Applied struct {
	// Name is the name the server reports ("" when it gave none).
	Name string
	// JWT is the record the server applies. It is "" unless the server answered with one.
	JWT string
	// NotLoaded says the server answered that it has not loaded the account (no user of the account has connected to
	// it since it started), so it has no applied record to show.
	NotLoaded bool
	// Err is any other error the server answered with ("" when none).
	Err string
}

// Loaded says the server answered with the record it applies.
func (a Applied) Loaded() bool { return a.JWT != "" && !a.NotLoaded && a.Err == "" }

// ServerView is what a write is proved with: the applied record of each server and the stored record the claims
// lookup returns. Resolver, and policyapply's Cluster, provide it.
type ServerView interface {
	// AppliedAll returns, per server ID, what the server answered to the account INFO request, collecting every
	// reply within a fixed wait. A server that did not answer is absent.
	AppliedAll(ctx context.Context, account string) (map[string]Applied, error)
	// LookupAll returns the stored record of every server that answered the claims lookup, one entry per reply. The
	// proof asks with LookupFullWindow: every reply within a fixed wait, never an early stop at a count.
	LookupAll(ctx context.Context, account string, expect int) ([]string, error)
}

// WriteProof is the outcome of proving a write: the servers proved by the record they apply, the servers proved by
// their stored record (those that have not loaded the account), and, for every other server of the write, the plain
// reason it is not proved.
type WriteProof struct {
	ByApplied []string
	ByStored  []string
	NotProved map[string]string // server -> reason
	// AppliesOther is, for each server of NotProved that applies a record other than the pushed one, that record.
	AppliesOther map[string]string // server -> token
	// Unidentified is how many more servers answered the lookup of the stored record than are judged: responders that
	// are neither listed nor answered the INFO request, so what they apply is not known. 0 when it was not asked.
	Unidentified int
}

// All reports whether every server of the write is proved. A proof of no server is not a proof.
func (p WriteProof) All() bool { return len(p.NotProved) == 0 && len(p.ByApplied)+len(p.ByStored) > 0 }

// Proved is the number of servers proved by either record.
func (p WriteProof) Proved() int { return len(p.ByApplied) + len(p.ByStored) }

// CheckBeforePush is the local check of a record before it is pushed: its issuer and signature must be the operator
// key, or a signing key the operator permits (VerifyAccountJWT). A record that fails is never pushed.
func CheckBeforePush(token, account string, trust Trust) error {
	if _, err := VerifyAccountJWT(token, account, trust); err != nil {
		return fmt.Errorf("the account record to push fails the local check: %w", err)
	}
	return nil
}

// Prove proves that every server is applying the pushed record. The servers judged are the listed ones and every
// server that answers the INFO request (over its full window); replies are matched to listed servers by ID. A server that answers the INFO
// request with a record is proved when that record is exactly the pushed record, byte for byte ("applied record"; a
// record with the same jti but another token is not). A server that
// answers that it has not loaded the account is proved when the stored record is the pushed one byte for byte
// ("stored record"). The claims lookup replies carry no server ID, so they are tied to the judged set by count: the
// lookup is collected over the full window (LookupFullWindow), and a not-loaded server is proved by stored record only
// when the number of replies equals the number of judged servers exactly and every reply is the pushed record byte for
// byte. Fewer replies, or more (an unidentified responder), prove none. When the pushed record fails the local check, no server is proved by either path. Any other
// case is not proved (see decideProof). A stored-record lookup that returns an error (a dropped reply) is an error, not a proof.
func Prove(ctx context.Context, v ServerView, account, pushed string, listed []ServerRef, trust Trust) (WriteProof, error) {
	want, err := jwt.DecodeAccountClaims(pushed)
	if err != nil {
		return WriteProof{}, fmt.Errorf("the pushed account record does not decode: %w", err)
	}
	if want.Subject != account {
		return WriteProof{}, fmt.Errorf("the pushed record is for account %s, not %s", want.Subject, account)
	}
	applied, err := v.AppliedAll(ctx, account)
	if err != nil && len(applied) == 0 {
		return WriteProof{}, fmt.Errorf("asking the servers for the account record they apply: %w", err)
	}
	var stored []string
	for _, a := range applied {
		if a.NotLoaded {
			// A server that has not loaded the account has only its stored record to show.
			stored, err = v.LookupAll(ctx, account, LookupFullWindow)
			if err != nil {
				return WriteProof{}, fmt.Errorf("reading the servers' stored account record: %w", err)
			}
			break
		}
	}
	return decideProof(pushed, account, listed, applied, stored, trust)
}

// judgedServer is one server decideProof judges: a listed server, a responder, or both.
type judgedServer struct {
	ID, Name string
	Reply    *Applied
}

// judgedServers is the listed servers joined with every server that answered, by ID.
func judgedServers(listed []ServerRef, applied map[string]Applied) []judgedServer {
	var out []judgedServer
	seen := map[string]bool{}
	for _, s := range listed {
		key := s.ID
		if key == "" {
			key = "\x00" + s.Name
		}
		if seen[key] {
			continue
		}
		seen[key] = true
		j := judgedServer{ID: s.ID, Name: s.Name}
		if a, ok := applied[s.ID]; ok && s.ID != "" {
			j.Reply = &a
			if j.Name == "" {
				j.Name = a.Name
			}
		}
		out = append(out, j)
	}
	for id, a := range applied {
		if !seen[id] {
			a := a
			out = append(out, judgedServer{ID: id, Name: a.Name, Reply: &a})
		}
	}
	return out
}

// serverLabels is the text shown for each judged server: its name, or `name (id)` when two judged servers share the
// name, or the id when it has none.
func serverLabels(js []judgedServer) []string {
	count := map[string]int{}
	for _, j := range js {
		count[j.Name]++
	}
	out := make([]string, len(js))
	for i, j := range js {
		switch {
		case j.Name == "" && j.ID == "":
			out[i] = "(unnamed server)"
		case j.Name == "":
			out[i] = j.ID
		case count[j.Name] > 1 && j.ID != "":
			out[i] = j.Name + " (" + j.ID + ")"
		default:
			out[i] = j.Name
		}
	}
	return out
}

// decideProof is the pure decision of Prove.
//
// The claims lookup is a fan-out request and its replies are a bare record with no server name (nats-server
// accounts.go, the directory resolver's lookup handler), so a stored record cannot be paired with the server that
// holds it. A server that has not loaded the account is therefore proved by its stored record only when every lookup
// reply is the pushed record byte for byte and exactly as many servers replied as are judged: then the reply of that
// server is among them and equals the pushed record. More replies than judged servers means a responder that is
// neither listed nor answered the INFO request, so the count no longer ties replies to the judged set.
func decideProof(pushed, account string, listed []ServerRef, applied map[string]Applied, stored []string, trust Trust) (WriteProof, error) {
	want, err := jwt.DecodeAccountClaims(pushed)
	if err != nil {
		return WriteProof{}, fmt.Errorf("the pushed account record does not decode: %w", err)
	}
	if want.Subject != account {
		return WriteProof{}, fmt.Errorf("the pushed record is for account %s, not %s", want.Subject, account)
	}
	js := judgedServers(listed, applied)
	labels := serverLabels(js)
	order := make([]int, len(js))
	for i := range order {
		order[i] = i
	}
	sort.Slice(order, func(x, y int) bool { return labels[order[x]] < labels[order[y]] })
	// A pushed record that fails the local check is proved on no server, applied or stored.
	if localErr := CheckBeforePush(pushed, account, trust); localErr != nil {
		why := "the pushed record fails the local check: " + strings.TrimPrefix(localErr.Error(), "the account record to push fails the local check: ")
		p := WriteProof{NotProved: map[string]string{}}
		for _, i := range order {
			p.NotProved[labels[i]] = why
		}
		return p, nil
	}
	// The stored record counts only when every reply is the pushed one.
	storedWhy := ""
	switch {
	case len(stored) < len(js):
		storedWhy = fmt.Sprintf("has not loaded the account, and only %d of %d servers answered the lookup of the stored record", len(stored), len(js))
	case len(stored) > len(js):
		storedWhy = fmt.Sprintf("has not loaded the account, and %d servers answered the lookup of the stored record but only %d are judged: %d unidentified responder(s)", len(stored), len(js), len(stored)-len(js))
	default:
		for _, t := range stored {
			if t != pushed {
				storedWhy = "has not loaded the account, and a stored record is not the pushed one"
				break
			}
		}
	}
	p := WriteProof{NotProved: map[string]string{}, Unidentified: max(0, len(stored)-len(js))}
	for _, i := range order {
		n := labels[i]
		if js[i].Reply == nil {
			p.NotProved[n] = "did not answer"
			continue
		}
		a := *js[i].Reply
		switch {
		case a.Err != "":
			p.NotProved[n] = "answered with an error: " + a.Err
		case a.NotLoaded:
			if storedWhy != "" {
				p.NotProved[n] = storedWhy
			} else {
				p.ByStored = append(p.ByStored, n)
			}
		case a.JWT == "":
			p.NotProved[n] = "answered with no record"
		default:
			got, derr := jwt.DecodeAccountClaims(a.JWT)
			switch {
			case derr != nil:
				p.NotProved[n] = "answered with a record that does not decode"
			case a.JWT != pushed:
				p.NotProved[n] = "applies another record (jti " + ShortJTI(got.ID) + ")"
				if p.AppliesOther == nil {
					p.AppliesOther = map[string]string{}
				}
				p.AppliesOther[n] = a.JWT
			default:
				p.ByApplied = append(p.ByApplied, n)
			}
		}
	}
	return p, nil
}

// KeptPrevious reports whether the proof wp of a push shows that no server applied it: none applies the pushed record,
// at least one has loaded the account, every one that has applies exactly from, the record the push was built from, and
// every other one has not loaded it. An unidentified responder may apply the pushed record, so with one it shows
// nothing. It reads wp only, so the verdict is of one moment. The whole token is compared, never the jti.
func KeptPrevious(wp WriteProof, from string) bool {
	if len(wp.ByApplied) > 0 || len(wp.AppliesOther) == 0 || wp.Unidentified > 0 {
		return false
	}
	for srv, why := range wp.NotProved {
		if tok, loaded := wp.AppliesOther[srv]; loaded {
			if tok != from {
				return false
			}
		} else if !strings.HasPrefix(why, "has not loaded the account") {
			return false
		}
	}
	return true
}

// ShortJTI is the first characters of a record ID, enough to tell two records apart in a message.
func ShortJTI(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}

// ProvedLines are the two short lines that say which servers were proved by the applied record and which by the
// stored record; a list that is empty gets no line.
func (p WriteProof) ProvedLines() []string {
	var out []string
	if len(p.ByApplied) > 0 {
		out = append(out, "proved by applied record: "+cleanNames(p.ByApplied))
	}
	if len(p.ByStored) > 0 {
		out = append(out, "proved by stored record: "+cleanNames(p.ByStored))
	}
	return out
}

func cleanNames(l []string) string {
	c := make([]string, len(l))
	for i, s := range l {
		c[i] = config.Clean(s)
	}
	return strings.Join(c, ", ")
}
