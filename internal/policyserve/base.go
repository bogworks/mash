package policyserve

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/nats-io/jwt/v2"

	"github.com/bogworks/mash/internal/apply"
	"github.com/bogworks/mash/internal/config"
	"github.com/bogworks/mash/internal/policyapply"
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

// PartialState is what the ledger says about a partial apply: the signed token of the account record of the generation
// in force and that of the pending generation. After a partial apply each server holds one of the two. Records are told
// apart by the whole token, never by the jti: two records signed in the same second share it.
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

// setBaseTok keeps the raw token of the base current last returned.
func (s *Issuer) setBaseTok(t string) {
	s.mu.Lock()
	s.baseTok = t
	s.mu.Unlock()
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
	rows, _, err := s.perServerRows(ctx)
	return rows, err
}

func (s *Issuer) perServerRows(ctx context.Context) ([]ServerRecord, []string, error) {
	applied, err := s.Resolver.AppliedAll(ctx, s.Account)
	if err != nil {
		return nil, nil, fmt.Errorf("read the applied account record: %w", err)
	}
	ids := make([]string, 0, len(applied))
	for id := range applied {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		if a := applied[id]; a.Err != "" {
			return nil, nil, fmt.Errorf("%s answered the applied-record request with an error (%s): nothing is written", serverLabel(id, a.Name), config.Clean(a.Err))
		}
	}
	if s.Servers > 0 && len(applied) < s.Servers {
		return nil, nil, fmt.Errorf("only %d of %d servers answered the applied-record request: nothing is written", len(applied), s.Servers)
	}
	out := make([]ServerRecord, 0, len(ids))
	toks := make([]string, 0, len(ids))
	for _, id := range ids {
		a := applied[id]
		r := ServerRecord{ID: id, Name: a.Name, Loaded: a.Loaded()}
		tok := ""
		if r.Loaded {
			c, err := jwt.DecodeAccountClaims(a.JWT)
			if err != nil {
				return nil, nil, fmt.Errorf("the record %s applies does not decode: nothing is written", serverLabel(id, a.Name))
			}
			r.JTI, tok = apply.ShortJTI(c.ID), a.JWT
		}
		out = append(out, r)
		toks = append(toks, tok)
	}
	return out, toks, nil
}

// ServerReport is a ServerRecord with what the ledger's partial state says of it: Holds is "in force" or "pending"
// when the record the server applies is the in-force or the pending generation's, "other" when it is neither, and
// empty when there is no partial state or the server has not loaded the account.
type ServerReport struct {
	ServerRecord
	Holds string
}

// Report is PerServer with Holds, for plan and show to print.
func (s *Issuer) Report(ctx context.Context) ([]ServerReport, error) {
	rows, toks, err := s.perServerRows(ctx)
	if err != nil {
		return nil, err
	}
	p := s.Partial
	out := make([]ServerReport, len(rows))
	for i, r := range rows {
		out[i].ServerRecord = r
		if p == nil || !r.Loaded {
			continue
		}
		switch toks[i] {
		case p.InForce:
			out[i].Holds = "in force"
		case p.Pending:
			out[i].Holds = "pending"
		default:
			out[i].Holds = "other"
		}
	}
	return out, nil
}

// PartialFromLedger reads the partial state from the ledger: nil when no generation is pending; otherwise the token of
// the in-force JWT ("" when the ledger keeps none) and of the pending JWT. A pending generation whose JWT is not
// stored is an error: its record is unknown, so the base cannot be named and nothing is guessed.
func PartialFromLedger(l policyapply.Ledger) (*PartialState, error) {
	_, has, err := l.Pending()
	if err != nil {
		return nil, fmt.Errorf("read the pending generation: %w", err)
	}
	if !has {
		return nil, nil
	}
	pl, ok := l.(policyapply.PendingJWTLedger)
	if !ok {
		return nil, fmt.Errorf("a generation is pending and the ledger does not keep its record: the pending generation's record is unknown, so the base cannot be named")
	}
	pt, err := pl.PendingJWT()
	if err != nil {
		return nil, fmt.Errorf("read the pending record: %w", err)
	}
	if pt == "" {
		return nil, fmt.Errorf("the pending generation's record is unknown (the ledger stores no JWT for it), so the base cannot be named: nothing is written")
	}
	if _, err := jwt.DecodeAccountClaims(pt); err != nil {
		return nil, fmt.Errorf("the pending generation's record does not decode: %w", err)
	}
	st := &PartialState{Pending: pt}
	if dl, ok := l.(policyapply.DetailLedger); ok {
		it, err := dl.InForceJWT()
		if err != nil {
			return nil, fmt.Errorf("read the in-force record: %w", err)
		}
		if it != "" {
			if _, err := jwt.DecodeAccountClaims(it); err != nil {
				return nil, fmt.Errorf("the in-force record does not decode: %w", err)
			}
			st.InForce = it
		}
	}
	return st, nil
}

// UsePartialFrom sets Partial from the ledger (PartialFromLedger).
func (s *Issuer) UsePartialFrom(l policyapply.Ledger) error {
	p, err := PartialFromLedger(l)
	if err != nil {
		return err
	}
	s.Partial = p
	return nil
}

// current is the base of a write under policy: the account record the servers agree on (contract r8 REQ-014). It
// never picks the newest of several records; where the servers differ it stops and writes nothing.
//
//  1. Every server must answer the applied-record request (AppliedAll), when the server count is declared, and none
//     may answer with an error.
//  2. The servers that have loaded the account must all apply the same signed token (the jti is not enough). It, verified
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
	return s.currentOf(ctx, s.Resolver)
}

// currentOf is current with the records r reads.
func (s *Issuer) currentOf(ctx context.Context, r apply.Resolver) (*jwt.AccountClaims, error) {
	s.setMixed(false)
	applied, err := r.AppliedAll(ctx, s.Account)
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
			if r.token == loaded[0].token {
				continue
			}
			if p := s.Partial; p != nil {
				pendingToken := ""
				for _, q := range loaded {
					switch q.token {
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
					s.setBaseTok(pendingToken)
					return claims, nil
				}
			}
			var toks, parts []string
			for _, r := range loaded {
				toks = append(toks, r.token)
			}
			ids := policyapply.RecordIDs(toks...)
			for i, r := range loaded {
				parts = append(parts, fmt.Sprintf("%s applies record %s", serverLabel(r.id, applied[r.id].Name), ids[i]))
			}
			return nil, fmt.Errorf("the servers disagree on the applied account record (%s): nothing is written, and mash never picks one; run the command again when the servers agree", strings.Join(parts, "; "))
		}
		claims, err := apply.VerifyAccountJWT(loaded[0].token, s.Account, s.Trust)
		if err != nil {
			return nil, fmt.Errorf("the applied account record fails the local check: %w", err)
		}
		s.setBaseTok(loaded[0].token)
		return claims, nil
	}

	toks, err := r.LookupAll(ctx, s.Account, s.Servers)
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
	s.setBaseTok(toks[0])
	return claims, nil
}
