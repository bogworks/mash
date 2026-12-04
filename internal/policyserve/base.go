package policyserve

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/nats-io/jwt/v2"

	"github.com/bogworks/mash/internal/apply"
	"github.com/bogworks/mash/internal/config"
)

// serverLabel names a server by its ID and, when it reports one, its name.
func serverLabel(id, name string) string {
	if name == "" {
		return "server " + id
	}
	return fmt.Sprintf("server %s (%s)", id, config.Clean(name))
}

// shortJTI is the first 8 characters of a jti: enough to tell two records apart, never a token.
func shortJTI(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}

// PartialState is what the ledger says about a partial apply: the jti of the account record of the generation in force
// and that of the pending generation. After a partial apply each server holds one of the two.
type PartialState struct {
	InForce, Pending string
}

// ServerRecord is one row of what plan and show report: the record one server applies.
type ServerRecord struct {
	ID, Name, JTI string
	Loaded        bool
}

// Mixed reports whether the last base read took the partial-apply exception: the servers hold the in-force and the
// pending generation's records, and the base is the pending one. Only finishing the pending generation may write.
func (s *Issuer) Mixed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.mixed
}

func (s *Issuer) setMixed(v bool) {
	s.mu.Lock()
	s.mixed = v
	s.mu.Unlock()
}

// PerServer is what plan and show report: one row per server that answered the applied-record request, sorted by
// ID, with the short jti of the record it applies (empty when it has not loaded the account). A server that answers
// with an error, or too few answers, refuses as in current.
func (s *Issuer) PerServer(ctx context.Context) ([]ServerRecord, error) {
	applied, err := s.Resolver.AppliedAll(ctx, s.Account)
	if err != nil {
		return nil, fmt.Errorf("read the applied account record: %w", err)
	}
	ids := make([]string, 0, len(applied))
	for id := range applied {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		if a := applied[id]; a.Err != "" {
			return nil, fmt.Errorf("%s answered the applied-record request with an error (%s): nothing is written", serverLabel(id, a.Name), config.Clean(a.Err))
		}
	}
	if s.Servers > 0 && len(applied) < s.Servers {
		return nil, fmt.Errorf("only %d of %d servers answered the applied-record request: nothing is written", len(applied), s.Servers)
	}
	out := make([]ServerRecord, 0, len(ids))
	for _, id := range ids {
		a := applied[id]
		r := ServerRecord{ID: id, Name: a.Name, Loaded: a.Loaded()}
		if r.Loaded {
			c, err := jwt.DecodeAccountClaims(a.JWT)
			if err != nil {
				return nil, fmt.Errorf("the record %s applies does not decode: nothing is written", serverLabel(id, a.Name))
			}
			r.JTI = apply.ShortJTI(c.ID)
		}
		out = append(out, r)
	}
	return out, nil
}

// current is the base of a write under policy: the account record the servers agree on (contract r8 REQ-014). It
// never picks the newest of several records; where the servers differ it stops and writes nothing.
//
//  1. Every server must answer the applied-record request (AppliedAll), when the server count is declared, and none
//     may answer with an error.
//  2. The servers that have loaded the account must all apply a record with the same jti. That record, verified
//     against the operator keys, is the base. Servers that disagree are an error naming each with its short jti.
//  3. If no server has loaded the account, the stored copies (LookupAll) are the base only when every reply is the
//     same non-empty token and it passes the local check.
//
// Anything else is an error; what the caller does with it (exit 1) is the caller's.
//
// The one exception (r8 REQ-014) is a partial apply: with Partial set, servers that hold the in-force record and the
// pending record, and nothing else, are not a disagreement. The base is then the pending record, at least one server
// must hold it, and Mixed reports true.
func (s *Issuer) current(ctx context.Context) (*jwt.AccountClaims, error) {
	s.setMixed(false)
	applied, err := s.Resolver.AppliedAll(ctx, s.Account)
	if err != nil {
		return nil, fmt.Errorf("read the applied account record: %w", err)
	}
	ids := make([]string, 0, len(applied))
	for id := range applied {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		if a := applied[id]; a.Err != "" {
			return nil, fmt.Errorf("%s answered the applied-record request with an error (%s): nothing is written", serverLabel(id, a.Name), config.Clean(a.Err))
		}
	}
	if s.Servers > 0 && len(applied) < s.Servers {
		return nil, fmt.Errorf("only %d of %d servers answered the applied-record request: nothing is written", len(applied), s.Servers)
	}

	type rec struct{ id, jti, token string }
	var loaded []rec
	for _, id := range ids {
		a := applied[id]
		if !a.Loaded() {
			continue
		}
		c, err := jwt.DecodeAccountClaims(a.JWT)
		if err != nil {
			return nil, fmt.Errorf("the record %s applies does not decode: nothing is written", serverLabel(id, a.Name))
		}
		loaded = append(loaded, rec{id, c.ID, a.JWT})
	}
	if len(loaded) > 0 {
		for _, r := range loaded[1:] {
			if r.jti == loaded[0].jti {
				continue
			}
			if p := s.Partial; p != nil {
				pendingToken := ""
				for _, q := range loaded {
					switch q.jti {
					case p.Pending:
						pendingToken = q.token
					case p.InForce:
					default:
						return nil, fmt.Errorf("%s applies record %s, which the ledger names neither as in force nor as pending: nothing is written, and mash never picks one", serverLabel(q.id, applied[q.id].Name), shortJTI(q.jti))
					}
				}
				if pendingToken != "" {
					claims, err := apply.VerifyAccountJWT(pendingToken, s.Account, s.Trust)
					if err != nil {
						return nil, fmt.Errorf("the pending account record fails the local check: %w", err)
					}
					s.setMixed(true)
					return claims, nil
				}
			}
			var parts []string
			for _, r := range loaded {
				parts = append(parts, fmt.Sprintf("%s applies record %s", serverLabel(r.id, applied[r.id].Name), shortJTI(r.jti)))
			}
			return nil, fmt.Errorf("the servers disagree on the applied account record (%s): nothing is written, and mash never picks one", strings.Join(parts, "; "))
		}
		claims, err := apply.VerifyAccountJWT(loaded[0].token, s.Account, s.Trust)
		if err != nil {
			return nil, fmt.Errorf("the applied account record fails the local check: %w", err)
		}
		return claims, nil
	}

	toks, err := s.Resolver.LookupAll(ctx, s.Account, s.Servers)
	if err != nil {
		return nil, fmt.Errorf("read the stored account record: %w", err)
	}
	if len(toks) == 0 {
		return nil, fmt.Errorf("no server has loaded the account and no server answered with a stored copy (0 answered): nothing is written")
	}
	for _, t := range toks {
		if t == "" {
			return nil, fmt.Errorf("no server has loaded the account and a stored copy is missing (%d answered): nothing is written", len(toks))
		}
		if t != toks[0] {
			return nil, fmt.Errorf("no server has loaded the account and the stored copies differ (%d answered): nothing is written, and mash never picks one", len(toks))
		}
	}
	claims, err := apply.VerifyAccountJWT(toks[0], s.Account, s.Trust)
	if err != nil {
		return nil, fmt.Errorf("the stored account record fails the local check: %w", err)
	}
	return claims, nil
}
