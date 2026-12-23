---
status: accepted
date: 2026-12-10
decision-makers: Randy Bias (mash maintainer), calls recorded in mash mail #455 and #458
---

# Create under a policy keeps the policy file in the ledger and rewrites the record in force at the same generation

## Context and Problem Statement

REQ-010 of the 0.6.0 security policy contract makes `mashctl endpoint create` under a policy write the endpoint's scoped key and
template to the account in one operator-signed push, proved on every server, and only then sign the endpoint's credential. Two things
the ledger did not do made that impossible. It kept the compiled list set of the generation in force but not the policy file, and a
new endpoint can open a group or be named by an exception, which only the file can lower. And the record in force listed the account
JWT that every server must apply, so a create that adds a key makes every later comparison fail unless that record is updated.

## Decision Drivers

* Create must lower the file again with the new endpoint, and change no other endpoint's template (REQ-010).
* The ledger record in force must keep matching what every server applies (REQ-014).
* A create killed between the proof and the record update must finish on a rerun, with no second key.
* No new pending state, and nothing new in what `policy show` and `policy apply` report.
* Policy code stays behind the `policy` tag and is not linked into released binaries (ADR 0231).

## Considered Options

* Keep the policy file in the ledger value, and rewrite the record in force at the same generation after the proof (chosen).
* Read the policy file from its source at create time.
* Add a pending slot for a create in progress.

## Decision Outcome

Chosen option: the first.

* The in-force status value gains `in_force_received`, the exact bytes of the policy file the generation in force was applied from,
  written at commit by apply and by finish. An apply whose compiled content is already in force (a rule for a group with no
  endpoint, say) replaces the file, and the record's digest of it, at the same generation when its bytes differ. A value
  without it is refused by create with "apply the policy file again". It is a hard cut: there is no migration.
* `ReplaceInForce(gen, record, detail)` replaces the record, the account JWT, the list set and the file at the same generation, under
  the ledger lock, only while that generation is in force and none is pending. Create calls it after the proof.
* `endpoint delete` holds the ledger lock, taken before the name's lock and the key directory lock, until the directory
  record is gone, so that an apply cannot restore the endpoint it is deleting.
* No new pending slot. A rerun finds its scoped key in the account the servers agree on, reads that record's JWT, updates the ledger
  and signs the credential. The scoped key is never made twice.
* Before anything is pushed, on a rerun too, create compares the account record the servers hold with the committed one.
  It refuses, and changes nothing, when the scoped key of an endpoint in force is missing or has other settings, or when
  the revocation of a user key in the issue record is gone or dated earlier (for one made since the commit, only its
  presence is checked). Other tenants' keys and revocations, and the account's other settings, are not compared and are
  carried as the servers hold them. A lost key is not pushed back, since mash cannot tell it from one removed on purpose.
  Restoring the key file is the only repair, because a deleted address cannot be used again; there is no repair command.
* The credential is signed with the endpoint's scoped key, and an issue record is stamped with a generation only when it was signed
  that way (issue #2524). Reissue under a policy is refused until its own change.
* Under the policy switch, an unset `MASH_POLICY_BUCKET` refuses a create: no default bucket name is invented.

### Consequences

* Good, because the file in force is the one thing create lowers, so it cannot disagree with what apply compiled.
* Good, because a killed create finishes on a rerun and the ledger matches the servers afterwards.
* Bad, because the status value grows by about 4/3 of the file's size and can reach the ledger's value limit sooner; the commit size
  check counts the file, and apply and create refuse before they write.
* Bad, because a rerun after a push that reached only some servers stops with "the servers disagree on the applied account record;
  run the command again when the servers agree" until the lagging server catches up. This is a known limit.
* Neutral, because the documented limit of 400 endpoints per NATS account is not enforced here. Create keeps working past 400 until the
  account record reaches its fixed 1,024 KiB cap; within 10% of the cap it warns how many more endpoints fit, and at the cap it pushes
  nothing and exits 1 with "the account ... is full; nothing was changed". More endpoints than that need another account.
* Bad, because a create takes longer the more endpoints the account holds: each create rewrites and pushes the whole account record.
  Measured on a test deployment (one server, AT-003): 6.5 s per create at 13 endpoints, 6.7 s at 103, 8.1 s at 293 and 10.3 s at 453,
  with the account record at 141 KB (103 keys) at 103 endpoints and 616 KB (453 keys) at the end. This is a known limit; no
  mechanism is added for it.

### Confirmation

Tests in `internal/policyapply` (the file kept at commit, `ReplaceInForce` refusals), `internal/listset` (`EndpointJoin`),
`internal/policyserve` (one key added, everything else unchanged), `internal/policy/engine` (a rerun stores the JWT the servers agree
on) and `cmd/mashctl` (`TestCreateUnderPolicySignsWithScopedKey`). The release gate's unlinked-packages check confirms that no
released binary links the policy code.

## Pros and Cons of the Options

### Read the file from its source

* Good, because the ledger stays small.
* Bad, because the file may have changed since it was applied, so create would lower something other than what is in force.

### Add a pending slot

* Good, because a rerun after a partial push could proceed at once.
* Bad, because it is new state that `policy show` and `policy apply` would have to report, which was not asked for.

## More Information

`contracts/0.6.0-security-policy.md`, REQ-010, REQ-011, REQ-014 and AT-003.
