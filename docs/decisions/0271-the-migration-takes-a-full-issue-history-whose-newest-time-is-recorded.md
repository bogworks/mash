---
status: proposed
date: 2026-12-23
decision-makers: policy work under "mash 0.6.0 security policy", REQ-018; issue #2714
---

# The migration takes a full issue history whose newest time is recorded

## Context and Problem Statement

ADR 0209 says the migration script refuses a key whose issue history is at its cap, because the latest issue time of
that key may then be unknown. Since ADR 0262 the record can carry that time (`max_issued_at`) when entries have been
dropped. Such an endpoint still stopped the migration, and nothing said how to go on.

## Decision Drivers

* The new credential must be shown to be later than every old one.
* An endpoint with a long history must be able to migrate.

## Considered Options

* Accept a truncated history that is covered.
* Keep refusing every full history.

## Decision Outcome

The `credentials` step of `scripts/policymigrate` refuses a truncated history only when it is not covered, that is when
no entry carries the newest issue time. This is the read rule of ADR 0262. It replaces only the words "refused when the
history is at its cap" in ADR 0209; the rest of that ADR stands.

### Consequences

* A key with more than 64 entries and a recorded newest time is migrated.
* A full history without that time is refused, as before.

### Confirmation

Tests in `scripts/policymigrate`: a full covered history is migrated, and a full history without `max_issued_at` is
refused.

## Pros and Cons of the Options

### Accept a truncated history that is covered

* Good, because such an endpoint can be migrated and the newest issue time is still known.

### Keep refusing every full history

* Bad, because the endpoint stops the migration with no way on.

## More Information

Issue #2714; ADR 0209; ADR 0262.
