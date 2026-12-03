---
status: accepted
date: 2026-12-03
decision-makers: Randy Bias (mash maintainer)
---

# `mash status` says "starting" for the first 15 seconds of a session

Amends: ADR-0211

## Context and Problem Statement

Since 0.6.2 `mash status` reports an endpoint online only once its session has registered. A new `mash serve` that
replaces a running one waits 10 seconds before it reads mail ([ADR 0211](0211-the-lease-read-runs-every-5-seconds-and-the-takeover-grace-is-10.md)),
so right after a session starts, a shell's `mash status` said `ready, offline` with no hint that it clears by itself. A
person who restarted in response paid the 10-second wait again (issue #2110, the CLI critique's one high finding). How does
status tell a session that is starting from one that is offline for good?

## Decision Drivers

* The first minute of a session is when a newcomer looks at status.
* No advice to restart where waiting is enough.
* No new long timer: reuse the grace from ADR 0211.
* An old lease record, written by an earlier mash, must still read.

## Considered Options

* Keep `ready, offline`.
* Say `starting` for a bounded window after the session took its lease (chosen).

## Decision Outcome

Chosen: the lease record gains an optional `started` field, the time the holding serve took the lease (RFC3339 with
nanoseconds), kept across refreshes (the existing `since` is rewritten on each refresh). It is stamped just before the
write that wins the lease, fresh on each attempt, so a slow write or a takeover retry does not use up the window before
the lease is held. Only shell `mash status` says `starting`; the in-session `status` tool does not. Status says `ready, starting; online by itself in
a few seconds` when the lease is held, the serve has not registered and `started` is less than 15 seconds ago: the
takeover grace of ADR 0211 (10 s) plus one lease read interval (5 s). A lease without `started`, such as an older one or
another holder's key, reads as offline as before. After the window it says `ready, offline`. The usual `--json` is
unchanged; `--detail --json` gains `starting` beside `online`.

### Consequences

* Good, because a newcomer is told it clears by itself, and is not tempted to restart.
* Good, because the window is built from two existing constants.
* Neutral, because the lease record gains an optional field; older readers ignore it and older leases lack it.
* Bad, because a serve that never registers reads `starting` for 15 seconds before it reads `offline`.

### Confirmation

`cmd/mash/status_registered_test.go` (starting inside the window, offline after it) and `internal/cmdcore/cmds/health_test.go`,
and the `status` case in `spec/mash.json`.

## Pros and Cons of the Options

### Keep `ready, offline`

* Good, because it changes nothing.
* Bad, because it reads as a fault and invites a restart that costs another wait.

### Say `starting` for a bounded window

* Good, because it is true and bounded.
* Bad, because it needs a new lease field.

## More Information

Issue #2110; [ADR 0211](0211-the-lease-read-runs-every-5-seconds-and-the-takeover-grace-is-10.md).
