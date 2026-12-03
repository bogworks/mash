---
status: accepted
date: 2026-12-02
decision-makers: Randy Bias (mash maintainer)
---

# mashctl counts refused mail over the newest 1000 stored messages

Amends: ADR-0174

## Context and Problem Statement

[ADR 0174](0174-refused-mail-is-listed-and-counted-with-its-class-and-without-its-body-in-mash-and-mashctl-views.md)
has the header of `mashctl endpoint inbox` count the messages it finds malformed. Reading a large mailbox in full was
slow, so 0.6.2 counts only the newest 1000, and the documents say "stored messages". The code counted the newest 1000
sequence numbers. Where messages had expired or been dropped, a mailbox holding fewer than 1000 messages could be
reported as capped and leave older malformed mail uncounted (issue #2087). What does the cap cover, and what does a
reader see when it applies?

## Decision Drivers

* The words in the documents and the notes ("the newest 1000") must be true.
* A large mailbox must not be slow.
* A reader must be able to tell a count of zero from a count that left older mail out.

## Considered Options

* Keep counting sequence numbers and reword the documents.
* Count the newest 1000 stored messages (chosen).

## Decision Outcome

Chosen: the count covers the newest 1000 stored messages. A missing sequence is a gap and does not count toward the
cap. A mailbox that stores 1000 messages or fewer is counted in full and is never reported as capped. With more, the
count walks back from the newest message until 1000 are counted, and `refused_capped` is true. The text header says so
even when the count is zero: `, 0 refused as malformed in the newest 1000`; with a count it stays `, N+ refused as malformed`.
Messages that are listed are still judged one by one wherever they lie, and are not added to the count outside the
newest 1000. Each message is read once.

### Consequences

* Good, because the count means what the documents say, with or without gaps.
* Good, because a zero that left older mail out is no longer shown as a clean zero.
* Good, because only stored messages are read: one STREAM.INFO lists the deleted sequences, and a long gap costs no requests.
* Bad, because if the server does not list every deleted sequence, the pass falls back to probing each sequence, which is correct but slow across a long gap.

### Confirmation

`internal/admin/inbox_inspect_cap_test.go` (gaps with fewer than 1000 stored, gaps with more) and
`cmd/mashctl/endpoint_inbox_test.go` (`TestMalformedPartCapped`).

## Pros and Cons of the Options

### Count sequence numbers, reword the documents

* Good, because it needs no code change.
* Bad, because a mailbox with gaps is reported as capped while holding under 1000 messages.

### Count stored messages

* Good, because the number is the one a person sees in the mailbox.
* Bad, because the walk is longer across large gaps.

## More Information

Issue #2087; [ADR 0174](0174-refused-mail-is-listed-and-counted-with-its-class-and-without-its-body-in-mash-and-mashctl-views.md).
