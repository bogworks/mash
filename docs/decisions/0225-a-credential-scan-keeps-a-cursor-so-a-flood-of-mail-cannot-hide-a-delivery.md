---
status: proposed
date: 2026-12-04
decision-makers: Randy Bias (mash maintainer)
---

# A credential scan keeps a cursor so a flood of mail cannot hide a delivery

Amends: ADR-0218

## Context and Problem Statement

An endpoint that never runs `mash serve` takes a same-key re-sign ([ADR 0218](0218-a-same-key-re-sign-is-a-standing-mashctl-operation-delivered-to-the-endpoints-inbox.md))
when `mash inbox` or `mash read` scans its retained mail for a delivery. The scan starts at the first retained sequence on
every run and has a budget of half the command's deadline. When the inbox keeps more ordinary mail ahead of a delivery
than the scan can read in that time, each run stops at the same place and never reaches it. `mashctl endpoint resign`
then reports not proved and cancels nothing, so nothing is lost, but the delivery stays untaken (issue #2135).

The coordinating reviewer ruled earlier (#2121 H1) that no cursor is built, and #2135 recorded the limit. The limit is still there: a
mailbox that holds a flood can keep an endpoint without `mash serve` from ever taking its credential. How does the
scan reach a delivery beneath any amount of retained mail?

## Decision Drivers

* A delivery must be reached however much ordinary mail precedes it.
* The checks and the swap of ADR 0218 do not change, and a refused delivery is still reported by every command.
* A scan that has not finished must lose nothing: the next run resumes there.
* The endpoint may not create a consumer, and a command keeps no process between runs.

## Considered Options

* A cursor in a state file, one line per endpoint
* Leave the scan as it is and accept the limit
* A longer scan budget

## Decision Outcome

Chosen option: "A cursor in a state file".

* **The file.** `credscan`, in the endpoint's spool directory, written like the other state files there (a temporary
  file renamed over it, mode 0600). It is one line: the inbox stream's identity (its name and creation time, as the
  count of refused mail uses), a space, and the last sequence scanned in full.
* **Where a run starts.** After the cursor's sequence. A missing or damaged file, or a cursor of another stream identity
  (the stream was recreated), starts at the first retained sequence, as today. With no state directory there is no
  cursor and the scan is as before.
* **How it advances.** Over a message that was handled or is not a delivery: not a delivery, already taken, not newer,
  or taken now. It stops before the first delivery that is refused and reported, so the next command reports it again,
  and at a read error. The scan still reads on past a refused delivery, so a newer delivery after it is taken, but the
  cursor stays before it. It never passes the last sequence the stream had when the run began, and it moves a batch at a
  time, to the end of a batch or to the last sequence handled before the first message it must stop at.
* **When it is written.** Once, at the end of a run, also when the scan runs out of its budget
  (`ErrCredentialScanIncomplete`): that is how the next run resumes there. The write is best effort. A failure is
  ignored and never fails the command; the next run scans again from where the file says, or from the start.
* **Unchanged.** The checks, the swap, the warning on an incomplete scan, and the rule that a delivery taken by
  `mash serve` first is found already held.

### Consequences

* Good, because each message is scanned once, so a flood is passed in as many runs as its size needs and a delivery
  beneath it is taken.
* Good, because a run that runs out of time still makes progress.
* Neutral, because a refused delivery is still reported again by every command, as ADR 0218 says.
* Bad, because there is one more state file in the spool directory to keep.
* Bad, because it reverses the ruling in #2121 H1 that no cursor is built.

### Confirmation

Tests in `cmd/mash` run the scan with a budget of one batch over a flood of ordinary mail followed by a delivery: the
cursor advances on each incomplete run and a later run takes the delivery. They also cover a cursor of another stream
identity and a damaged cursor (both start at the first sequence), a refused delivery that the next run reports again
with the mail before it not read again, and no cursor file without a state directory.

## Pros and Cons of the Options

### A cursor in a state file

* Good, because it removes the limit with no new server object.
* Bad, because it adds a state file.

### Leave the scan as it is

* Good, because there is nothing to build.
* Bad, because a flood of retained mail can keep a delivery untaken until `mash serve` runs.

### A longer scan budget

* Good, because it is a one-line change.
* Bad, because it only moves the limit, and it delays every `mash inbox` and `mash read` that finds a flood.

## More Information

* Issue #2135 records the limit; ADR 0218 describes the credential delivery this scan serves.
