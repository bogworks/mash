package main

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/nats-io/jwt/v2"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/bogworks/mash/internal/config"
	"github.com/bogworks/mash/internal/listset"
	"github.com/bogworks/mash/internal/policyapply"
)

// nothingChanged ends the refusal of a step that has not made or written anything.
const nothingChanged = "nothing was changed"

// PolicyState is the generation of the owner's policy that is in force and the one that is pending, each 0 when there
// is none.
type PolicyState func(ctx context.Context) (inForce, pending uint64, err error)

// showPolicy is the next step of a refusal under a policy. mashctl has the verb only with the switch on.
const showPolicy = "mashctl policy show (needs the policy switch on)"

// livePolicy reads the policy ledger over the administrator connection. The bucket is the one MASH_POLICY_BUCKET names,
// whether the policy switch is on or not: the account may hold a policy that another shell applied. With no name the
// ledger cannot be read, which is an error when the switch is asked for and no policy when it is not. A build without
// the policy tag does not know the name and keeps it in Unknown, which counts as asked for.
func livePolicy(cfg config.Config, env func(string) string, nc *nats.Conn, account string) PolicyState {
	return func(ctx context.Context) (uint64, uint64, error) {
		pattern := env(policyapply.PolicyBucketEnv)
		if pattern == "" {
			if cfg.Features.Has("policy") || slices.Contains(cfg.Features.Unknown, "policy") {
				return 0, 0, fmt.Errorf("policy is on but %s is not set", policyapply.PolicyBucketEnv)
			}
			return 0, 0, nil
		}
		bucket, err := policyapply.PolicyBucket(pattern, cfg.Owner)
		if err != nil {
			return 0, 0, err
		}
		js, err := jetstream.New(nc)
		if err != nil {
			return 0, 0, err
		}
		ledger, err := policyapply.NewKVLedger(ctx, js, account, policyapply.KVLedgerOptions{Bucket: bucket})
		if errors.Is(err, policyapply.ErrNoPolicyBucket) {
			return 0, 0, nil
		}
		if err != nil {
			return 0, 0, err
		}
		return generations(ledger)
	}
}

// generations reads Pending before InForce. A commit writes the record in force and then clears the pending one, so in
// this order one of the two reads shows the generation; in the other order a commit between them shows neither.
func generations(l interface {
	Pending() (listset.Record, bool, error)
	InForce() (listset.Record, error)
}) (inForce, pending uint64, err error) {
	pend, ok, err := l.Pending()
	if err != nil {
		return 0, 0, err
	}
	rec, err := l.InForce()
	if err != nil {
		return 0, 0, err
	}
	if !ok || pend.Generation <= rec.Generation {
		return rec.Generation, 0, nil
	}
	return rec.Generation, pend.Generation, nil
}

// policy reads the policy state for a step that would need, or put back, the 0.5.x templates of step 1. no is the
// refusal when the owner has a policy in force or pending, or when that cannot be read; it is nil when there is none.
// gen is the generation in force when it is the only reason to refuse, else 0. left ends the refusal: what the step
// has and has not changed by then.
func (m *Migration) policy(ctx context.Context, left string) (gen uint64, no *refusal) {
	if m.Policy == nil {
		return 0, nil
	}
	gen, pending, err := m.Policy(ctx)
	switch {
	case err != nil:
		return 0, refuse(showPolicy, "cannot read the policy state of owner %s: %s; %s", m.Owner, config.Clean(err.Error()), left)
	case pending > 0:
		return 0, refuse(showPolicy, "generation %d of the policy of owner %s is pending; step 1 would put the 0.5.x permissions back; %s", pending, m.Owner, left)
	case gen > 0:
		return gen, refuse(showPolicy, "a policy is in force for owner %s (generation %d); step 1 would put the 0.5.x permissions back; %s", m.Owner, gen, left)
	}
	return 0, nil
}

// credentialsUnderPolicy is the answer of step 2 when a generation is in force and some endpoints do not have their
// step 1 template, so that step 1 cannot run: an endpoint that has a scoped key gets its credential with a reissue,
// one without cannot.
func (m *Migration) credentialsUnderPolicy(gen uint64, missing []endpoint, pubs map[string]string, claims []*jwt.AccountClaims) *refusal {
	var keyed, bare []string
	for _, e := range missing {
		if hasScopedKey(claims, pubs[e.Sender], e.Sender) {
			keyed = append(keyed, e.Sender)
		} else {
			bare = append(bare, e.Sender)
		}
	}
	msg := fmt.Sprintf("a policy is in force for owner %s (generation %d), so step 2 cannot run; nothing was changed.", m.Owner, gen)
	next := showPolicy
	if len(keyed) > 0 {
		msg += fmt.Sprintf("\nA reissue gives a credential under the policy to: %s. Run it with the policy switch on, as for "+
			"mashctl policy apply, once for each that was not reissued since the policy was applied. For one on another "+
			"machine add --out PATH, which writes a join file. A reissue can refuse if another endpoint's scoped key is "+
			"missing from the account.", strings.Join(keyed, ", "))
		next = "mashctl endpoint reissue <address>"
	}
	if len(bare) > 0 {
		msg += fmt.Sprintf("\nA reissue refuses these, which have no scoped key under the policy: %s. See %s.", strings.Join(bare, ", "), showPolicy)
	}
	return refuse(next, "%s", msg)
}

// hasScopedKey reports whether every record holds the scoped key pub with role sender, whatever its template.
func hasScopedKey(claims []*jwt.AccountClaims, pub, sender string) bool {
	if len(claims) == 0 {
		return false
	}
	for _, ac := range claims {
		sc, ok := ac.SigningKeys.GetScope(pub)
		us, isUser := sc.(*jwt.UserScope)
		if !ok || !isUser || us.Role != sender {
			return false
		}
	}
	return true
}
