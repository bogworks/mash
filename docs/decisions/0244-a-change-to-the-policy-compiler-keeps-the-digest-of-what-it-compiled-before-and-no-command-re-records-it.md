---
status: accepted
date: 2026-12-10
decision-makers: mash lead, on #2394 (lead #430)
---

# A change to the policy compiler keeps the digest of what it compiled before, and no command re-records it

Amends: ADR-0098, ADR-0208

## Context and Problem Statement

A generation signs the digest of the compiled output (`DigestCompiled`, domain `mash.compiled.v2`). `mashctl policy apply` refuses a stored
list set that no longer digests to what the generation in force signed ("the stored list set does not digest to what generation N signed").
If a change to `listset.Compile` altered what it compiles for a list set already stored, every apply after the upgrade would hit that
refusal, and the operator has no remedy (#2394).

## Decision Drivers

* An upgrade must not strand a stored list set.
* No new mechanism without a ruling (#2394).

## Considered Options

* A. A new verb that proves the servers hold generation N and re-records its digest under the current compiler.
* B. No command; the error points to a documented reset step.
* C. A release rule: a compiler change keeps the digest of what it compiled before, pinned by a test (chosen).

## Decision Outcome

Chosen option: C. A new verb is a new mechanism, and policy is switched off in released binaries, so the problem is prevented, not repaired.

* A change to `Compile` must not alter the digested content (the permission lines, the endpoint names, the response permission) of any list
  set it compiled before. A reordering does not change the digest and is allowed.
* A digest that must change comes with a new domain (`mash.compiled.vN`) and the migration that goes with it, in the same release.
* `TestCompiledDigestsOfTheCorpusArePinned` pins the digest of the compiled output of the AT-004 corpus and of list sets lowered from group
  files. The golden file is rewritten only for a new domain; a new case has its line appended by hand.

### Confirmation

`TestCompiledDigestsOfTheCorpusArePinned` fails when the compiled digest of a pinned case changes.

### Consequences

* Good, because an upgrade cannot strand a stored list set, and no new command exists to keep correct.
* Bad, because the pin covers the shapes in its cases only; a compiler change that touches an uncovered shape is caught by review.
* Bad, because an operator who meets the refusal still has no command to clear it.

## Pros and Cons of the Options

### A. A re-record verb

* Good, because an operator has a way out.
* Bad, because it is a new mechanism that signs a digest the operator did not apply.

### B. A documented reset step

* Bad, because the reset discards the generation chain.

### C. A pinned digest

* Good, because it prevents the stranding and adds nothing to maintain.
* Bad, because it offers no way out once the rule is broken.

## More Information

Issue #2394; ADR 0098 (the digests a generation signs); ADR 0208 (`mash.compiled.v2`).
