---
status: proposed
date: 2026-12-02
decision-makers: Randy Bias (mash maintainer); contract "mash 0.6.0 security policy" r9.4, REQ-020 (ruled 2 Dec: "Can go after 0.6.2 and in 0.6.3.")
---

# A same-key re-sign is a standing mashctl operation, delivered to the endpoint's inbox

Supersedes: ADR-0067

## Context and Problem Statement

[ADR 0067](0067-a-reissue-that-narrows-an-endpoint-rotates-its-user-key-and-revokes-the-old-one.md) says that
re-signing a user JWT under the same key cannot cancel the old token. That is wrong for a sound seed. NATS refuses a
user JWT whose `iat` is at or before the key's revocation time. So revoking the key at one second before the new
credential's `iat` refuses the old credential and accepts the new one.

ADR 0209 (proposed in #2037) supersedes the statement for the one-time migration to scoped keys. REQ-020 asks for more:
a way, at any time, to hand an endpoint a new credential for the same key. Reasons to want it are a change of signing
key, a credential that must be replaced, or a template that changed. Today the only route is a join file, which also
carries a seed.

How does an operator hand an endpoint a new credential for its own key, with no policy file, and without leaving the
endpoint locked out?

## Decision Drivers

* The endpoint keeps its key pair, so its mail signatures verify unchanged.
* The credential carries no secret, so mail can carry it.
* It must work with no policy file and on any endpoint that reads its inbox.
* The old credential must be refused only after the new one is shown to work.
* A bad delivery must replace nothing.

## Considered Options

* A standing mashctl operation with delivery to the endpoint's inbox.
* Only the migration script of ADR 0209, with join files for later re-issues.
* Credentials with a bounded expiry, renewed by an issuer.

## Decision Outcome

Chosen option: "A standing mashctl operation with delivery to the endpoint's inbox".

* **The operation.** A same-key re-sign is a standing mashctl operation. Its working name is `mashctl endpoint resign`;
  the name is the maintainer's to give, and the pull requests use the working name until then. It re-signs under
  whatever key signs the endpoint today, needs no policy file, records the credential in the issue record, and mails it
  to the endpoint's own inbox with its own message kind and version.
* **No secret travels.** The mail holds a user JWT and nothing else. A new key pair is a seed, which is a secret, so it
  stays a join file: no creds over mash.
* **Who takes it.** `mash serve` holds a permanent handler. An endpoint that never runs `mash serve` takes the
  credential on its next `mash` command that reads its inbox. Both run the same receiver checks, in `internal/credswap`,
  before they swap.
* **The mail is not signed by an endpoint.** mashctl holds no endpoint key, so the delivery carries no sender
  identity, and a reader of the inbox would label it absent. This is the one kind of mash mail that is not signed by
  its sender. The receiver does not use the label: the JWT inside is signed by the account or the key that signed
  the current credential, a stronger proof than an endpoint's signature, and the receiver checks are the gate, so a
  forged, replayed or rolled-back delivery replaces nothing. The handler takes a delivery before the endpoint's
  refusal of unverified mail. This is not a departure from the standing rule that all mash mail is signed (ADR
  0017, mash order 22): the credential is the signed payload, a delivery is never shown to the session as mail (only
  mash's own one-line report of it), and nothing else rides on the header.
* **Receiver checks.** The delivery is a JWT alone, with no seed. Its signature is valid. It is for the same account as
  the current credential. It is signed by the account's own key, or by the key that signed the current credential, with
  the same account. The endpoint cannot see the account's other signing keys, so it trusts only what it already holds.
  It is not a bearer token, and it is no larger than mash allows a user JWT to be. It is valid now: not expired, not
  before its start, and not issued more than a few minutes in the future (the JWT is signed on the operator's host,
  whose clock may run slightly ahead). Its name is the endpoint's address. Its key is the key of the seed in the
  endpoint's creds file, read from the seed and not from the current JWT. It was issued strictly later than the current
  credential. A failed check replaces nothing and is reported, with the check that failed. A delivery is shown to the
  session only as mash's own one-line entry, from `mash`, in the inbox and read views of the command line and the MCP
  tools: taken, refused with the check's name, or not taken yet, and when the JWT was issued. Its text is mash's, never
  the sender's, and the JWT is never shown.
* **The swap.** The endpoint writes a new creds file with the delivered JWT and the same seed, to a temporary file in
  the same directory with mode 0600, syncs it, and renames it over the old one. The swap and mashctl's reissue and
  resign take an exclusive lock on a file beside it (`<creds>.lock`); `mash join` does not. A creds path that is a
  symlink is resolved, the file it points to is replaced, and the lock beside that file is taken too, so every name of
  one file shares a lock. The lock is held from the read to the rename, so two deliveries cannot cross: the one that
  waits reads the newer credential and is refused as not newer. The swap also reads the file again before the rename and
  judges what is there. That re-read is a best-effort check that narrows, but cannot close, the window for a writer that
  takes no lock, such as `mash join`, and such a writer can still be overwritten. A lock held too long replaces nothing.
* **Order.** The old credential is revoked, at the new `iat` minus one second, on every server, only after the new one
  is proved. Proved means the endpoint is seen connected with it, by key, issuer and `iat`. Until then the old
  credential still works, so an endpoint that has not yet taken the mail is not locked out. The rule holds for every
  same-key re-sign delivered in band: this operation and the migration of ADR 0209. A reissue that rotates the key
  (ADR 0067) keeps revoking the old key at once, since waiting there would keep a narrowed endpoint's wider credential
  valid.
* **Offline endpoints.** The inbox keeps the mail for the inbox's age (30 days by default). An endpoint that is offline
  takes the credential at its next connect.

### Consequences

* Good, because any endpoint can be given a new credential at any time, with its key and mail signatures unchanged.
* Good, because the old credential is refused only after the new one is seen working.
* Good, because the mail carries no secret.
* Bad, because the revocation entry for the key stays in the account for good.
* Bad, because an endpoint that is offline for longer than the inbox keeps mail misses the delivery. Its old
  credential still works, since nothing was revoked, and the operation is run again.
* Bad, because an endpoint refuses a credential signed by a signing key other than the account's own key or the key
  that signed its current credential. After the account changes its signing key, the operation is not proved for
  such an endpoint, its old credential still works, and a reissue gives it a new credential.
* Neutral, because a reissue that narrows an endpoint still rotates its key and revokes the old one at once, as ADR
  0067 says. This decision does not change that path.

### Confirmation

Tests in `internal/credswap` cover each receiver check refusing and replacing nothing: a bad signature, another
account, another name, another key, an `iat` equal to or before the current one, an `iat` an hour in the future (while one a minute ahead passes), a delivery that is not a JWT, and a
delivery that holds a seed. They also cover a good swap that reads back with the new JWT and the same seed, a file
that changed between the read and the rename, and two deliveries swapped at once. The verb, the handler and the order of revocation are tested in the pull
requests that add them.

## Pros and Cons of the Options

### A standing operation with delivery to the inbox

* Good, because the credential reaches the endpoint with no seed and no new channel.
* Good, because it needs no policy file.
* Bad, because it adds a verb and a message kind to keep.

### Only the migration script, with join files

* Good, because it adds nothing to the binaries.
* Bad, because every later re-issue moves a seed, or rotates the key and breaks its mail signatures.

### Bounded expiry and renewal

* Good, because nothing is revoked.
* Bad, because every endpoint needs a renewal path, and an old credential stays valid until it expires.

## More Information

* supersedes: [0067](0067-a-reissue-that-narrows-an-endpoint-rotates-its-user-key-and-revokes-the-old-one.md) (its
  statement that re-signing under the same key cannot cancel the old token).
* ADR 0209 (the one-time migration, proposed in #2037), which makes the same statement of 0067 wrong for the migration.
* Contract mash 0.6.0 security policy r9.4, REQ-020 and REQ-018 (the receiver checks).
