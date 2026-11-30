package apply

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/nats-io/jwt/v2"

	"github.com/bogworks/mash/internal/ctlkeys"
)

// ShortAnswerError is the refusal when fewer servers answered the account lookup than the deployment has.
type ShortAnswerError struct{ Answered, Expected int }

func (e *ShortAnswerError) Error() string {
	return fmt.Sprintf("only %d of %d servers answered: a server may be down (bring it back and run the command again), or the server count is wrong (list every server under `servers` in the setup file and run mashctl init --config)", e.Answered, e.Expected)
}

// AppliedZonePolicy reports whether the account JWT the servers hold carries a zone policy (ADR 0091): a scoped
// signing key (jwt.UserScope) whose template carries a zone line (see IsZoneScope), which is what
// `policy apply` of an older release published for each compiled zone. Other tools' scoped keys are ignored: mash is
// a tenant of the account and does not assume it is the only one. It is read-only and needs the system account view of the
// resolver, so it can be asked only where that exists (mashctl); an endpoint user cannot ask it.
//
// It checks every distinct verified copy the servers hold, so an older copy with a zone scope counts. A lookup that fails, or a copy that does not verify, is an error:
// the caller must not treat "could not tell" as "no policy". An account with no JWT yet has no policy.
func AppliedZonePolicy(ctx context.Context, r Resolver, ks *ctlkeys.Authority, servers int) (bool, error) {
	acctKP, acctPub, err := ks.Account()
	if err != nil {
		return false, err
	}
	acctKP.Wipe()
	trust, err := LoadTrust(ks)
	if err != nil {
		return false, err
	}
	set, serr := r.Servers(ctx)
	if serr != nil {
		return false, fmt.Errorf("cannot confirm the server set: %w", serr)
	}
	toks, err := r.LookupAll(ctx, acctPub, serverExpect(set, servers))
	if err != nil && len(toks) == 0 {
		return false, fmt.Errorf("look up the account JWT: %w", err)
	}
	if expect := serverExpect(set, servers); expect > 0 && len(toks) < expect {
		return false, &ShortAnswerError{Answered: len(toks), Expected: expect}
	}
	groups, err := ks.GroupPublics()
	if err != nil {
		return false, err
	}
	groupKeys := map[string]bool{}
	for _, pub := range groups {
		groupKeys[pub] = true
	}
	// Every distinct copy is checked, not just the newest: a server still holding an older JWT with a zone scope is
	// a zone policy the upgrade must not pass over. A copy that does not verify is an error, never "no policy".
	seen := map[string]bool{}
	applied := false
	for _, t := range toks {
		if t == "" || seen[t] {
			continue
		}
		seen[t] = true
		claims, verr := VerifyAccountJWT(t, acctPub, trust)
		if verr != nil {
			return false, fmt.Errorf("refusing the resolver's account JWT: %w", verr)
		}
		if HasZoneScope(claims, groupKeys) {
			applied = true
		}
	}
	return applied, nil
}

// IsZoneScope is true when sc is a user scope whose permission template (publish or subscribe, allow or deny) carries
// a line only the zone compiler of an older release issued. Two shapes count (a token may be a template expression
// such as {{name()}}):
//
//   - a six-token agents.mail.* subject whose agent slot is *, the old zone form agents.mail.*.<owner>.<zone>.<name>;
//   - the legacy tag line, exactly five tokens agents.<verb>.*.<owner>.{{tag(allow)}} or ...{{tag(deny)}} with verb
//     mail, prompt or status. Every zone key carried these, even a zone with no wildcard grants (no six-token line).
//
// The current policy templates are four tokens (agents.<verb>.<owner>.{{tag(allow)}}, no agent slot) and are not zone
// lines. Any other scoped key belongs to someone else.
func IsZoneScope(sc jwt.Scope) bool {
	us, ok := sc.(*jwt.UserScope)
	if !ok || us == nil {
		return false
	}
	p := us.Template.Permissions
	for _, list := range [][]string{p.Pub.Allow, p.Pub.Deny, p.Sub.Allow, p.Sub.Deny} {
		for _, subj := range list {
			t := strings.Split(subj, ".")
			if len(t) == 6 && t[0] == "agents" && t[1] == "mail" && t[2] == "*" {
				return true
			}
			if len(t) == 5 && t[0] == "agents" && (t[1] == "mail" || t[1] == "prompt" || t[1] == "status") &&
				t[2] == "*" && (t[4] == "{{tag(allow)}}" || t[4] == "{{tag(deny)}}") {
				return true
			}
		}
	}
	return false
}

// HasZoneScope is true when claims lists a zone key (IsZoneScope) that is not an owner group signer (groupKeys: the
// issue service's public keys, which are scoped but carry no zone policy). Another tool's scoped key is not a zone
// key and is ignored: mash is a tenant of the account. A nil claims (no JWT) has none.
func HasZoneScope(claims *jwt.AccountClaims, groupKeys map[string]bool) bool {
	if claims == nil {
		return false
	}
	for k := range claims.SigningKeys {
		if groupKeys[k] {
			continue
		}
		if sc, ok := claims.SigningKeys.GetScope(k); ok && IsZoneScope(sc) {
			return true
		}
	}
	return false
}

// RefuseZonePolicy is AppliedZonePolicy as a refusal: nil when none is applied, store's message when one is.
func RefuseZonePolicy(ctx context.Context, r Resolver, ks *ctlkeys.Authority, servers int, refusal error) error {
	applied, err := AppliedZonePolicy(ctx, r, ks, servers)
	if err != nil {
		var short *ShortAnswerError
		if errors.As(err, &short) {
			return err
		}
		return fmt.Errorf("cannot tell whether a zone policy is applied: %w", err)
	}
	if applied {
		return refusal
	}
	return nil
}
