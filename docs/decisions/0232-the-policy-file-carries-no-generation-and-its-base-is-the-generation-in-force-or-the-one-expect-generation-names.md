---
status: accepted
date: 2026-12-08
decision-makers: mash maintainer, through contract 0.6.0-security-policy r9.4 (REQ-011); recorded by the policy lane on the lead's word
---

# The policy file carries no generation, and its base is the generation in force or the one --expect-generation names

Amends: ADR-0098

## Context and Problem Statement

ADR 0098 puts the base generation in the list set's own content (`Base`) and refuses, before any other work, a list set
whose `Base` is not the generation in force. Contract 0.6.0-security-policy r9.4 REQ-011 has apply safe to re-run: the
policy file is the same file every time, so it cannot carry a generation that changes with each apply. Issue #2275.

## Decision Outcome

* The policy file carries no `generation` or `base_generation`; the decoder rejects them as unknown fields.
* The base of a submission is the generation in force, read from the ledger when apply starts. The next generation is
  the generation in force plus one.
* When the caller gives `--expect-generation N`, apply refuses before any other work if N is not the generation in
  force (`ErrExpectGeneration`). This replaces the stated base as the caller's check.
* A stale base is still refused before any work: the commit is a compare-and-commit on the base read at the start, and
  a generation that moved in between is refused (`ErrGenerationMoved`, "generation N was applied by someone else during
  this run").
* The three digests and their rules from ADR 0098 are unchanged.

## Consequences

* The same file can be applied again: same content as in force is "nothing to apply" and is re-proved on every server.
* A caller that wants ADR 0098's guarantee against a stale view passes `--expect-generation`.
