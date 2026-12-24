//go:build policy

package main

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/nats-io/jwt/v2"

	madmin "github.com/bogworks/mash/internal/admin"
	"github.com/bogworks/mash/internal/cliframe"
	"github.com/bogworks/mash/internal/config"
	"github.com/bogworks/mash/internal/policy/engine"
)

// unboundShown is how many unbound endpoints the warning lists without --detail.
const unboundShown = 10

// unboundWarning is the warning of REQ-010 (#2307) for the endpoints a policy does not bind: the headline, the names one
// per line, and the hint. With prefix the headline starts with "warning: " (a line for stderr); without it, it is the
// text after that word, as plan keeps its warnings. It is empty for no endpoint.
//
// With hint the last line says how to reissue one, with flags (the global flags the person gave) after it: only `policy show` passes it, because a policy is in force there. A
// plan or an apply before the first generation would send the person to a reissue that signs a legacy credential.
func unboundWarning(names []string, detail, prefix, hint bool, flags ...string) []string {
	n := len(names)
	if n == 0 {
		return nil
	}
	head := fmt.Sprintf("%d endpoints issued before this policy are not bound by it", n)
	if n == 1 {
		head = "1 endpoint issued before this policy is not bound by it"
	}
	if prefix {
		head = "warning: " + head
	}
	out := []string{wrapLine(head)}
	shown := names
	if !detail && n > unboundShown {
		shown = names[:unboundShown]
	}
	for _, s := range shown {
		out = append(out, wrapLine("  "+config.Clean(s)))
	}
	if len(shown) < n {
		out = append(out, fmt.Sprintf("  and %d more", n-len(shown)))
	}
	if !hint {
		return out
	}
	line := "hint: mashctl endpoint reissue " + config.Clean(names[0])
	if len(flags) == 0 {
		return append(out, wrapLine(line))
	}
	// Not wrapped: a command to paste stays on one line.
	return append(out, line+" "+strings.Join(flags, " "))
}

// badRecordText is a directory record that cannot be read, without the "warning: " word.
func badRecordText(b madmin.BadRecord) string {
	return fmt.Sprintf("skipping directory record %s: %s", config.Clean(b.Key), config.Clean(b.Error))
}

// finishUnbound is the warning of REQ-010 for `apply --finish`, which makes no plan: it reads the policy state as show
// and plan do. lines are for stderr, warnings and names for --json. Like plan it has no hint. A failed read is said,
// never an exit code.
func finishUnbound(env func(string) string, lookup config.Lookup, detail bool) (lines, warnings, names []string) {
	failed := func(err error) {
		text := unboundCouldNot(err)
		lines, warnings = append(lines, unboundCouldNotLine(text)), append(warnings, text)
	}
	st, err := openPolicyState(env, lookup, func(_ config.Config, err error) error { return err })
	if err != nil {
		failed(err)
		return lines, warnings, nil
	}
	defer st.close()
	names, bad, err := engine.Unbound(st.ctx, newUnboundSource(st), st.cfg.Owner)
	for _, b := range bad {
		lines = append(lines, cliframe.Fold("warning: "+badRecordText(b)))
		warnings = append(warnings, badRecordText(b))
	}
	if err != nil {
		failed(err)
		return lines, warnings, nil
	}
	if ul := unboundWarning(names, detail, false, false); len(ul) > 0 {
		warnings = append(warnings, ul[0])
		lines = append(lines, unboundWarning(names, detail, true, false)...)
	}
	return lines, warnings, names
}

// unboundCouldNotHead starts the line for a failed read.
const unboundCouldNotHead = "could not tell which endpoints the policy does not bind: "

// unboundCouldNot is the line for a failed read, without the "warning: " word. Show and plan print it folded at 80
// columns with that word (unboundCouldNotLine); a plan keeps it whole in its JSON warnings.
func unboundCouldNot(err error) string { return unboundCouldNotHead + config.Clean(err.Error()) }

// unboundCouldNotLine is the line for stderr: "warning: " and the text, folded.
func unboundCouldNotLine(text string) string { return cliframe.Fold("warning: " + text) }

// unboundSource is what engine.Unbound reads: the admin's directory and issue records, and the revocations the
// account record holds, which are those the show and the plan read already: the account JWTs the servers apply when
// they were asked, else (no system account credentials are set) the JWT the ledger holds for the generation in force. A
// key counts as revoked only when every JWT revokes it, at the earliest of those times. When asking the servers failed,
// or one did not answer (one the ledger records included), or answered without an account record, gap says so and the
// revocations are not read: they cannot be compared.
type unboundSource struct {
	*madmin.Admin
	tokens []string
	gap    error
}

func newUnboundSource(st *policyState) unboundSource {
	u := unboundSource{Admin: st.adm}
	if st.probed != nil {
		for _, s := range st.probed.Servers {
			if s.JWT != "" {
				u.tokens = append(u.tokens, s.JWT)
				continue
			}
			name := s.Name
			if name == "" {
				name = s.ID
			}
			u.gap = fmt.Errorf("server %s gave no account record", name)
		}
		if u.gap == nil && !st.probed.Complete {
			u.gap = errors.New("not every server answered")
		}
		if silent := unansweredServers(st.res.Header.Servers, st.probed); u.gap == nil && len(silent) > 0 {
			u.gap = fmt.Errorf("server %s did not answer", silent[0].Server)
		}
	} else if st.cfg.SysCreds != "" {
		u.gap = fmt.Errorf("the servers could not be asked: %w", st.probeErr)
	}
	if len(u.tokens) == 0 && st.jwts.InForce != "" {
		u.tokens = []string{st.jwts.InForce}
	}
	return u
}

// Revocations is the revocation time, by the ID a revocation list names a user key by, of the revocations every one of the JWTs holds.
func (u unboundSource) Revocations(context.Context) (map[string]int64, error) {
	if u.gap != nil {
		return nil, u.gap
	}
	var out map[string]int64
	for _, tok := range u.tokens {
		c, err := jwt.DecodeAccountClaims(tok)
		if err != nil {
			return nil, fmt.Errorf("read the account record: %w", err)
		}
		if out == nil {
			out = map[string]int64{}
			for k, t := range c.Revocations {
				out[k] = t
			}
			continue
		}
		for k, t := range out {
			if t2, ok := c.Revocations[k]; !ok {
				delete(out, k)
			} else if t2 < t {
				out[k] = t2
			}
		}
	}
	return out, nil
}
