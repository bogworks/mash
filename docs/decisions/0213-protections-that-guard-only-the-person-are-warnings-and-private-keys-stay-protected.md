---
status: accepted
date: 2026-12-01
decision-makers: Randy Bias (mash maintainer; decision 330, "as recommended")
---

# Protections that guard only the person are warnings, and private keys stay protected

## Context and Problem Statement

A review of where mash and mashctl refuse a person (the "mash protections" table) found checks that stop the command
for a reason that harms only the person who ran it: a `config.json` that every user can write, a key or creds folder
that is a symlink, a parent folder that others can write or that another user owns, a key folder owned by another
user. Each stops a command whose caller can fix the setup, or knows why it is that way. Randy's ruling (decision 330,
1 December 2026, "as recommended"): "We aren't building a security system..." and "I don't want to ignore security
issues, particularly serious ones. I just don't want the default to be: fix every possible security finding." The
question is which checks keep refusing and which become a warning that goes ahead.

## Decision Drivers

* A check that protects only the person from their own setup should tell them and let them carry on.
* A check that protects the shared server or other users, or a secret, keeps refusing.
* Standing order 19: anything running as your own OS user can do what you can, so a link that only the same user can
  make adds no risk the user did not already carry.
* A private key is never overwritten.

## Considered Options

* Keep every refusal.
* Turn every refusal into a warning.
* Warn for the checks that guard only the person; keep the refusals that guard a secret, the server or other users.

## Decision Outcome

Chosen: warn for the checks that guard only the person, and keep the rest. A warning is `warning: <text>` on standard
error, once per distinct text per process, says how to fix it, and the operation goes ahead.

Become warnings (this change, rows R2, R5, R6, R7):

* `config.json` writable by every user.
* A symlink on the key folder, the creds parent folder, a seed file or the lock file. The link is followed; the 0600
  check on a seed file runs on the file the link points to, and a seed or lock file must still be a regular file.
* A key folder, or a creds parent folder, owned by another user.
* A creds parent folder writable by every user, or by its group without the sticky bit.

Later pull requests make the same change for two more rows: overwrite of a file that is not a key (R21) and the
once-per-shell target notice (W9).

Kept as refusals: 0600 on secret files (seeds, creds), 0700 on the key and creds folders, admin credentials over a
plain connection, a seed or lock file owned by another user, and everything that protects the shared server or other
users. Private keys (seeds, CA and server keys) are never overwritten.

It supersedes nothing. It narrows the folder checks of [ADR 0052](0052-mashctl-mints-nats-users-and-holds-the-account-signing-key.md)
only: its rule that a seed is a 0600 file stays.

### Confirmation

Unit tests in `internal/ctlkeys` and `internal/config` cover each warning (and that it prints once), and that a
seed file at 0644 and a key folder at 0755 are still refused, including a seed behind a link. `cmd/mashctl` tests cover
a creds folder others can write.

### Consequences

* Good, because a person with an unusual but deliberate setup (a linked key folder, a shared config map) is no longer
  stopped.
* Good, because every warning names the fix.
* Bad, because a link someone else planted is now followed; the warning says so, and only the same user (or root) can
  make one in a folder the user alone can write.
* Neutral, because a warning prints once per process, so a long-running command shows it once.

## Pros and Cons of the Options

### Keep every refusal

* Good, because nothing changes.
* Bad, because the default becomes fixing every finding, which Randy ruled against.

### Warn for everything

* Good, because nothing stops a person.
* Bad, because a loose secret file or an open key folder would no longer stop anyone, and those protect the account.

### Warn for what guards only the person

* Good, because secrets and other people stay protected, and the rest informs.
* Bad, because the line between the two is a judgement; this ADR lists each row.

## More Information

* Decision 330 (Randy Bias, 1 December 2026). Rows covered by this ADR: R2, R5, R6, R7, R21 and W9; R21 and W9 are
  implemented by later pull requests. R21 (back up the old file, then write the new one; private keys never) is
  implemented by the pull request that adds `changelog.d/protect-backup.changed.md`.
* Narrows [ADR 0052](0052-mashctl-mints-nats-users-and-holds-the-account-signing-key.md) (folder checks only).
* Standing order 19: the same-user risk is accepted, including following a link on seed and lock files.
