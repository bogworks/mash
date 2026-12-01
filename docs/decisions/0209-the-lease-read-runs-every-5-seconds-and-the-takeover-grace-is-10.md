---
status: accepted
date: 2026-12-01
decision-makers: planner (ruling relayed by the mash lead, mail #281, 2026-12-01)
---

# The lease read runs every 5 seconds and the takeover grace is 10

Amends: ADR-0092

## Context and Problem Statement

[ADR 0092](0092-a-new-serve-of-the-same-session-takes-over-the-endpoint-lease.md) has the earlier serve read its lease
key every second to learn of a takeover, and the new serve wait 2 x that (2 s) before it reads mail. Measuring idle
traffic for the NATS usage page (card 257) showed that the 1 s read is nearly all of an idle endpoint's cost to its
server: 1.3 msgs/s each way per endpoint, against 0.5 at 5 s and 0.4 at 10 s (issue #2046). The planner asked whether a
watch could replace the read. It cannot: a KV watch needs a consumer-create or subscribe grant on the lease bucket that
endpoint credentials do not have, and adding one means reissuing every endpoint's credentials. An accepted ADR is not
rewritten, so the new timing is a record of its own.

## Decision Drivers

* An idle endpoint should cost its server little (about 0.5 msgs/s each way, not 1.3).
* No new grant, no credential change, nothing that does not reach 0.5.x endpoints.
* The fence of ADR 0092 (a live lease read before each delivery and ack) must stay as it is.

## Considered Options

* Keep 1 s and accept 1.3 msgs/s per idle endpoint.
* A KV watch: refused, the credentials lack the grants.
* Read every 5 s, grace 2 x (10 s).
* Read every 5 s, grace left at 2 s.

## Decision Outcome

Chosen: read every 5 s (`LeaseWatchEvery`) and keep the grace at 2 x the interval, so 10 s. The grace has to cover
one interval for the old holder to notice, so it follows the interval. Nothing else of ADR 0092 changes: delivery and
ack are still confirmed by a live lease read (reused for 200 ms), so a late notice never delivers or acknowledges mail
after a takeover; only the time the earlier serve takes to step down, and the time the new serve waits before it reads
mail, grow.

### Consequences

* Good, because an idle endpoint costs about 0.5 msgs/s each way instead of 1.3; a budget test holds it (0.8 each way).
* Bad, because a new serve of the same session that takes the lease from a live earlier serve reads no mail for 10 s
  instead of 2. The grace holds back mail only; the prompt service and discovery are not affected. A takeover of a free
  or dead holder has no grace.
* Bad, because the earlier serve may take up to 5 s, not 1 s, to say it was superseded.
* Neutral, because tests that relied on the 1 s value set `LeaseWatchEvery` themselves.

## More Information

* Amends: [ADR 0092](0092-a-new-serve-of-the-same-session-takes-over-the-endpoint-lease.md) (watch interval and grace).
* Issue #2046, pull request #2047.
