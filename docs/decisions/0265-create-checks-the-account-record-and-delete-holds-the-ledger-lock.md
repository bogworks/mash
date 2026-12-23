---
status: accepted
date: 2026-12-23
decision-makers: mash lead
---

# Create checks the account record it builds on, and delete holds the ledger lock

## Context and Problem Statement

Create under a policy (ADR 0247) wrote the account record it found on the servers. When that record had lost or changed
something mash put there, create went on, and on a rerun it pushed a lost scoped key back. Delete did not hold the ledger lock,
so an apply could restore the endpoint it was deleting.

## Decision Drivers

* A write by another tool must not be adopted without a word.
* mash is one tenant of the account: what other tenants hold is not its to check.
* A removed key cannot be told apart from a lost one.

## Considered Options

* Refuse when mash's own entries differ, and hold the ledger lock across delete (chosen).
* Keep writing what the servers hold, and push a lost key back.

## Decision Outcome

Chosen option: the first. It adds to ADR 0247 and departs from it only where a rerun put a lost key back.

* Before anything is pushed, on a rerun too, create compares the account record the servers hold with the committed one.
  It refuses, and changes nothing, when the scoped key of an endpoint in force is missing or has other settings, or when
  the revocation of a user key in the issue record is gone or dated earlier (for one made since the commit, only its
  presence is checked). Other tenants' keys and revocations, and the account's other settings, are not compared and are
  carried as the servers hold them. A lost key is not pushed back, since mash cannot tell it from one removed on purpose.
  Restoring the key file is the only repair, because a deleted address cannot be used again; there is no repair command.
* `endpoint delete` holds the ledger lock, taken before the name's lock and the key directory lock, until the directory
  record is gone, so that an apply cannot restore the endpoint it is deleting.

### Consequences

* Good, because a change made to mash's entries by another tool is reported before it is built on.
* Bad, because a lost key file with no backup cannot be repaired by any command.

### Confirmation

Tests in `internal/policy/engine` (the record check), `internal/ctlkeys` (the writers of the account) and `cmd/mashctl`
(delete against a running apply).

## Pros and Cons of the Options

### Refuse when mash's own entries differ

* Good, because nothing is adopted or restored silently.
* Bad, because a person has to undo the outside change first.

### Keep writing what the servers hold

* Good, because create rarely stops.
* Bad, because it can put back a key that was removed on purpose.

## More Information

ADR 0247; issues #2658, #2667 and #2710.
