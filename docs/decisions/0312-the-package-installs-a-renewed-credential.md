---
status: accepted
date: 2026-12-27
decision-makers: the mash maintainers
---

# The package installs a renewed credential, and that is all it writes

Amends: ADR-0306

## Context and Problem Statement

An administrator renews a credential by mail to the endpoint's own mailbox
([ADR 0218](0218-a-same-key-re-sign-is-a-standing-mashctl-operation-delivered-to-the-endpoints-inbox.md)). `mash serve`
takes that mail and replaces the credentials file. A program that receives mail with the Go package now reads the same
mailbox. ADR 0306 says that the package writes no files. What does the package do with a renewal?

## Decision Drivers

* An endpoint whose credential is not renewed is locked out when it expires.
* A program gets the mail of people and agents, not mash's own.
* Two writers of one credentials file must not cross.
* A package that writes into a folder that nobody named surprises (ADR 0306).

## Considered Options

* A. The package installs the renewal, as `mash serve` does.
* B. The renewal stays in the mailbox until a `mash` command takes it.
* C. The package hands the renewal to the program.

## Decision Outcome

Chosen option: A. While a program holds its name and receives, the package checks a delivered renewal as `mash serve` does
and writes it to the credentials file that the program named in `Options.Credentials`. It then connects again with it.

It writes nothing else than what that replacement needs, all in the folder of the credentials file:

* a temporary file, which becomes the credentials file;
* the lock file `<credentials file>.lock`, mode 0600, which stays. `mash serve`, `mashctl endpoint reissue` and
  `mashctl endpoint renew` take the same lock. When the path is a link, the file it points to has its lock file too.

The rest of ADR 0306 stands: no state folder and no note of what was asked.

### Consequences

* Good, because a program keeps its access through a renewal with nothing to do.
* Good, because the program and mash's commands cannot write the file at the same time.
* Bad, because a lock file appears beside the credentials file and stays.
* Bad, because the program needs write access to that folder for a renewal. Without it, the renewal is tried again and
  reported to `Options.Log`, and the old credential stays in use until it expires.

### Confirmation

* A test in `internal/mash` delivers a renewal to a program that holds its name and finds it in the credentials file.

## Pros and Cons of the Options

### A. The package installs it

* Good, because it is what `mash serve` does, with the same checks and the same lock.
* Bad, because the package writes two files.

### B. It stays in the mailbox

* Good, because the package writes nothing.
* Bad, because no session may run at the program's address, and then nobody takes it: the credential expires, and a
  program that worked stops.
* Bad, because the renewal stays unconfirmed: the server sends it again and again, and it takes a place among the
  mail that may be open at one time.

### C. The program gets it

* Good, because the package writes nothing.
* Bad, because every program would need its own code for the checks, the lock and the replacement.

## More Information

* ADR 0218 (a renewal is delivered to the endpoint's mailbox), ADR 0300 (the Go package), ADR 0306 (it writes no files).
