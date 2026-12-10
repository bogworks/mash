---
status: accepted
date: 2026-12-10
decision-makers: Randy Bias (mash maintainer), rule of 8 Dec 2026
---

# Only a High or Critical finding holds a merge, so the `medium-dispositions` status no longer gates either queue

Supersedes: ADR-0186

## Context and Problem Statement

[ADR 0186](0186-every-queue-entry-requires-the-medium-dispositions-status-and-docs-only-heads-report-success.md) made both queues wait on
the `medium-dispositions` status, so that a codex medium could not merge unanswered. On 8 Dec 2026 the maintainer ruled that only High and
Critical findings hold a merge. A medium is answered in the pull request, or becomes an issue, and does not stop the queue.

## Decision Drivers

* Randy, 8 Dec 2026: only High and Critical findings hold a merge.
* A queue must not depend on a status that holds a merge for something that is no longer a hold.
* The status still tells a reader which mediums are open.

## Considered Options

* Keep `medium-dispositions` as a queue condition (ADR 0186).
* Remove it from both queues; keep posting the status (chosen).

## Decision Outcome

Chosen option: the second. `.mergify.yml` no longer lists `check-success = medium-dispositions` in either queue's `queue_conditions` or
`merge_conditions`. The external watcher keeps posting the status, and a reader can still see it, but nothing waits on it. ADR 0177's entry conditions stand as later records amended them; only the
`medium-dispositions` condition of ADR 0186 goes.

### Consequences

* Good, because a medium no longer holds a merge, and the queues no longer depend on the watcher posting the status.
* Bad, because a medium can merge unanswered; the status and the follow-up issue are how it is tracked.

### Confirmation

`internal/release/mergify_test.go` checks that neither queue lists `medium-dispositions`, and `docs/branch-protection.md` says it no
longer gates.

## Pros and Cons of the Options

### Keep it as a condition

* Good, because nothing merges past an unanswered medium.
* Bad, because it holds merges for a finding the maintainer no longer treats as a hold.

### Remove it

* Good, because it matches the rule and removes a producer the queues depend on.
* Bad, because mediums depend on discipline, not on a gate.

## More Information

The rule of 8 Dec 2026 (planner mail #2544).
