---
status: proposed
date: 2026-12-22
decision-makers: Randy Bias (mash maintainer)
---

# An issue record entry carries the key's newest issue time and who signed a renewed credential

Amends: ADR-0115, ADR-0218, ADR-0235

## Context and Problem Statement

`mashctl endpoint renew` ([ADR 0218](0218-a-same-key-re-sign-is-a-standing-mashctl-operation-delivered-to-the-endpoints-inbox.md))
gives an endpoint a new credential for the key it has. It writes an entry to the issue record each time, and cancels
the old credential only after the endpoint is seen using the new one, by key, issuer and issue time. The record lacks
two facts it needs:

* **Who signed the credential.** When the endpoint is not seen in time, the operator runs the command again. The second
  run does not hold the credential, and today's signing key may not be the one that signed it. The mail holds the
  credential, but anyone who may send mail to the endpoint can send another message with the same id, so the mail is
  not proof of who signed.
* **The newest issue time past 64 entries.**
  [ADR 0115](0115-a-revocation-needs-the-issue-record-to-show-a-keys-whole-history-and-the-bucket-says-so-in-its-stream-metadata.md)
  refuses to revoke a key whose history is at the bucket's cap of 64 entries, because an older entry with a later time
  may have been dropped. Every renewal adds an entry, so a key can be renewed about 63 times and then never again
  (issue #2120).

What does an entry hold so that both are known?

## Decision Drivers

* The old credential is cancelled only after proof by key, issuer and issue time, on a second run too.
* A revocation must cover every credential ever issued under the key.
* A standing operation must not stop working after a fixed number of runs.
* Entries written by an older `mashctl` must still be read, and not trusted for more than they show.

## Considered Options

* Two optional fields on each entry: `issuer` and `max_issued_at`
* Read the issuer from the mailed credential, and keep the 64-entry cap as a known limit
* Keep the issuer and the history in a second bucket

## Decision Outcome

Chosen option: "Two optional fields on each entry".

* **`issuer`.** The public key that signed the credential. `endpoint renew` writes it. Other writers leave it out,
  because nothing reads it from their entries. A second run takes the issuer from the entry and never from the mail. An
  entry that has no issuer is not waited for: the run signs a new credential.
* **`max_issued_at`.** The greatest `issued_at` (RFC 3339, UTC) of the key over that entry and every entry before it.
  Every write sets it, inside the same revision check as the write: the greater of the entry's own `issued_at` and the
  value of the entry it replaces. The first entry of a key carries its own time.
* **Older entries.** After an entry with no `max_issued_at`, the write reads the key's history. It starts the chain only
  when that history is complete as ADR 0115 defines it. Otherwise it leaves the field out, and the key keeps the old
  limit.
* **The read.** A key's newest issue time is the greatest over every retained `issued_at` and `max_issued_at`. When some
  retained entry has `max_issued_at`, the history is covered: a dropped entry cannot hold a later time. A covered
  history at the cap counts as complete, for the revocation check of ADR 0115, for the policy gate's inventory
  (ADR 0235), and for `endpoint renew`.
* **A bucket with no history marker.** The rule of ADR 0115 stays: 8 or more entries of a key are not shown complete,
  covered or not. `endpoint renew` refuses to write the eighth entry, because it could not then cancel the old
  credential, and hints `endpoint reissue`.

Both fields are written from the first release that has `endpoint renew`, and the checks above accept a covered history at
the cap.

### Consequences

* Good, because a second run proves the credential that was sent, whoever has mailed the endpoint since and whichever
  key signs today.
* Good, because a key can be renewed without limit in a bucket with a history marker, and a revocation still covers every
  credential.
* Bad, because in a bucket with no history marker a key stops at 7 entries, and the endpoint then needs a new key.
* Good, because nothing is migrated: older entries are read as before, and a key starts the chain on its next write.
* Bad, because a key whose record an older `mashctl` filled to its cap, or one short of it, stays limited. At 63
  entries one reissue gives the endpoint a new key, which does not have the limit; at 64 reissue refuses the key too.
* Bad, because a write after an older entry reads the key's history, one more request, until the chain has started.

### Confirmation

Tests in `internal/admin/issued_test.go` write past the cap and check the newest time, start the chain after older
entries, and leave it unstarted for an older key at the cap. Tests in `cmd/mashctl/endpoint_renew_test.go` run the
command twice: another signer's connection with the same key and time is not proof, a changed signing key does not stop
the first credential from being proved, and an entry with no issuer signs anew.

## Pros and Cons of the Options

### Two optional fields on each entry

* Good, because they live in the entry the bucket already keeps, under the revision check it already has.
* Bad, because the chain cannot start for a key whose earlier history is already lost.

### The issuer from the mail, and the cap as a known limit

* Good, because the record does not change.
* Bad, because a later message with the same id can hide the credential that was sent, so the old one is never cancelled.
* Bad, because the command stops after about 63 runs, and the way out changes the endpoint's key.

### A second bucket

* Good, because every entry could be kept.
* Bad, because it is another store to create, protect and keep in step with the first, for two values.

## More Information

* Issue #2160 (proof of a waiting credential ignored the issuer) and issue #2120 (the 64-entry limit).
* [ADR 0235](0235-a-key-whose-issue-history-cannot-be-shown-complete-is-not-judged-by-revocation-and-does-not-stop-other-senders-settling.md)
  treats a history at the cap as incomplete. That stays true for a history with no `max_issued_at`.
