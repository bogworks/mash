---
status: accepted
date: 2026-12-08
decision-makers: mash maintainer, through contract 0.6.0-security-policy r9.4 (REQ-011)
---

# The policy file carries no generation, and its base is the generation in force or the one --expect-generation names

Amends: ADR-0098

## Context and Problem Statement

ADR 0098 puts the base generation in the list set's own content (`Base`) and refuses, before any other work, a list set
whose `Base` is not the generation in force. Contract 0.6.0-security-policy r9.4 REQ-011 has apply safe to re-run: the
policy file is the same file every time, so it cannot carry a generation that changes with each apply (issue #2275).

## Decision Drivers

* Apply must be safe to run again with the same file.
* A stale view must still change nothing and be refused before any other work.

## Considered Options

* Keep `Base` in the file (ADR 0098).
* The file carries no generation; the base is read from the ledger, and the caller may state the generation it expects
  with `--expect-generation` (chosen).

## Decision Outcome

Chosen option: the second.

* The policy file carries no `generation` or `base_generation`; the decoder rejects them as unknown fields.
* The base of a submission is the generation in force, read from the ledger when apply starts; the next generation is
  that plus one.
* With `--expect-generation N`, apply refuses before any other work if N is not the generation in force.
* A generation that moves between the read and the commit is refused (compare-and-commit): "generation N was applied
  by another run" (r9.5 shortened the wording to fit 80 columns; the rule is unchanged).
* The three digests and their rules from ADR 0098 are unchanged.

### Consequences

* Good: the same file applies again; the same content as in force is "nothing to apply" and is re-proved on every
  server.
* Neutral: a caller that wants the stale-view guarantee of ADR 0098 passes `--expect-generation`.

### Confirmation

Unit tests in `internal/policyapply` and `internal/listset` (expect-generation, generation moved, unknown fields) and
the end-to-end tests in `scripts/policye2e`.

## Pros and Cons of the Options

### Keep `Base` in the file

* Good: the stale check is in the file itself.
* Bad: the file changes on every apply, so it cannot be applied again unchanged.

### No generation in the file

* Good: the file is the policy and nothing else.
* Bad: the stale check is the caller's choice (`--expect-generation`) unless the commit catches it.

## More Information

Contract 0.6.0-security-policy r9.4 REQ-011; ADR 0098; issue #2275.
