---
status: accepted
date: 2026-12-23
decision-makers: mash maintainers, as issue 2887 asks
---

# The unbound-endpoint warning dates a finished migration, and says when its read is incomplete

## Context and Problem Statement

[ADR 0252](0252-the-pre-policy-warning-names-endpoints-whose-credential-the-policy-does-not-bind.md) counts a migrated endpoint as bound when its old key was
revoked before the record's issue time. A revocation far older, left by an earlier reissue of the same key, passes that
test while the old credential still works. It also leaves a server that gave no account record out of the comparison
without a word ([issue #2887](https://github.com/bogworks/mash/issues/2887)). Both make the warning too quiet.

## Decision Drivers

* The warning is silent only when every endpoint it can see is bound.
* One rule for "migrated", shared with the migration script.

## Considered Options

* Date the revocation as `scripts/policymigrate` does, and call a partial read inconclusive (chosen).
* Keep any revocation as the sign, and compare only the servers that answered.

## Decision Outcome

Chosen option: the first. This amends ADR 0252 in two points and leaves the rest.

* A migrated key is bound only if its revocation reaches the record's issue time minus one second. A migrated record
  with no readable issue time is named.
* A server that did not answer, or whose account record is missing, makes the read inconclusive: the commands print the
  "could not tell" line in place of the names.

### Consequences

* Good, because silence now means every server was compared.
* Bad, because one silent server replaces the whole list with "could not tell".

### Confirmation

Unit tests in `internal/policy/engine` and `cmd/mashctl` (build tag `policy`) cover an older revocation and a server
with no account record.

## Pros and Cons of the Options

### Date the revocation, and call a partial read inconclusive

* Good, because neither gap stays quiet.

### Keep any revocation as the sign, and compare the servers that answered

* Good, because names are still listed when one server is silent.
* Bad, because both gaps stay.

## More Information

[Issue #2887](https://github.com/bogworks/mash/issues/2887).
