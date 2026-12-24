// Package apply is mashctl's view of the account resolver through the system account (ADR 0052): it looks the account
// JWT up on the servers, pushes a revision of it signed with the operator key, and reads it back to verify. What it
// pushes is user revocations (RevokeUsers). It no longer publishes per-zone scoped signing keys: zones are removed
// (ADR 0091), and what remains of them here is the detector of an account JWT that still carries scoped signers
// (AppliedZonePolicy), which the zone-removal guards read. Seed text is never put in output or errors.
package apply

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/nats-io/jwt/v2"

	"github.com/bogworks/mash/internal/config"
	"github.com/bogworks/mash/internal/ctlkeys"
)

// Resolver is the system-account view of the account resolver.
type Resolver interface {
	// Lookup returns the account's current JWT, or "" when the resolver has none.
	Lookup(ctx context.Context, account string) (string, error)
	// LookupAll returns the account JWT of every server that answered the claims lookup, one entry per reply ("" is a
	// server that has none). expect is how many servers are known (0: unknown, so only a quiet period ends the wait);
	// a transport stops early once that many answered. Fewer entries than expect means a server did not answer.
	// LookupFullWindow as expect collects every reply within a fixed wait and never stops at a count.
	LookupAll(ctx context.Context, account string, expect int) ([]string, error)
	// AppliedAll returns, per server ID, the account record each server applies now (the INFO request), or that it has
	// not loaded the account, or its error; a server that did not answer is absent. It collects every reply within a
	// fixed wait; it does not stop at a count.
	AppliedAll(ctx context.Context, account string) (map[string]Applied, error)
	// Servers returns what a system-account ping learned: the servers that answered and how many the cluster says
	// it has. The set that must acknowledge a push is ServerSet.Names; only a Complete set is authoritative.
	Servers(ctx context.Context) (ServerSet, error)
	// Push sends the account JWT as a claims update and returns the answer of every server that replied; expect is
	// the known server set (nil when unknown), which a transport may wait for.
	Push(ctx context.Context, token string, expect []string) ([]ServerAck, error)
}

// ServerRef names one server: its ID (what its replies are matched on) and the name it reports, which may be empty
// or shared with another server.
type ServerRef struct {
	ID, Name string
}

// ServerSet is the answer to the system-account ping.
type ServerSet struct {
	// Servers are the distinct servers that replied, by ID, with the name each reported. A write is proved against
	// them (Prove); acknowledgements still match on Names.
	Servers []ServerRef
	// Names are the distinct servers that replied, as the servers sent them (raw: they are the identity acknowledgements
	// match on; print one through config.Clean).
	Names []string
	// Expected is the largest 1 + route peers any reply reported: how many servers the cluster has.
	Expected int
	// Gateways is set when any reply reports gateways: super-cluster membership cannot be verified from here.
	Gateways bool
	// Cluster is the cluster name any reply gave ("" when no reply names a cluster: a standalone server).
	Cluster string
	// ClusterConflict is set when replies name different clusters: the set spans clusters and is not authoritative.
	ClusterConflict bool
}

// need is how many distinct replies make the set complete: what the routes say, or the operator's inventory
// (the servers in the configuration) when that is larger.
func (s ServerSet) need(inventory int) int { return max(s.Expected, inventory) }

// Complete says the set is authoritative. It needs at least one reply, no gateways, and as many replies as the
// routes report and as the operator's inventory says (the configuration's servers; 0 is none given). Without an inventory, a reply
// that names a cluster is not enough, even with zero routes: an isolated cluster member sees no peers, so the
// number of servers cannot be verified from here. A reply naming no cluster is a standalone server.
func (s ServerSet) Complete(inventory int) bool {
	if s.Gateways || s.ClusterConflict || len(s.Names) == 0 {
		return false
	}
	if inventory <= 0 && s.Cluster != "" {
		return false
	}
	if s.Cluster != "" && inventory < s.Expected {
		return false // the configuration lists fewer servers than the routes report: one server cannot confirm for the cluster
	}
	return len(s.Names) >= s.need(inventory)
}

// Why says, for an incomplete set, why it cannot be trusted.
func (s ServerSet) Why(inventory int) string {
	switch {
	case len(s.Names) == 0:
		return "the system account ping was answered by no server"
	case s.ClusterConflict:
		return fmt.Sprintf("%d server(s) replied and they name different clusters (first seen: %s): membership cannot be verified from here", len(s.Names), config.Clean(s.Cluster))
	case s.Gateways:
		return fmt.Sprintf("%d server(s) replied, and a server reports gateways: a super-cluster's membership cannot be verified from here", len(s.Names))
	case inventory <= 0 && s.Cluster != "" && len(s.Names) >= s.Expected:
		return fmt.Sprintf("this server is part of cluster %s and the configuration lists one server: list every server under `servers` in the setup file and run mashctl init --config", config.Clean(s.Cluster))
	case s.Cluster != "" && inventory > 0 && inventory < s.Expected:
		return fmt.Sprintf("the configuration lists %d servers but the cluster reports %d: list every server under `servers` in the setup file and run mashctl init --config", inventory, s.Expected)
	case s.Expected >= inventory:
		return fmt.Sprintf("%d server(s) replied but the cluster reports %d", len(s.Names), s.Expected)
	}
	return fmt.Sprintf("%d server(s) replied but the configuration lists %d servers", len(s.Names), inventory)
}

// ServerAck is one server's answer to a claims update.
type ServerAck struct {
	Server  string
	ID      string // the server's ID; "" when the answer has none
	Code    int
	Message string
}

// OK says the server accepted the update.
func (a ServerAck) OK() bool { return a.Code == 200 }

const (
	defaultVerifyTries = 5
	defaultVerifyWait  = 200 * time.Millisecond
	defaultLockWait    = 5 * time.Second
)

// unknownKey is a signing key of the fetched account JWT that is not one of mashctl's own keys. scoped is false for a
// plain signing key; role is the scoped signer's role.
type unknownKey struct {
	key, role string
	scoped    bool
}

func (u unknownKey) describe() string {
	if !u.scoped {
		return "plain signing key " + config.Clean(u.key)
	}
	return fmt.Sprintf("scoped signing key %s (role %s)", config.Clean(u.key), config.Clean(u.role))
}

// knownSigningKeys is the set of signing keys mashctl may find in the account JWT: the account identity key, the
// configured account signing key (signing_key) and the public key of every owner group signer
// in the key store. There are no per-zone signing keys any
// more (ADR 0091).
func knownSigningKeys(ks *ctlkeys.Authority, acctPub string) (map[string]bool, error) {
	known := map[string]bool{acctPub: true}
	if kp, pub, err := ks.Signing(); err == nil {
		kp.Wipe()
		known[pub] = true
	} else if !errors.Is(err, ctlkeys.ErrNoSigningKey) {
		return nil, err
	}
	groups, err := ks.GroupPublics()
	if err != nil {
		return nil, err
	}
	for _, pub := range groups {
		known[pub] = true
	}
	return known, nil
}

// configuredSigningKey is the public key of the configured account signing key (signing_key), or "" when none is set.
func configuredSigningKey(ks *ctlkeys.Authority) (string, error) {
	kp, pub, err := ks.Signing()
	if err != nil {
		if errors.Is(err, ctlkeys.ErrNoSigningKey) {
			return "", nil
		}
		return "", err
	}
	kp.Wipe()
	return pub, nil
}

// unknownKeyNote is the one explanation printed with an unknown signing key (a zone key, or a plain key).
const unknownKeyNote = "A scoped signing key whose template carries the old zone compiler's agents.<verb>.*.<owner>.{{tag(allow)}} or six-token agents.mail lines is a zone key of a zone policy from an older release, and ADR 0091 removed zones, so stay on the last zoned release until the label policy model ships. Any other signing key mashctl did not create, plain or scoped, belongs to someone else and is carried unchanged when mashctl rewrites the account JWT."

// pushAndCheck pushes token to the resolver and checks the answers against known (the servers the ping found): every
// known server must have acknowledged with code 200 and at least one must have answered. why is "" when all did.
func pushAndCheck(ctx context.Context, r Resolver, token string, known []string) (acks []ServerAck, why string) {
	acks, perr := r.Push(ctx, token, known)
	acked := map[string]bool{}
	var bad []string
	for _, a := range acks {
		acked[a.Server] = true
		if !a.OK() {
			bad = append(bad, fmt.Sprintf("%s: code %d %s", serverName(a), a.Code, config.Clean(a.Message)))
		}
	}
	var silent []string
	for _, k := range known {
		if !acked[k] {
			silent = append(silent, config.Clean(k))
		}
	}
	if perr == nil && len(bad) == 0 && len(acks) > 0 && len(silent) == 0 {
		return acks, ""
	}
	var parts []string
	switch {
	case perr != nil:
		parts = append(parts, perr.Error())
	case len(acks) == 0:
		parts = append(parts, "no server answered")
	}
	if len(bad) > 0 {
		parts = append(parts, "refused by "+strings.Join(bad, "; "))
	}
	if len(silent) > 0 {
		parts = append(parts, "no acknowledgement from "+strings.Join(silent, ", ")+" (known from the system account ping)")
	}
	return acks, strings.Join(parts, "; ")
}

func serverName(a ServerAck) string {
	if a.Server == "" {
		return "a server"
	}
	return config.Clean(a.Server) // a.Server is raw, the identity; clean it only to print
}

func sortedKeys(sk jwt.SigningKeys) []string {
	k := sk.Keys()
	sort.Strings(k)
	return k
}
