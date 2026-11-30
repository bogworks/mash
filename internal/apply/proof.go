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
	// AppliedAll returns, per server name, what the server answered to the account INFO request. expect is how many
	// servers are known (0: unknown, so only a quiet period ends the wait). A server that did not answer is absent.
	AppliedAll(ctx context.Context, account string, expect int) (map[string]Applied, error)
	// LookupAll returns the stored record of every server that answered the claims lookup, one entry per reply.
	LookupAll(ctx context.Context, account string, expect int) ([]string, error)
}

// WriteProof is the outcome of proving a write: the servers proved by the record they apply, the servers proved by
// their stored record (those that have not loaded the account), and, for every other server of the write, the plain
// reason it is not proved.
type WriteProof struct {
	ByApplied []string
	ByStored  []string
	NotProved map[string]string // server -> reason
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

// Prove proves, for every server in servers, that it is applying the pushed record. A server that answers the INFO
// request with a record is proved when that record's jti is the pushed record's jti ("applied record"). A server that
// answers that it has not loaded the account is proved when the stored record is the pushed one byte for byte and
// the pushed record passes the local check ("stored record"). Any other case is not proved (see decideProof).
func Prove(ctx context.Context, v ServerView, account, pushed string, servers []string, trust Trust) (WriteProof, error) {
	want, err := jwt.DecodeAccountClaims(pushed)
	if err != nil {
		return WriteProof{}, fmt.Errorf("the pushed account record does not decode: %w", err)
	}
	if want.Subject != account {
		return WriteProof{}, fmt.Errorf("the pushed record is for account %s, not %s", want.Subject, account)
	}
	applied, err := v.AppliedAll(ctx, account, len(servers))
	if err != nil && len(applied) == 0 {
		return WriteProof{}, fmt.Errorf("asking the servers for the account record they apply: %w", err)
	}
	var stored []string
	for _, s := range servers {
		if a, ok := applied[s]; ok && a.NotLoaded {
			// A server that has not loaded the account has only its stored record to show.
			stored, _ = v.LookupAll(ctx, account, len(servers))
			break
		}
	}
	return decideProof(pushed, account, servers, applied, stored, trust)
}

// decideProof is the pure decision of Prove.
//
// The claims lookup is a fan-out request and its replies are a bare record with no server name (nats-server
// accounts.go, the directory resolver's lookup handler), so a stored record cannot be paired with the server that
// holds it. A server that has not loaded the account is therefore proved by its stored record only when every lookup
// reply is the pushed record byte for byte and at least as many servers replied as are in servers: then whichever
// reply is that server's equals the pushed record.
func decideProof(pushed, account string, servers []string, applied map[string]Applied, stored []string, trust Trust) (WriteProof, error) {
	want, err := jwt.DecodeAccountClaims(pushed)
	if err != nil {
		return WriteProof{}, fmt.Errorf("the pushed account record does not decode: %w", err)
	}
	if want.Subject != account {
		return WriteProof{}, fmt.Errorf("the pushed record is for account %s, not %s", want.Subject, account)
	}
	names := append([]string(nil), servers...)
	sort.Strings(names)
	// The stored record counts only when the pushed record passes the local check and every reply is the pushed one.
	storedWhy := ""
	switch localErr := CheckBeforePush(pushed, account, trust); {
	case localErr != nil:
		storedWhy = "has not loaded the account, and the pushed record fails the local check: " + strings.TrimPrefix(localErr.Error(), "the account record to push fails the local check: ")
	case len(stored) < len(names):
		storedWhy = fmt.Sprintf("has not loaded the account, and only %d of %d servers answered the lookup of the stored record", len(stored), len(names))
	default:
		for _, t := range stored {
			if t != pushed {
				storedWhy = "has not loaded the account, and a stored record is not the pushed one"
				break
			}
		}
	}
	p := WriteProof{NotProved: map[string]string{}}
	for _, n := range names {
		a, ok := applied[n]
		switch {
		case !ok:
			p.NotProved[n] = "did not answer"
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
			case got.ID == "" || got.ID != want.ID:
				p.NotProved[n] = "applies another record (jti " + ShortJTI(got.ID) + ")"
			default:
				p.ByApplied = append(p.ByApplied, n)
			}
		}
	}
	return p, nil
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
