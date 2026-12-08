---
status: accepted
date: 2026-12-08
decision-makers: mash lead
---

# A server holds the committed generation when it holds the committed account JWT or it with revocations added since

Amends: ADR-0117

## Context and Problem Statement

[ADR 0117](0117-the-gate-matches-the-final-account-jwt-the-servers-hold-after-the-rotations-revocations.md) has a server on
the generation in force only when its account JWT string equals the committed JWT the ledger stores. The apply gate's
probe revocations re-sign the account JWT after the commit, so a server on an applied generation holds the committed JWT
plus a revocation, not the committed string. The policy scenario-6 end-to-end run found it: `mashctl policy show`
reported "generation unknown" on an applied cluster. Which JWT does a server hold when it is on the committed generation?

## Decision Drivers

* A probe revocation must not move a server off its generation.
* A change to any other claim (a limit, a signing key, a scope, a permission) is a different generation.
* One rule, in one place, for `policy show` and for the apply's later re-proof.

## Considered Options

* A. The committed JWT, or it with revocations added since, in one helper (chosen).
* B. Match by `GenerationOf` over a candidate rebuilt from the committed JWT.
* C. Match by the claims ID.

## Decision Outcome

Chosen: A. `policyapply.HoldsCommitted(held, committed)` is true when `held` is the committed JWT, or when both decode
(the decode verifies each signature), every claim other than the claims ID (`jti`), the issued-at time (`iat`) and the
revocations is equal, and every committed revocation is kept at a time no earlier than committed
(`policyapply.KeepsRevocations`). Extra revocations are allowed. When it does not hold it says why. `mashctl policy show`
uses it for the generation in force, and the apply's re-proof will use it later. The pending generation is still matched
exactly: the server's JWT is the pushed one, whole.

### Confirmation

`internal/policyapply/holds_committed_test.go` (`TestHoldsCommitted`) and the end-to-end show tests in
`cmd/mashctl/policy_show_test.go`: a later revocation is on the generation; a missing or earlier revocation, a changed
account limit, other or extra signing keys and other permissions are not; a foreign scoped key whose role equals an
endpoint's, held exactly, is.

### Consequences

* Good, because a server with probe revocations is on its generation again.
* Good, because a change to limits, keys, scopes or permissions still fails the match.
* Good, because the rule needs no key store and no candidate, so a foreign scoped key cannot make a JWT unknown.
* Neutral, because extra revocations pass: they are never lowered, and the committed ones are kept.
* Bad, because a revocation added by anyone is not told apart from a probe's.

## Pros and Cons of the Options

### B. Match by `GenerationOf`

* Good, because it is the gate's own reading.
* Bad, because it is too loose: other account claims, or a foreign key's scope, can change and still pass.
* Bad, because it is fragile: a foreign scoped key sharing an endpoint's role makes even the committed JWT unknown, and a
  duplicate kept role overwrites silently.

### C. Match by the claims ID

* Good, because it is cheap.
* Bad, because it hides changed claims, and the probe's re-signing changes the ID anyway.

## More Information

* ADR 0117, which this amends; ADR 0100 (the applied gate).
