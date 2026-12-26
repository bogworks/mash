---
status: accepted
date: 2026-12-26
decision-makers: the mash maintainers
---

# The core knows nothing of Claude Code, and delivery is its own package

## Context and Problem Statement

`internal/endpoint` is the core of mash: the mailbox, identity and trust. It also holds how mail reaches a Claude Code
session: the files a hook reads, the wake-ups, the text given to the model. [ADR 0032](0032-host-adapter-seam.md) isolates
the agent host behind an adapter, but that code stayed in the core. A second harness, such as Pi, would have to take it
along or repeat it.

## Decision Drivers

* The core should be usable as a Go package by a program that is not Claude Code.
* No change in behaviour while the code moves.
* What two harnesses both need must exist once.

## Considered Options

* A. The core knows only a small interface; delivery is a package of its own.
* B. Delivery stays in the core, with a switch per harness.
* C. One delivery package per harness.

## Decision Outcome

Chosen option: A.

The core, `internal/endpoint`, may know that mail is held, settled, confirmed and batched, and that a state is recorded,
and it does these through a small interface that it calls. It may know nothing of Claude Code: not its hooks, its files,
its wake-ups, its session identity or any environment variable. The caller reads the environment and passes the session
identity in.

`internal/delivery` holds delivery: the files on disk, holding, settling, hook state and the detection of a session
without hooks. What only Claude Code has (the text of `hooks.json`, the instructions, the session identity) is in files of
its own in that package, named `claude_*.go`. What Pi uses too is shared.

The interface adds no type from outside the module to any API.

The code moves in steps, and the core does not meet this rule until the last one. The first step moves the instructions.

### Consequences

* Good, because the core can be read and tested without Claude Code.
* Good, because another harness reuses delivery and does not copy it.
* Bad, because the interface is one more boundary to keep, and state that one type holds now has to be split.

### Confirmation

* `internal/delivery` does not import `internal/endpoint`.
* `internal/delivery` is a protected path of `scripts/adrlint`, as `internal/endpoint` is.
* `internal/delivery/claude_instructions_test.go` and `claude_instructions_trust_test.go` hold the tests of the text given
  to Claude Code, among them `TestHookFrameCarriesTheTrustNotes`, which was in `internal/endpoint/hook_test.go`.
* No test checks yet that the core knows nothing of Claude Code.

## Pros and Cons of the Options

### A. A small interface and a package for delivery

* Good, because the rule can be seen in the imports and the file names.
* Bad, because moving the code takes several steps.

### B. A switch per harness in the core

* Good, because nothing moves.
* Bad, because every new harness changes the core.

### C. One delivery package per harness

* Good, because no harness sees another's code.
* Bad, because holding and settling would exist more than once and could drift apart.

## More Information

* ADR 0032 (the adapter seam), [ADR 0025](0025-a-local-spool-hands-mail-to-the-hook.md) (the spool).
