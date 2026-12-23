---
status: accepted
date: 2026-12-23
decision-makers: mash lead
---

# A key that a renewal kept is not revoked for create and reissue

Amends: ADR-0067, ADR-0209

## Context and Problem Statement

[ADR 0067](0067-a-reissue-that-narrows-an-endpoint-rotates-its-user-key-and-revokes-the-old-one.md) says that a key found
in the account's revocation list, at any time, is rotated, and that a reissue never re-signs a revoked key. Since then two
operations keep an endpoint's key and revoke it at one second before the new credential: the migration of
[ADR 0209](0209-a-same-key-resign-cancels-the-old-credential-and-the-migration-is-a-script.md) and `mashctl endpoint renew`
([ADR 0218](0218-a-same-key-re-sign-is-a-standing-mashctl-operation-delivered-to-the-endpoints-inbox.md)). The entry they
leave cancels the old credential only.

`endpoint create` and `endpoint reissue` followed ADR 0067, so they called the working key of a renewed endpoint revoked: a
stopped run could not be finished, and a key given with `--public-key` was refused with a wrong reason (#2645). ADR 0209
accepted a rotation there as "safe but not free". When does a revocation entry mean that the key itself is revoked?

## Decision Drivers

* A credential that was cancelled never becomes valid, and a key that was revoked is never signed again.
* The key of a renewed endpoint is usable, and a stopped run can be finished.
* When mashctl cannot tell, it refuses and changes nothing.

## Considered Options

* A. The key is live when a renewal's issue record is later than every revocation of it.
* B. The key is live when any issue record is later than every revocation of it.
* C. Keep ADR 0067's rule: any entry means revoked.

## Decision Outcome

Chosen: A.

* **The rule.** A key with a revocation is live for an address when the directory names it for that address, its issue record
  is for that address and is not marked revoked, and the newest record written by a renewal is later than every revocation
  of the key. Otherwise ADR 0067 holds: the key is not signed.
* **What counts as a renewal's record.** One that `endpoint renew` (tag `renew`) or the migration script (tag `resigned`)
  wrote. Both record the credential's exact issue time, and both revoke the key at one second before it. A record without
  one of these tags never counts: mashctl 0.6.5 and earlier recorded the time of the write, which can be later than the
  credential, so such a record can look newer than a revocation that cancelled its credential.
* **Refused when it cannot tell.** The key has no issue record, or its record is damaged or incomplete, or is full and no
  longer holds a renewal's entry.
* **Refused when there is no room.** One more record would leave the key's history not provably complete. After that no
  command could show which credentials a revocation covers, so none could revoke the key. The hint is `mashctl init --help`
  where `mashctl init` gives the bucket room.
* **The new credential is later than the revocation.** The renewal's record shows that an earlier credential is good, not the
  one being signed. When this machine's clock is behind the latest revocation, `create` and `reissue` refuse before they
  write the issue record, and keep the staged key.
* **A stopped run is finished only when its output is good.** An output file from the first run whose credential a renewal
  has cancelled since is replaced. A creds file is replaced under the lock that `reissue`, `renew` and the credential swap
  take.

What stays: a key with no revocation is handled as before, and `endpoint reissue` with no `--public-key` still gives the
endpoint a new key and revokes the old one.

### Consequences

* Good, because a stopped `create` or `reissue` can be finished after a renewal, with the key it staged.
* Good, because the refusals no longer say that a working key was revoked.
* Bad, because the answer now depends on the issue record, so a lost or damaged record means a refusal.
* Bad, because a key renewed by a version that did not tag its records is refused, though it may be good.

### Confirmation

`cmd/mashctl/endpoint_livekey_test.go` (the rule, untagged records, damaged and full histories) and
`cmd/mashctl/endpoint_cutoff_test.go` (the clock, the rerun after a renewal, the lock), and `internal/enroll/clock_test.go`
(refused before the issue record is written).

## Pros and Cons of the Options

### B. Any issue record

* Good, because it needs no tags.
* Bad, because a late record of an earlier version makes a cancelled credential's key look live.

### C. Any entry means revoked

* Good, because it needs only the revocation list.
* Bad, because every renewed endpoint keeps such an entry for good, so its key could never be used by these commands again.

## More Information

* Issues #2645 and #2698; pull request #2696.
* Known limits: #2687 (the first look at the revocation list is the quick read), #2723 (the history of a key with no
  revocation).
