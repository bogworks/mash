package policyserve

import (
	"context"
	"slices"
	"sort"

	"github.com/nats-io/jwt/v2"

	"github.com/bogworks/mash/internal/apply"
	"github.com/bogworks/mash/internal/listset"
	"github.com/bogworks/mash/internal/policyapply"
)

// SettleInput is what SettledSenders reads (ADR 0126): the account JWT every server holds and the record of the
// credentials mash issued, set against the change being resumed.
type SettleInput struct {
	// Servers is the declared server count; every one must have answered.
	Servers int
	// Account is the account public key the JWTs must be for.
	Account string
	// JWTs is the account JWT each server holds, by server name, as policyapply.NATSCluster.AccountJWTs returns it.
	JWTs map[string]string
	// Prev is the generation in force (nil for none); Target is the generation pushed.
	Prev, Target *listset.Compiled
	// Signers is the scoped signing key of each target endpoint (sender -> public key).
	Signers map[string]string
	// Reach lists the senders with a removed reach (policyapply.Expect.Removed); Removed the senders the change
	// removes (Expect.RemovedSenders).
	Reach, Removed []string
	// Issued is the issue record. Nil settles no removal by revocation.
	Issued []policyapply.IssueEntry
}

// SettledSenders returns the senders whose witness the earlier push already made unnecessary. A removed sender is
// settled when all its issued keys are revoked on every server, or (ADR 0208: removing an endpoint drops its scoped
// signing key from the account JWT without revoking its keys) when no scoped signer for it remains on any server.
// Any answer that is
// short, empty, undecodable, for another account or missing settles nothing.
func SettledSenders(in SettleInput) map[string]bool {
	out := map[string]bool{}
	if in.Servers < 1 || len(in.JWTs) != in.Servers || in.Target == nil {
		return out
	}
	var claims []*jwt.AccountClaims
	for _, tok := range in.JWTs {
		if tok == "" {
			return out
		}
		c, err := jwt.DecodeAccountClaims(tok)
		if err != nil || c.Subject != in.Account {
			return out
		}
		claims = append(claims, c)
	}
	if templatesSettled(claims, in) {
		prev := map[string]jwt.Permissions{}
		if in.Prev != nil {
			for _, e := range in.Prev.Endpoints {
				prev[e.Sender] = e.Permissions
			}
		}
		target := map[string]jwt.Permissions{}
		for _, e := range in.Target.Endpoints {
			target[e.Sender] = e.Permissions
		}
		for _, s := range in.Reach {
			// A removed reach is settled only where the sender's own template changed.
			if p, ok := prev[s]; ok && !samePerms(p, target[s]) {
				out[s] = true
			}
		}
		if in.Prev == nil {
			for s := range target {
				out[s] = true
			}
		}
	}
	for _, s := range in.Removed {
		out[s] = revokedEverywhere(s, claims, in.Issued) || signerGone(s, claims)
	}
	return out
}

// templatesSettled: on every server each target endpoint has its scoped signer with the sender as role and the target's
// permissions, and no scoped signer has the role of a sender the target drops.
func templatesSettled(claims []*jwt.AccountClaims, in SettleInput) bool {
	dropped := map[string]bool{}
	if in.Prev != nil {
		for _, e := range in.Prev.Endpoints {
			dropped[e.Sender] = true
		}
	}
	for _, e := range in.Target.Endpoints {
		delete(dropped, e.Sender)
	}
	for _, c := range claims {
		for _, e := range in.Target.Endpoints {
			key, ok := in.Signers[e.Sender]
			if !ok {
				return false
			}
			if _, has := c.SigningKeys[key]; !has {
				return false
			}
			sc, _ := c.SigningKeys.GetScope(key)
			us, isUser := sc.(*jwt.UserScope)
			if !isUser || us == nil || us.Role != e.Sender || !samePerms(us.Template.Permissions, e.Permissions) {
				return false
			}
		}
		for k := range c.SigningKeys {
			sc, _ := c.SigningKeys.GetScope(k)
			if us, isUser := sc.(*jwt.UserScope); isUser && us != nil && dropped[us.Role] {
				return false
			}
		}
	}
	return true
}

// revokedEverywhere: the sender has at least one issued key in the record and each is revoked on every server at or
// after its issue time. A key with no issue time cannot be judged.
func revokedEverywhere(sender string, claims []*jwt.AccountClaims, issued []policyapply.IssueEntry) bool {
	n := 0
	for _, e := range issued {
		if e.Address != sender || e.Purpose != policyapply.PurposeIssue {
			continue
		}
		n++
		if e.IssuedAt.IsZero() {
			return false
		}
		for _, c := range claims {
			at, ok := c.Revocations[apply.RevocationKey(e.PublicKey)]
			if !ok || at < e.IssuedAt.Unix() {
				return false
			}
		}
	}
	return n > 0 && len(claims) > 0
}

// signerGone: at least one server answered and no server's account JWT still holds a scoped signing key (user scope)
// whose role is the sender. ADR 0208: a removed endpoint loses its signer without its keys being revoked, and the
// servers reject a credential issued under a signer they no longer hold.
func signerGone(sender string, claims []*jwt.AccountClaims) bool {
	if len(claims) == 0 {
		return false
	}
	for _, c := range claims {
		for k := range c.SigningKeys {
			sc, _ := c.SigningKeys.GetScope(k)
			if us, isUser := sc.(*jwt.UserScope); isUser && us != nil && us.Role == sender {
				return false
			}
		}
	}
	return true
}

// samePerms compares two permission sets exactly, ignoring line order and nil versus empty.
func samePerms(a, b jwt.Permissions) bool {
	same := func(x, y jwt.StringList) bool {
		x, y = slices.Clone(x), slices.Clone(y)
		slices.Sort(x)
		slices.Sort(y)
		return slices.Equal(x, y)
	}
	if !same(a.Pub.Allow, b.Pub.Allow) || !same(a.Pub.Deny, b.Pub.Deny) ||
		!same(a.Sub.Allow, b.Sub.Allow) || !same(a.Sub.Deny, b.Sub.Deny) {
		return false
	}
	if (a.Resp == nil) != (b.Resp == nil) {
		return false
	}
	return a.Resp == nil || *a.Resp == *b.Resp
}

// SettledWitnesses wraps the witnesses the gate reads: every settled sender is reported closed on every server that
// was read, beside what the inner witnesses report. Inner may be nil.
type SettledWitnesses struct {
	Inner   policyapply.Witnesses
	Servers []string
	Senders map[string]bool
}

var _ policyapply.Witnesses = SettledWitnesses{}

// Closed implements policyapply.Witnesses.
func (w SettledWitnesses) Closed(ctx context.Context) (map[policyapply.WitnessKey]bool, error) {
	out := map[policyapply.WitnessKey]bool{}
	if w.Inner != nil {
		var err error
		if out, err = w.Inner.Closed(ctx); err != nil {
			return out, err
		}
	}
	senders := make([]string, 0, len(w.Senders))
	for s, ok := range w.Senders {
		if ok {
			senders = append(senders, s)
		}
	}
	sort.Strings(senders)
	for _, srv := range w.Servers {
		for _, s := range senders {
			out[policyapply.WitnessKey{Server: srv, Sender: s}] = true
		}
	}
	return out, nil
}
