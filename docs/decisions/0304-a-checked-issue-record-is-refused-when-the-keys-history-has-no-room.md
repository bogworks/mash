---
status: accepted
date: 2026-12-26
decision-makers: mash lead
---

# A checked issue record is refused when the key's history has no room, also for a key with no revocation

Amends: ADR-0267, ADR-0296

## Context and Problem Statement

A key's issue history has to be provably complete: only then can mashctl show which credentials a revocation covers, and
without that no command cancels the key. In a bucket with no history marker one entry too many ends that proof for good.
[ADR 0267](0267-a-key-that-a-renewal-kept-is-not-revoked-for-create-and-reissue.md) refuses that entry for a key that has a
revocation, and leaves a key with none "as before". So `endpoint create` and `endpoint reissue`, run again with the same
key, could still write the entry that made the key impossible to cancel (#2723). When is an entry refused for want of room?

## Decision Drivers

* No command leaves a key that mashctl can never cancel.
* A refusal comes before anything is changed, and says what to do.
* Recording that a key was revoked must never fail for this reason.

## Considered Options

* A. The checked write of an issue record refuses it for every key.
* B. Only `create` and `reissue` ask, before they start.

## Decision Outcome

Chosen: A.

* **The rule.** A checked write (`RecordIssuedChecked`, `RecordIssuedGiven`) for a key that has a record already is refused
  when one more entry would leave the key's history not provably complete, whether or not the key has a revocation. The
  question is part of the write: when another command adds an entry in between, it is asked again.
* **Asked early too.** `create`, `reissue` and `renew` ask before their first change, so that the refusal changes nothing.
  The write asks again for the case that another command took the last room since.

It is not refused:

* for a key with no record yet: there is no history to lose;
* when the history is already damaged or incomplete: one more entry changes nothing for that key, and the checks of ADR 0267
  and of a revocation answer for it;
* when a key is marked revoked (`MarkRevoked`): the revocation has happened, and the mark is what later commands need;
* for the unchecked write (`RecordIssued`), with which `mashctl init` records the administrator's own credentials: init is also
  the command that gives an old bucket room.

This replaces "a key with no revocation is handled as before" in ADR 0267. The rest of that decision stands.

[ADR 0296](0296-a-replaced-creds-or-join-file-is-backed-up-and-said-as-a-note.md) does not back up a file beside
`PATH.pending`. One case is taken out. A run can be stopped before it records the key again: the marker says `restore`,
and the key has no issue record that holds. When the next run finds a join file for the same key at `PATH`, that file is
from before the stopped run. It is backed up and said like any other replaced file, then the new one is written.

### Consequences

* Good, because a run repeated with the same key can no longer make the key impossible to cancel.
* Good, because the migration script and every later caller of the checked write get the same protection.
* Bad, because a run that worked before is now refused at that point. `mashctl init` gives an old bucket room; in a bucket
  that already keeps the most entries, the endpoint needs a new key.
* Bad, because each checked write of a known key reads the key's history once more.

### Confirmation

`internal/admin/issued_marker_test.go` (the refusal, and two writers racing for the last room),
`cmd/mashctl/endpoint_rerun_test.go` (`create` and `reissue` refuse before anything is changed, and what the hint says
works) and `cmd/mashctl/endpoint_reissue_policy_test.go` (the same under a policy).
`TestEndpointReissueStoppedRestoreRecordsTheKey` in `cmd/mashctl/endpoint_rerun_test.go` covers the backup after a
stopped restore.

## Pros and Cons of the Options

### B. Only create and reissue ask

* Good, because the write stays as it is.
* Bad, because another command can take the last room between the question and the write.

## More Information

* Issues #2723 and #2812; pull request #3132.
