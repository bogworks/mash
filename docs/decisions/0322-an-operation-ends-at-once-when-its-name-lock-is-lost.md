---
status: accepted
date: 2026-12-27
decision-makers: the mash maintainers
---

# An operation ends at once when its name lock is lost

Amends: ADR-0299

## Context and Problem Statement

[ADR 0299](0299-a-removal-and-a-reissue-extend-the-name-lock-while-they-run.md) extends the name lock of a removal and
of `WithNameLock` while they run. Three things about it were open (issue 3095):

* When an extension found that another administrator had the lock, the operation went on until 5 seconds before the
  expiry of its last extension, up to 25 seconds. The check before each write refused, but a revocation that was already
  on its way ran beside the other administrator's work.
* A step that went on after the operation's time had ended kept the lock, because the extensions went on too.
* An extension that the server stored, but whose answer was lost, looked at the next extension like the lock of somebody
  else. The operation then lost its own lock.

## Decision Drivers

* Two administrators never change one endpoint at the same time.
* A lost answer on a slow connection does not stop a command that still has its lock.
* No new setting, and no change to what is stored.

## Considered Options

* A. End the operation when the loss is found, stop extending when the operation ends, and recognize an own extension.
* B. Leave it to the check before each write.

## Decision Outcome

Chosen option: A.

* An extension that finds the lock taken or removed ends the operation's context at once, with the cause `ErrLockLost`.
  This is in addition to the end 5 seconds before the expiry of the last extension that succeeded.
* When the operation's context has ended, for whatever reason, the lock is not extended any more. This makes the
  sentence of ADR 0299 on a command that hangs exact: it holds the lock until its `admin_timeout`, and then until the last
  extension expires, 30 seconds at most.
* When an extension or the check before a write finds another revision than the one it knows, it looks at the stored
  entry. The lock is still held, until the time in the entry, when the entry is newer and has this lock's own owner. The
  owner is random for each lock that is taken, so no other command writes it. In every other case, also when the entry
  cannot be read, the lock is lost.

A revocation that is cut off like this may have reached some servers or all of them. The message says that the command
could not confirm that the old key is cancelled. Only when the check before the revocation refused does it say that this
run did not cancel it.

Under a policy, `reissue` and the delete of an endpoint that is already deleted report the interrupted push itself, without
the lost lock. No release has policies switched on.

### Consequences

* Good, because the first command stops within 10 seconds of the loss. Only a read of the servers that is under way then may
  go on for up to 5 seconds more; it changes nothing.
* Good, because running a command again after a lost answer is no longer needed.
* Bad, because a revocation that is cut off has to be confirmed by running the command again.

### Confirmation

`TestPushStopsWhenTheContextIsCancelled` in `internal/apply`: a running push ends with its context.
`internal/admin/lock_refresh_test.go`: a revocation ends when the lock is lost; two administrators never both pass the
check; a step that hangs does not keep the lock; an entry is taken as an own extension only when it is newer and has the
own owner. The messages: `TestReissueLosesTheLockDuringTheRevocation` in `internal/enroll` and
`TestEndpointDeleteLosesTheLockDuringThePush` and
`TestEndpointRenewLosesTheLockDuringThePush` in `cmd/mashctl`.

## Pros and Cons of the Options

### B. Leave it to the check before each write

* Good, because it needs no code: nothing is written under a lost lock.
* Bad, because a revocation that has started goes on beside the other administrator's work.

## More Information

Issue [3095](https://github.com/bogworks/mash/issues/3095).
