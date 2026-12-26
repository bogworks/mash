---
status: accepted
date: 2026-12-26
decision-makers: the mash maintainers
---

# A removal and a reissue extend the name lock while they run

## Context and Problem Statement

[ADR 0058](0058-an-operation-under-the-name-lock-stops-before-the-lock-expires-and-rechecks-it-before-writes.md) stops an
operation under the name lock 25 seconds after it began to take the lock, whatever `admin_timeout` says. A delete or a
reissue waits about 16 seconds for the servers to confirm a revocation, and before that it reads the issue history of the
key one entry at a time. Over a slow connection both together can pass 25 seconds. The command then fails, and running it
again fails in the same way: with a round trip of 72 ms or more, a delete of an endpoint whose key has a full issue history
never finished.

## Decision Drivers

* A delete that is slow, but not stuck, must finish.
* The guard of ADR 0058 must hold: nothing is changed under a lock that another admin may hold.
* No new setting, and no change to what is stored.

## Considered Options

* A. Extend the lock while the operation runs.
* B. A longer lock.
* C. Read the issue history faster, and keep the limit.

## Decision Outcome

Chosen option: A. A removal (`Deprovision`, `DeprovisionIfUser`) and `WithNameLock`, which a reissue uses, rewrite their
lock key with a new expiry every 10 seconds, as a compare-and-set on the revision they hold. The context of the operation
ends 5 seconds before the expiry of the last rewrite that succeeded, so it ends as before when the lock cannot be extended.
The check before each write is unchanged: it refuses when somebody else took the lock. What limits a slow operation is now
`admin_timeout`.

This replaces the sentence of ADR 0058 that an operation which needs more than 25 seconds fails, for these operations.
Suspend, resume, provisioning and the changes of limits keep the fixed lock: none of them waits for a revocation.

### Consequences

* Good, because a delete or a reissue over a slow connection finishes at its first run, given enough `admin_timeout`.
* Good, because the lock of a command that was killed still expires within 30 seconds of its last rewrite.
* Bad, because a command that hangs holds the lock until its `admin_timeout`, and others wait or are told to try again.
* Bad, because with the default `admin_timeout` of 30 seconds a very slow connection still needs a higher one.

### Confirmation

* `internal/admin/lock_refresh_test.go`: a removal that takes longer than its lock finishes while another admin's try for
  the lock is refused; one whose lock is not extended, or is taken during the revocation, stops with the record and the
  inbox in place.
* `TestEndpointDeleteOverASlowConnection` in `cmd/mashctl`: a delete of a key with a full issue history, at round trips of
  72 ms and 200 ms.

## Pros and Cons of the Options

### A. Extend the lock while the operation runs

* Good, because the time a command needs no longer matters to the lock.
* Bad, because the lock has a background task while it is held.

### B. A longer lock

* Good, because it is one number.
* Bad, because a killed command blocks the endpoint for longer, and any fixed length is too short for some connection.

### C. Read the issue history faster

* Good, because the command also becomes faster.
* Bad, because the limit stays: the wait for the revocation alone takes most of it, and grows with the connection too.

## More Information

* Issue [3087](https://github.com/bogworks/mash/issues/3087); ADR 0058 (amended: its sentence on operations over 25 seconds).
