---
status: proposed
date: 2026-12-04
decision-makers: Randy Bias (mash maintainer)
---

# events/poll returns at most 200 events per call

Amends: ADR-0215

## Context and Problem Statement

[ADR 0215](0215-mash-offers-mail-received-as-an-mcp-events-event-behind-the-events-feature.md) offers mail as the MCP
Events event `mail.received`, behind the experimental `events` feature. `events/poll` passed the client's `maxEvents`
to the inbox read with no upper bound, and the first read batch was sized from it, so one request could ask for the
whole inbox in one reply (issue #2178). How many events may one poll return?

## Decision Drivers

* One reply must not return an unbounded number of events.
* A client that asks for more must still get everything, by polling again.
* The default of 50 when `maxEvents` is not given stays.

## Considered Options

* Count a larger `maxEvents` as 200, with no error
* Refuse a `maxEvents` above the cap with an invalid-params error
* No cap

## Decision Outcome

Chosen option: "Count a larger `maxEvents` as 200, with no error".

* A `maxEvents` above 200 counts as 200. The reply's `hasMore` is true when the cap cut the batch, or when the read
  bound cut it (below), so the client polls again from the returned cursor. A reply could already hold fewer events
  than asked (the inbox holds fewer, or the event's arguments leave some mail out), so a client already handles that.
* 200 is four times the default: large enough that a client catching up on a full inbox needs few round trips, small
  enough that one reply stays a modest read and message.

### Consequences

* Good, because one reply's size is bounded.
* Good, because no client breaks: it gets fewer events and `hasMore`.
* Good, because the read behind a poll is bounded (issue #2205): it covers at most 800 sequences, four times the most
  one poll may return, however many are gone or forged, and the cursor moves to the last sequence read.
* Bad, because a client that wants a larger batch cannot have one; it polls more often.
* Bad, because a reply may hold no events with `hasMore` true, when the bound is reached inside a run of gone or
  forged mail; the client polls again from the cursor.

### Confirmation

`internal/mcp/events_test.go`, `TestPollCapsMaxEvents`: 500 messages and `maxEvents` 100000 give 200 events, `hasMore`
true, and the inbox read is never asked for more than 200. The reference page of `mash serve` states the cap.

## Pros and Cons of the Options

### Count a larger `maxEvents` as 200

* Good, because a client sees the normal paging it already handles.
* Bad, because the client is not told its value was lowered, other than by the count and `hasMore`.

### Refuse a larger `maxEvents`

* Good, because the client learns the limit at once.
* Bad, because a client that worked before now fails.

### No cap

* Good, because nothing changes.
* Bad, because one request can make serve read the whole inbox.

## More Information

Issue #2178 records the case; ADR 0215 the feature.
