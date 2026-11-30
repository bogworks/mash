---
status: accepted
date: 2026-11-30
decision-makers: Randy Bias (mash maintainer); contract "mash 0.6.0 security policy" r8, REQ-018, OP-27
---

# A same-key re-sign cancels the old credential, and the migration is a script

## Context and Problem Statement

ADR 0067 says re-signing a user JWT under the same key cannot cancel the old token, because NATS revokes a user by
public key and time and a revocation of the key would also refuse the new token. That is the reason a reissue that
narrows an endpoint rotates its user key.

The 0.6.0 policy gives every endpoint its own scoped signing key and a template on the servers (ADR 0208). An endpoint
made before it holds a 0.5.x credential signed by the account key with its permissions inside, which no template
binds, so it keeps 0.5.x reach until the credential is replaced and revoked. Rotating every endpoint's user key would
hand every host a new key pair and break the mail signatures that verify against the old key (contract r8, REQ-018).
Can the old credential be cancelled while the endpoint keeps its key, and how is the migration run?

## Decision Drivers

* The endpoint keeps its key pair, so its mail signatures verify unchanged and no seed travels.
* The old credential must be refused and the new one accepted, on every server.
* An endpoint must never be left unable to connect without the operator having said so.
* Hard cut: a migration is a script, never a mashctl verb or flag (ADR 0208, no old-state tolerance in the binary).

## Considered Options

* Revoke the key at one second before the new credential's issue time (chosen).
* Rotate every endpoint's user key and revoke the old one (ADR 0067).
* Give user JWTs a bounded expiry and renew them.
* A `mashctl migrate` verb or flag.

## Decision Outcome

Chosen option: "Revoke the key one second before the new credential's issue time; the migration is a script".

* **ADR 0067's statement is superseded.** Re-signing under the same key can cancel the old credential. NATS refuses a
  user JWT whose `iat` is at or before the key's revocation time. A new credential for the same key, signed under the
  endpoint's own scoped key and issued strictly later than the old credential, is accepted when the key is revoked at
  `iat - 1`; the old credential, issued before that, is refused. The rest of ADR 0067 stands: a reissue that narrows
  an endpoint outside the migration still rotates its key.
* **Revocation takes a time per key.** `apply.RevokeParams.At` gives each key its own time. A single "now" stamp would
  either leave the old credential valid or revoke the new one.
* **The new credential is issued strictly later** than the latest issue time the issue record holds for the key
  (`IssuedHistoryByKey`, refused when the history is at its cap) and than any revocation of that key already in the
  account. The script waits for the clock to pass that floor and checks the decoded `iat` afterwards. It records the
  credential in the issue record (same key and address, a revision marked with the tag `resigned`) before it is written
  anywhere.
* **The migration is `scripts/policymigrate`,** run once per account by the administrator where mashctl and the operator
  key are, in four steps that can each be run again: `keys` (one scoped key per endpoint, each template exactly the
  0.5.x `admin.Permissions`, so no reach changes, in one operator-signed push proved on every server, after the size
  check counts the step-4 revocations), `credentials`, `deliver` and `receive` (either delivery route, OP-26), and
  `revoke`. `status` shows each endpoint's step. It adds no mashctl verb or flag.
* **Receiver checks** (binding before switch-on): a delivered credential replaces the creds file only if its
  signature is valid, it is for the account, its name is the endpoint's address, its key is the key of the seed in the
  local file, and its issue time is later than the current credential's. Any failed check replaces nothing and says
  which.
* **Revoke only what is proved.** An endpoint is proved when a server shows it connected with a key, issuer (its
  scoped key) and issue time that match the new credential. An endpoint not proved is named as a cutoff and is revoked
  only when the operator names it with `-revoke-unproved`; one revoked before its new credential arrived cannot connect
  until it does. The script does not call `MarkRevoked`: the issue record's `revoked_at` would stop the new credential
  being recorded, and the key is not revoked for the new credential.

### Consequences

* Good, because every endpoint keeps its key pair and its mail signatures, and no seed is moved.
* Good, because the old credential is refused on every server and the new one is accepted, proved by the revocation
  read back from every server.
* Good, because nothing about the migration is in the shipped binary's verbs or flags.
* Bad, because the revocation entries stay in the account for good, one per endpoint (about 2,249 bytes per endpoint
  with the template, which the size check counts at step 1).
* Bad, because a later reissue of a migrated key finds it in the revocation list and rotates it (ADR 0067), which is
  safe but not free.
* Bad, because the new credential's issue time depends on the clock: an issue record or revocation dated ahead of the
  clock is refused, not waited out.

### Confirmation

Tests in `scripts/policymigrate` with fakes for the account, the issue record, the key store and the servers: the size
refusal before any push with the step-4 revocations counted; the template equal to `admin.Permissions`; a credential
issued later than the old one and than a revocation of its key; a re-run that issues and writes nothing; delivery file
modes and the overwrite warning; each receiver check refusing and replacing nothing; only proved keys revoked at
`iat - 1`, unproved ones listed and revoked only when named; the status of each step. `apply.RevokeUsers` with `At` is
tested in `internal/apply`.

## Pros and Cons of the Options

### Revoke at one second before the new credential's issue time

* Good, because the key pair stays and the old credential dies.
* Bad, because the new credential's issue time must be provably later than every old one.

### Rotate every endpoint's user key

* Good, because ADR 0067 already does it.
* Bad, because every host gets a new key pair and every mail signature against the old key stops verifying.

### Bounded expiry and renewal

* Good, because nothing is revoked.
* Bad, because every endpoint needs a renewal path, and an old credential stays valid until it expires.

### A mashctl verb or flag

* Good, because it is one command.
* Bad, because a one-time migration would stay in the shipped binary for good.

## More Information

* supersedes: [0067](0067-a-reissue-that-narrows-an-endpoint-rotates-its-user-key-and-revokes-the-old-one.md) (its
  statement that re-signing under the same key cannot cancel the old token).
* ADR 0208 (one scoped key and one template per endpoint).
* Contract mash 0.6.0 security policy r8, REQ-018 and REQ-019, OP-26 (how credentials reach endpoints), OP-27.
