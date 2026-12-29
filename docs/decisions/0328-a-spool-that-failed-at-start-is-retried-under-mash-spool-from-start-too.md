---
status: accepted
date: 2026-12-29
decision-makers: the mash maintainers
---

# A spool that failed at start is retried under MASH_SPOOL_FROM_START too

Amends: ADR-0107

## Context and Problem Statement

[ADR 0107](0107-mail-delivery-fails-closed-under-one-concrete-setting-mash-spool-required.md) has `mash serve` retry a
spool that cannot be made at start under `MASH_SPOOL_REQUIRED`. Under `MASH_SPOOL_FROM_START` alone, serve held the mail
unacked and never tried again, so a short failure at start left the session without mail by hook until it was restarted.
Should the retry run there too, and what holds once it succeeds?

## Decision Drivers

* A short failure at start does not last for the whole session.
* A message is still never acked on a channel write while there is no spool.
* A bind made late never touches the spool of another serve.
* No new setting.

## Considered Options

* A. Retry under `MASH_SPOOL_FROM_START` as under `MASH_SPOOL_REQUIRED`, and after success be as if the first bind had
  worked.
* B. Retry, and go on holding what the spool cannot take for the rest of the session.
* C. Leave it to a restart.

## Decision Outcome

Chosen option: A.

* Under `MASH_SPOOL_FROM_START`, on a host that takes channel events, a spool that cannot be made at start is retried
  every 5 seconds. Until it is bound, mail is held unacked in the inbox.
* After a successful bind the session is as if the first bind had worked: held mail is redelivered and spooled, and mail
  that the spool later will not take is delivered by the channel where it would have been.
* `MASH_SPOOL_REQUIRED` is as in ADR 0107: mail is never delivered by the channel, also after a successful bind. A host
  that takes no channel delivery is not changed.
* A late bind ends when the deliver loop ends. It changes nothing in the spool unless the name is confirmed held, checked
  under the spool lock.

### Consequences

* Good, because a session gets its mail by hook again without a restart.
* Bad, because a spool that stays broken is tried every 5 seconds for as long as the session runs.

### Confirmation

`TestServeSpoolFromStartBindsWhenTheFolderWorks` in `cmd/mash`: mail is held unacked while the spool cannot be made, is
spooled once it can, and a later message the spool will not take goes to the channel.
`TestPendingSpoolBindEndsWithTheDeliverLoop` and `TestSpoolBindWithoutTheNameLeavesTheSpool` in `internal/endpoint`.

## Pros and Cons of the Options

### B. Go on holding after a successful bind

* Good, because nothing would go to the channel after a failure at start.
* Bad, because one short failure would change how the session delivers for as long as it runs.

### C. Leave it to a restart

* Good, because it needs no code.
* Bad, because nothing tells a user that a restart would help.

## More Information

[ADR 0024](0024-mail-is-delivered-by-hook-the-channel-only-wakes.md) on delivery by hook.
