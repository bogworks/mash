---
status: accepted
date: 2026-12-26
decision-makers: mash lead
---

# A restore marker names the join file it found

Amends: ADR-0304

## Context and Problem Statement

A restore is `endpoint reissue --public-key` for the key the directory already names, when that key's issue record is gone
or malformed. It signs the key again and records it. When a run is stopped, the next run finds a join file for the key at
`--out` and a marker that says `restore`. It has to tell whether the stopped run wrote that file or it was there before.
[ADR 0304](0304-a-checked-issue-record-is-refused-when-the-keys-history-has-no-room.md) asked whether the key has an issue
record that holds. That answers wrongly in two cases (#3158):

* a run stopped after it wrote the record and before it replaced the file: the older file is taken for the run's output,
  and the command reports success;
* an older malformed entry stays in the history: a run stopped after it wrote the file signs again and backs up the good
  file.

## Decision Drivers

* A rerun never takes an older file for the output of the stopped run.
* A rerun of a run that wrote its file records and backs up nothing more.
* The answer holds wherever the run was stopped.

## Considered Options

* A. The marker names the file that was at `--out` when it was written.
* B. The marker is written again after the issue record, with the new credential's id.

## Decision Outcome

Chosen: A.

* The third line of a restore marker is `restore <x>`: `x` is the SHA-256 of the file's bytes in lower-case hex, or `none`
  when there was no file. The marker is written once, before anything changes, as before. A run that cannot read the file
  changes nothing.
* On a rerun, a join file for the key whose SHA-256 is `x` is the older file: it is backed up, and a new one is signed and
  written. Any other join file for the key is the output of the stopped run and is kept, as for a rotation.
* A bare `restore` line, as 0.6.6 wrote it, does not say which file was there. A join file for the key counts as the older
  one.

This replaces what ADR 0304 says about how a rerun knows that the file is from before the stopped run.

### Consequences

* Good, because the answer no longer depends on the issue record or on where the run was stopped.
* Bad, because after a stopped 0.6.6 run that had written its file, the rerun makes one more backup and signs again.
* Bad, because a mashctl older than this decision does not take the new third line as a marker. It refuses, so a stopped
  run is finished with the version that started it or a later one.

### Confirmation

`TestEndpointReissueStoppedRestoreRecordsTheKey`, `TestEndpointReissueRestoreUnreadableFile` and
`TestEndpointMarkerForms` in `cmd/mashctl/endpoint_rerun_test.go`.

## Pros and Cons of the Options

### B. The marker is written again after the record

* Good, because it names the output itself.
* Bad, because a stop between the two writes leaves the same question open.

## More Information

* Issue #3158. ADR 0304 came with pull request #3132.
