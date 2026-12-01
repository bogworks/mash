---
status: accepted
date: 2026-12-01
decision-makers: mash lead (issue #2048)
---

# A directory write reads only the newest record

Amends: ADR-0065

## Context and Problem Statement

[ADR 0065](0065-a-directory-poll-reloads-only-when-the-directory-stream-moved-and-is-jittered.md) makes a running
endpoint poll the directory stream's state, and says that when the state moved "the endpoint does today's full reload"
(the filtered stream info and one direct get per record). That is cheap while the directory is idle, but one write still
costs every running endpoint one get per record: M endpoints and N records make M x (N+2) requests for one write.
Measured at 100 running endpoints (issue #2048): one write cost 10,203 direct gets and 5.6 MB. At 500 endpoints the
same arithmetic gives about 250,500 gets.

## Decision Drivers

* A write should cost each endpoint a few requests, not the size of the directory.
* The permissions of an endpoint stay as they are ([ADR 0007](0007-one-nats-user-per-endpoint-least-privilege.md)): stream info
  and direct gets on the directory, no consumer, no new grant.
* A changed value under an existing key must be seen, not only a new or removed key.

## Considered Options

* Keep the full reload.
* A KV watch or a core subscription to the directory's subjects.
* The documented `last_by_subj` body on the bare `$JS.API.DIRECT.GET.KV_<dir>` subject.
* Diff the key list.
* When the stream moved by exactly one message, read only that message; otherwise the full reload.

## Decision Outcome

Chosen option: read only the newest message when the stream moved by exactly one message.

When a poll's state has the same `Created` as the last loaded state, a `LastSeq` exactly one higher and a message count
the same or one higher, and the forced reload is not due, the endpoint makes one direct get on the whole bucket,
`$JS.API.DIRECT.GET.KV_<dir>.$KV.<dir>.>` with an empty body. The server answers with the newest message of the stream
and the headers `Nats-Subject`, `Nats-Sequence` and, for a delete or purge marker, `KV-Operation`. The endpoint accepts
the reply only when `Nats-Sequence` is the new `LastSeq` and `Nats-Subject` is a key of the bucket. It then does what the
full reload does for that one key: a put is parsed and installed (a record that fails the check is skipped with the
usual warning), a delete or purge drops the key. The new state is recorded as loaded. This does not reset the forced
reload clock: only a full reload does.

Everything else is today's full reload, unchanged: the first load, more than one message, a changed `Created`, a forced
reload that is due, and any error. A delta that fails in any way (error status, wrong sequence, bad subject, request
error) falls back to the full reload in the same poll. One message leaves the count the same (a change or a delete marker under a key with history 1) or one higher (a new
key); any other count, such as after a purge of the stream, means more happened and takes the full reload.

The newest message must also explain the count change: with the count the same, its key must be one the endpoint
already holds (an update or a delete of it); with the count one higher, it must be a put of a key the endpoint does not
hold. Otherwise the full reload runs. This closes the purge or removed-message case, where a removed record would
otherwise stay trusted until the forced reload.

ADR 0065 is otherwise unchanged; this record changes its full reload on a moved state, for the one-message case only.

### Confirmation

* `internal/endpoint/dirpoll_test.go`: `TestDirPollerOneStepLoadsOnlyTheNewest` and the other `TestDirPoller` step
  tests.
* `internal/endpoint/directory_budget_test.go`: `TestDirectoryWriteBudget`, `TestDirectoryDeleteBudget` and
  `TestDirectoryTwoWritesInOnePollConverge`, `TestDirectoryRemovedRecordNotKeptByNewKey` and
  `TestDirectoryPurgedStreamThenOnePutDropsAll`.

### Consequences

* Good, because a write costs each endpoint two requests (the state and one get) instead of N+2: M x 2 for the directory.
* Good, because no permission and no consumer is added.
* Bad, because it relies on the server accepting a wildcard in a direct-get subject. A server in pedantic mode refuses
  it; every write then falls back to the full reload, so the directory is still correct, only as costly as before.
* Neutral, because two writes inside one poll still cost the full reload.

## Pros and Cons of the Options

### Keep the full reload

* Good, because it is the simplest.
* Bad, because a write costs M x (N+2) requests.

### A KV watch or a core subscription

* Good, because changes are pushed.
* Bad, because a watch needs a consumer and a subscription needs a subscribe grant, which ADR 0007 and ADR 0065 reject.

### The `last_by_subj` body on the bare direct-get subject

* Good, because it is the documented form.
* Bad, because it needs a publish grant that endpoints do not have.

### Diff the key list

* Good, because the key list is one request.
* Bad, because it cannot see a changed value under an existing key.

### Read the newest message after a one-message move

* Good, because it sees a new, changed and deleted key with one get, inside the existing grant.
* Bad, because of the pedantic-server case above, which costs only speed.

## More Information

* `internal/endpoint/dirpoll.go`, `DirPoller.TickStep`; `internal/endpoint/directory.go`, `loadDirectoryNewest`;
  `internal/endpoint/client.go`, `directGetNewest`.
* Issue #2048.
