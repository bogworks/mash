---
status: proposed
date: 2026-12-04
decision-makers: Randy Bias (mash maintainer)
---

# A credential scan reports a refused delivery once and the cursor passes it

Amends: ADR-0225

## Context and Problem Statement

ADR 0225 keeps the scan's cursor before a delivery that is refused and reported, so the next command reports it again.
A flood of ordinary mail behind such a refusal then uses up the scan budget at the same place on every run, and a valid
delivery beyond the flood is never reached. Anyone who can mail the endpoint can do this on purpose with one bad
delivery (issue #2183). Is a refused delivery worth holding the cursor for?

## Decision Drivers

* A sender must not be able to stop a valid credential from being taken.
* No new state to keep.
* A refusal should still be seen by the person.

## Considered Options

* The cursor passes a refused delivery once the run that met it has reported it.
* A separate list of refused sequences, reported again by every command, with the cursor moving on (codex's
  suggestion on #2182).
* Leave the cursor before the refusal.

## Decision Outcome

Chosen option: "The cursor passes a refused delivery once the run that met it has reported it", the option the
coordinating reviewer named on #2183 and that needs no new state.

* A refused delivery is reported by the run that meets it. The cursor then moves past it like past ordinary mail, so
  the next run starts after it and does not report it again.
* Only a permanent refusal is passed: a fault of the delivery itself, which redelivery cannot cure (a wrong version, signer, account or key, an expired or not newer credential). A transient failure (the creds file locked or unreadable, a failed write) is reported and the cursor stays before it, so the next run tries it again.
* The cursor still stops at a read error, as in ADR 0225. The checks and the swap of ADR 0218 do not change, and a
  newer valid delivery after a refusal is still taken.

### Consequences

* Good, because a sender can no longer hold the cursor back, so a valid delivery beneath any amount of mail is
  reached.
* Good, because it adds no state file and no list.
* Bad, because a refusal is shown once, not by every command: ADR 0218 and ADR 0225 said it is shown again until the
  delivery is gone. A person who misses the one report can still find the refused mail in the inbox.

### Confirmation

Tests in `cmd/mash` run a refused delivery followed by a flood larger than one batch and a valid delivery, with a
budget of one batch: the refusal is reported once, the cursor passes it, and a later run takes the valid delivery. A
second `mash inbox` after a refusal reports nothing new.

## Pros and Cons of the Options

### The cursor passes a refused delivery once reported

* Good, because it closes the pinning case with no new state.
* Bad, because the refusal is shown once.

### A separate list of refused sequences

* Good, because every command can still report the refusal.
* Bad, because it is a new mechanism and a new file to keep consistent with the stream.

### Leave the cursor before the refusal

* Good, because nothing changes.
* Bad, because a sender can hold the cursor back for good.

## More Information

Issue #2183 records the case, ADR 0225 the cursor, ADR 0218 the credential delivery.
