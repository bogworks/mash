---
status: proposed
date: 2026-12-04
decision-makers: Randy Bias (mash maintainer)
---

# Each issue record entry carries the key's newest issue time

Amends: ADR-0115, ADR-0218, ADR-0235

## Context and Problem Statement

[ADR 0115](0115-a-revocation-needs-the-issue-record-to-show-a-keys-whole-history-and-the-bucket-says-so-in-its-stream-metadata.md)
makes a revocation take the greatest issue time over every retained revision of a key, and refuses a key whose history
is at the bucket's cap of 64 revisions: the oldest may have been dropped, and with them a later-dated one.
[ADR 0218](0218-a-same-key-re-sign-is-a-standing-mashctl-operation-delivered-to-the-endpoints-inbox.md) makes
`mashctl endpoint resign` a standing operation that writes a revision under the same key each time, so after about 63
re-signs of one key it refuses for good, and only a reissue (a new key) gets past it (issue #2120). JetStream does not
keep more than 64 revisions of a key. How can the record keep a key's newest issue time past the cap?

## Decision Drivers

* A revocation must still cover every credential ever issued under the key.
* A standing operation must not stop working after a fixed number of runs.
* Records an older `mashctl` wrote must still be read, and must not be trusted for more than they show.

## Considered Options

* Every entry carries `max_issued_at`, the greatest issue time of the key so far
* Keep the cap as a known limit; a reissue gets past it
* Keep the history of each key somewhere other than the bucket's revisions

## Decision Outcome

Chosen option: "Every entry carries `max_issued_at`".

* **The field.** An optional `max_issued_at` (RFC 3339, UTC) on an issue record entry: the greatest `issued_at` of the
  key over that entry and every entry written before it.
* **The write.** Every write of an entry (an issue, a re-sign, a revocation mark) sets it, inside the same revision
  check as the write: the greater of the entry's own `issued_at` and the value carried by the entry it replaces. The
  first entry of a key carries its own time.
* **Older entries.** After an entry with no `max_issued_at` (an older `mashctl`), the write reads the key's history and
  starts the chain from it only when that history is complete as ADR 0115 defines it, or already covered; otherwise it
  writes no `max_issued_at`, and the key keeps the old limit.
* **The read.** A key's newest issue time is the greatest over every retained revision's `issued_at` and
  `max_issued_at`. A history in which some retained revision carries `max_issued_at` is covered: each value covers every
  entry before it, so a dropped revision cannot hold a later time. A covered history at the cap is not refused: not by
  the revocation check of ADR 0115, not by the policy gate's inventory, and not by `endpoint resign`'s full-record
  refusal under ADR 0218.

### Consequences

* Good, because `endpoint resign` can run on one key without limit.
* Good, because a revocation still covers every credential: the carried time is never lower than any issue time.
* Good, because nothing is migrated: older entries are read as before, and a key upgrades on its next write.
* Bad, because a key whose record an older `mashctl` already filled to 64 entries stays limited; a reissue once gives
  the endpoint a new key that carries the field.
* Bad, because a write after an older entry reads the key's history, one more request, until the chain has started.

### Confirmation

`internal/admin/issued_test.go`: `TestRecordIssuedCarriesTheMaxPastTheCap` writes 70 entries, the second dated far
ahead, and the history is at the cap, covered, with that time as its newest; `TestRecordIssuedStartsTheMaxChain` covers
a first entry, older entries then a write, a revocation mark, and an older key at the cap that stays uncovered.
`cmd/mashctl`: `TestEndpointResignCoveredHistoryPastTheCap` re-signs past the cap; `TestEndpointResignRefusals`
("capped") still refuses a full history of older entries; `TestEndpointDeleteCoveredHistoryAtTheCap` and
`TestEndpointDeleteRefusesAtTheHistoryCap` cover delete both ways.

## Pros and Cons of the Options

### Every entry carries `max_issued_at`

* Good, because it lives in the entry the bucket already keeps, under the revision check it already has.
* Bad, because the chain cannot start for a key whose earlier history is already lost.

### Keep the cap as a known limit

* Good, because nothing changes.
* Bad, because a standing operation stops after about 63 runs, and the way out changes the endpoint's key.

### Keep the history elsewhere

* Good, because every revision would be kept.
* Bad, because it is a second store to create, harden and keep in step with the first, for one number.

## More Information

Issue #2120 records the limit. The planner ruled it is built with the verb, in the release that lands it.

Amends [ADR 0235](0235-a-key-whose-issue-history-cannot-be-shown-complete-is-not-judged-by-revocation-and-does-not-stop-other-senders-settling.md) on one point: ADR 0235 treats a capped history as incomplete, so no revocation judges
the key. Here a capped history that is covered, because a retained entry carries the key's newest issue time,
counts as complete (`AllHistory` in `internal/policyapply/issue_admin.go`). A capped history with no such entry stays
incomplete, as ADR 0235 says.
