---
status: proposed
date: 2026-12-23
decision-makers: mash maintainer
---

# An unchanged apply stores the list set lowered from the new file

## Context and Problem Statement

ADR 0247 says an apply whose compiled content is already in force replaces the stored policy file and its digest when the
bytes differ. The stored list set, which `policy show` prints, stayed that of the old file. A new rule for a group with no
endpoint was then missing from `policy show` while a later `endpoint create` in that group followed it (issue #2702).

## Decision Drivers

* `policy show` prints the rules that a later create follows.
* An unchanged apply uses no generation and pushes nothing (REQ-011).

## Considered Options

* Store the new file's list set and its digest with the file.
* Lower the stored file each time `policy show` runs.

## Decision Outcome

Chosen option: store the list set. It and the file are replaced unless the ledger already holds both, so a ledger with
the new file beside the old list set is put right by applying that file again. The list set, the file and their digests change; the generation, its base and the
account record do not. The rest of ADR 0247 stands.

### Consequences

* Good, because `policy show` and a later create agree.
* Bad, because the recorded content digest changes within a generation.

### Confirmation

Tests in `internal/policyapply` (the ledger holds the new file's rules), `internal/policy/engine` (the rules shown are the
rules a create uses) and `cmd/mashctl` (`TestShowPrintsTheRulesOfAnUnchangedApply`).

## Pros and Cons of the Options

### Store the list set

* Good, because every reader of the ledger sees one file's rules.
* Bad, because the recorded content digest changes within a generation.

### Lower the file in show

* Good, because the record does not change.
* Bad, because other readers of the stored list set would still see the old rules.

## More Information

ADR 0247; issue #2702.
