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
migrated endpoint would be named for as long as a policy is in force, and people would learn to ignore the warning.

## Decision Drivers

* The warning names only credentials the policy really does not bind.
* A credential made or reissued under a policy (generation above 0) and a migrated one (tag `resigned`) are bound.
* Read-only: no new mechanism, no change to records, no change on the wire.
* Policy code stays behind the `policy` tag and is not linked into released binaries (ADR 0231).

## Considered Options

* An endpoint is unbound when its current user key has no live issue record, or one with generation 0 and no `resigned` tag
  (chosen).
* Generation 0 alone (the issue's proposal).
* Stamp the migrated records with the generation in force (#2523) and keep generation 0 as the test.

## Decision Outcome

Chosen option: the first.

* The tag `resigned` is exported from `internal/store` as `store.TagResigned`; the migration uses it, so the two cannot drift.
* `engine.Unbound` reads the directory and the issue records once each and returns the sorted names of this owner's endpoints
  that are unbound. Revoked keys and other owners' endpoints are not counted.
* `policy show`, `policy plan` and `policy apply` print `warning: N endpoints issued before this policy are not bound by it`, the
  names (ten, then "and M more"; `--detail` lists all) and the hint `mashctl endpoint reissue NAME`. `--json` carries the names in
  an `unbound` field. Create and reissue print nothing: they make bound credentials.
* If the read fails the commands say so in one line and go on.

### Consequences

* Good, because the warning goes away exactly when each endpoint is reissued or migrated, and names nothing else.
* Good, because the migration and the warning share one definition of "migrated".
* Bad, because an endpoint whose record was written by a pre-policy release with a `resigned` tag by hand would count as bound; no
  release writes that tag outside the migration.

### Confirmation

Unit tests in `internal/policy/engine` (migrated, policy-created, legacy, revoked and other owners' endpoints) and `cmd/mashctl`
(text, singular, over ten names, hint, JSON, nothing when zero). The release gate's unlinked-packages check confirms no released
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
