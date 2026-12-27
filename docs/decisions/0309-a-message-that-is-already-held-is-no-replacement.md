---
status: accepted
date: 2026-12-27
decision-makers: mash lead
---

# A message that is already held is no replacement

Amends: ADR-0253

## Context and Problem Statement

A running endpoint reads one message when the directory stream moved by one, and takes a flat message count with a newest key it holds
for a replacement ([ADR 0210](0210-a-directory-write-reads-only-the-newest-record.md)).
[ADR 0253](0253-a-key-learned-outside-the-directory-poll-is-no-replacement.md) excepts a key that sender lookup learned
outside the poll, by a mark that a full load clears. Two loads still get around the mark:

* a full load made beside the poll, as the Go package's `Who` does while the name is held, installs a new key without a mark, and
  clears the marks of others;
* the poll records the stream state it read before its own full load. A key put between the two is installed by that load, but is not
  in the recorded state.

When an older record is then removed with no marker, the count is flat, the newest key is held and not marked, and the removed record
stays trusted until the forced reload.

## Decision Drivers

* A removed record must not stay trusted because something else read the directory at the wrong moment.
* The rule should not depend on who loaded a record.
* A step that reads one message stays the usual case.

## Considered Options

* Mark the keys that every other full load installs, and let only the poll's load clear marks.
* Refuse the one-message step when the newest message is already held (chosen).

## Decision Outcome

Chosen option: the second. In a flat-count step, when the endpoint already holds the newest key at that message's own sequence, the
step returns an error and the poll does the full reload. A record held at that sequence was read by something else than this step,
so the poll has not counted the message, and it may be a new one. A key that was in the recorded state is held at a lower sequence.

The marks of ADR 0253 stay as they are. The first option leaves the second of the two loads open.

### Confirmation

* `internal/endpoint/directory_learned_outside_test.go`: one reload beside the poll, two reloads, and a key put between the poll's state
  read and its load, each followed by a removal with no marker.

### Consequences

* Good, because it does not matter who loaded the record, or which load cleared a mark.
* Bad, because an update that something else read before the poll costs one more full reload.

## Pros and Cons of the Options

### Mark the keys of every other full load

* Good, because an update that something else read first still costs one read.
* Bad, because a key put between the poll's state read and its own load gets no mark.
* Bad, because every load has to say whose it is.

### Refuse the one-message step when the message is already held

* Good, because one comparison covers both loads.
* Bad, because it costs one more full reload now and then.

## More Information

* [ADR 0210](0210-a-directory-write-reads-only-the-newest-record.md) (the one-message step) and
  [ADR 0253](0253-a-key-learned-outside-the-directory-poll-is-no-replacement.md) (the marks).
