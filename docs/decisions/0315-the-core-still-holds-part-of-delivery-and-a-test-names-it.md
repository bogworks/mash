---
status: accepted
date: 2026-12-27
decision-makers: the mash maintainers
---

# The core still holds part of delivery, and a test names it

Amends: ADR-0302

## Context and Problem Statement

[ADR 0302](0302-the-core-knows-nothing-of-claude-code-and-delivery-is-its-own-package.md) puts delivery in
`internal/delivery`, lets the core do what it needs of it through a small interface, and lets the core know nothing of
Claude Code. After the move the core still runs part of delivery and holds delivery's state. What does it still hold,
how may it reach that state, and what keeps either from growing unseen?

## Decision Drivers

* No change in behaviour while the code moves.
* What decides an acknowledgement depends on the lease and on records that the core keeps.
* What stays must be written down where a change to it is noticed.

## Considered Options

* A. Leave these parts in the core, record them, and have a test list the core's names one by one.
* B. Move them all into `internal/delivery` before the move is called done.

## Decision Outcome

Chosen option: A.

The core, `internal/endpoint`, still holds:

* **The deliver loop** (`consume`, `deliverLoop`, `deliverBatch`, `spoolBatch`): one worker that gathers a batch, checks
  the lease, removes repeats, and hands the rest to delivery or to the channel. It orders the acknowledgements of that
  path.
* **The removal of repeats** (`dedupe`, `seenSet`): which signed mail was already shown. It acknowledges a repeat only
  while the lease is held, and records a dropped copy first. Delivery tells it what was marked and forgotten.
* **The waking count** (`wakingTracker`, `wakes`): the unread mail that should wake the endpoint. It is written into the
  lease, so other processes read it. Whether a message wakes also depends on the notes of what was asked.
* **The status note about waiting mail** (`status_notes.go`): it reads the wake settings, `wake_count` and `wake_age`,
  to say when more mail or older mail waits than the person allows.
* **The record of the session state**: the core's lease and run loops say when delivery's record is written and cleared.
* **Stopping the wake**: `Close` calls delivery's `StopWake`, which cancels the wake's background reads.
* **The session that holds the name** (`SessionIdent`, `ParentSession`, the launch token): the caller passes the session
  identifier and the token in, and the lease stores them so a later serve of the same session can take it over
  ([ADR 0092](0092-a-new-serve-of-the-same-session-takes-over-the-endpoint-lease.md)). `ParentSession` asks the
  operating system for the parent process. The errors about the token name its variable, `MASH_LAUNCH_TOKEN`; the core
  does not read it.
* **The state directory**: the core keeps its own records in the directory that `delivery.SpoolDir` names. To record
  which old refusals are taken as told, it takes the spool lock there (`delivery.LockSpool`), as the hooks write the
  same record ([ADR 0319](0319-say-that-mail-was-refused-and-who-it-claims-to-be-from.md)).

Delivery's state is opaque to the core. The core holds `delivery.DeliveryState` in the `Endpoint`, a `delivery.Held`
in the deliver loop, and a `delivery.Holding`, which it builds from the state and the core's side of the interface. It
passes these on and reaches what is in them only through their methods: `DeliveryState.Init`, `BindRequests`, `Record`,
`RecordEach` and `ClearRecord`, `NewHeld`, `Held.Redelivered`, and the methods of `Holding`. A `delivery.SpoolBind`
request goes from `BindRequests` to `ServeBind` unread.

`delivery.Pending` is not part of that state. It is the message both sides work on: the core builds it and reads its
fields.

So the rule of ADR 0302 is held for names: the core names nothing of Claude Code and reads no environment variable. The
words that stay are those of the parts above.

### Consequences

* Good, because nothing changes in how mail is acknowledged.
* Good, because a new name about an agent's session in the core fails a test until someone says why it is there.
* Good, because the fields of delivery's state can change without a change in the core's own code. Tests of the core
  still read and set them.
* Bad, because the list is one more thing to edit when a listed name changes.

### Confirmation

`TestCoreKnowsNothingOfClaudeCode` (`internal/endpoint/agentfree_test.go`) reads the core's non-test files, whatever
their build tags:

* they import neither `internal/spool`, `internal/claudesettings` nor `internal/host`;
* they call nothing of `os`, `syscall` or `golang.org/x/sys/unix` that reads the environment;
* they use nothing that a `claude_*.go` file of `internal/delivery` declares (its methods are judged by their type, in
  `TestCoreHoldsDeliveryStateAsOpaque`);
* every identifier and string literal with a word about an agent's session is listed in the test by name, with its
  reason. There is no exception by pattern, and a listed name that is gone fails the test.

`TestCoreHoldsDeliveryStateAsOpaque` (same file) type-checks the core's non-test files as built for Linux and for
macOS: none selects a field of `delivery.DeliveryState`, `delivery.Held`, `delivery.Holding` or `delivery.SpoolBind`,
and none writes a composite literal of one of them other than `delivery.Holding`.

The first test does not judge comments, file names or what the core imports. The second does not judge test files, or a
file that neither Linux nor macOS builds.

## Pros and Cons of the Options

### A. Leave the parts, record them, and list the names

* Good, because the code that decides acknowledgements stays as it is.
* Bad, because the core still runs the deliver loop and the records that delivery depends on.

### B. Move them all now

* Good, because the core would reach delivery through the interface alone.
* Bad, because the deliver loop, the lease check and the records would have to be split at once, with more risk of a
  change in behaviour.

## More Information

* ADR 0302 (the package), ADR 0092 (the takeover of a name by its own session).
