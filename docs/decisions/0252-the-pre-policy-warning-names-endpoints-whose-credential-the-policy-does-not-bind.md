---
status: accepted
date: 2026-12-10
decision-makers: Randy Bias (mash maintainer), calls recorded in mash mail #477
---

# The pre-policy warning names endpoints whose credential the policy does not bind

## Context and Problem Statement

REQ-010 of the 0.6.0 security policy contract says that until the migration has finished, `policy apply` and `policy show` warn
"N endpoints issued before this policy are not bound by it", naming them (REQ-012 adds `policy plan`). Issue #2307 proposed the
test "the endpoint's issue record has generation 0". That test is wrong once the migration exists: the migration re-signs each
credential with the endpoint's scoped key, so the policy binds it, but records it with generation 0 and the tag `resigned`. Every
migrated endpoint would be named for as long as a policy is in force, and people would learn to ignore the warning. The tag
alone is not enough either: the migration writes it at step 2, and the endpoint's old credential works until step 4 revokes its
key.

## Decision Drivers

* The warning names only credentials the policy really does not bind.
* A credential made or reissued under a policy (generation above 0) and a migrated one (tag `resigned`, old key revoked) are
  bound.
* A credential that was killed (a delete or retire revoked its key) is not a credential the policy fails to bind.
* Read-only: no new mechanism, no change to records, no change on the wire.
* Policy code stays behind the `policy` tag and is not linked into released binaries (ADR 0231).

## Considered Options

* An endpoint is unbound when its current user key has no live issue record, or one with generation 0 and no `resigned` tag,
  or one with the tag whose key the account does not yet revoke; a revoked credential is not counted (chosen).
* Generation 0 alone (the issue's proposal).
* Stamp the migrated records with the generation in force (#2523) and keep generation 0 as the test.

## Decision Outcome

Chosen option: the first.

* The tag `resigned` is exported from `internal/store` as `store.TagResigned`; the migration uses it, so the two cannot drift.
* `engine.Unbound` reads the directory, the issue records and the account's revocations (user public key to revocation time)
  once each and returns the sorted names of this owner's endpoints that are unbound. The revocations are those `policy show`
  and `policy plan` already read: the account JWTs the servers apply, else the one the ledger holds for the generation in
  force; a key counts as revoked only when every JWT revokes it. For each endpoint it takes the issue record R of the
  directory's current user key K:
  * K is revoked at or after R's issue time, or R is marked revoked: the credential is dead, the endpoint is not counted.
  * No record for K: unbound.
  * Generation 0 and no `resigned` tag: unbound (issued before any policy).
  * The tag, and K has no revocation entry at all: unbound (the migration has not reached step 4).
  * Generation above 0, or the tag and K revoked before R's issue time (the finished migration): bound.
  Other owners' endpoints are not counted.
* `policy show`, `policy plan` and `policy apply` print `warning: N endpoints issued before this policy are not bound by it`, the
  names (ten, then "and M more"; `--detail` lists all). Only `policy show`, where a policy is in force, adds the hint
  `mashctl endpoint reissue NAME`: before the first apply a reissue signs a legacy credential and would leave the endpoint
  named, so plan and apply print the warning and the names without a hint. `--json` carries the names in an `unbound` field.
  Create and reissue print nothing: they make bound credentials.
* If the read fails the commands say so in one line, folded at 80 columns, and go on; `policy show --json` adds the reason as
  `unbound_error`, and `policy plan --json` keeps the line in `warnings`.

### Consequences

* Good, because the warning goes away when each endpoint is reissued or its migration has finished, and names nothing else.
* Good, because a credential that a delete or retire killed is not named.
* Good, because the migration and the warning share one definition of "migrated".
* Bad, because a migrated endpoint is named from step 2 until step 4 revokes its old key, and stays named if step 4 never
  reaches it (a host that never received its new credential): that is the warning working, not a false alarm.
* Bad, because a server that has not yet applied the revocation keeps the endpoint named until every server holds it.
* Bad, because an endpoint whose record was written by a pre-policy release with a `resigned` tag by hand would count as bound; no
  release writes that tag outside the migration.

### Confirmation

Unit tests in `internal/policy/engine` (tagged and not yet revoked, tagged after step 4, revoked at or after issue, killed
policy endpoint, legacy, policy-created and other owners' endpoints) and `cmd/mashctl` (text, singular, over ten names, hint
in show only, JSON, nothing when zero, a failed read in show and plan, text and JSON). The release gate's unlinked-packages check confirms no released
binary links the policy code.

## Pros and Cons of the Options

### Generation 0 alone

* Good, because it needs no tag.
* Bad, because it names every migrated endpoint.

### Stamp migrated records with the generation in force

* Good, because the test stays one number.
* Bad, because the migration runs before the first apply, so the generation in force is still 0 then (#2523).

## More Information

`contracts/0.6.0-security-policy.md`, REQ-010 and REQ-012; issues #2307 and #2523. ADR 0249 for reissue under a policy.
