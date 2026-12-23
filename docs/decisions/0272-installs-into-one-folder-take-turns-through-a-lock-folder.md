---
status: accepted
date: 2026-12-23
decision-makers: the mash maintainers
---

# Installs into one folder take turns through a lock folder

Amends: ADR-0175

## Context and Problem Statement

Two runs of `install.sh` into one folder each stage and rename on their own, so they can interleave and leave programs from two
releases (#2465). [ADR 0175](0175-install-sh-checks-the-staged-pair-reports-the-requested-version-before-any-rename-runs-it-in-an-isolated-home-and-refuses-and-repairs-a-split-pair.md)
also says a split pair left by a hard kill is repaired by running the installer again. How do two installs take turns?

## Decision Drivers

* The installer must leave the programs of one release, or change nothing.
* It runs on Linux and macOS with only the tools it already needs.

## Considered Options

* A. A lock folder made with `mkdir` in the install folder.
* B. A lock that notices its owner has died, for example by a recorded process id.
* C. No lock.

## Decision Outcome

Chosen option: A. `install.sh` makes `.mash-install.lock` in the install folder before staging and removes it on exit. A second
install waits up to 30 seconds, then installs nothing and prints the `rmdir` command for the lock.

### Confirmation

`scripts/install_sh_test.go` runs two installs of different releases into one folder, a leftover lock whose printed command
is run as printed, and INT, TERM and HUP while staging.

### Consequences

* Good, because `mkdir` is atomic and works the same on Linux and macOS, with no new tool.
* Bad, because a hard kill (SIGKILL, power loss) leaves the lock, so the repair of ADR 0175 now needs the printed `rmdir`
  before the rerun.

## Pros and Cons of the Options

### A. A lock folder

* Good, because it is one command to take and one to remove.
* Bad, because nothing removes it after a hard kill.

### B. A lock that notices a dead owner

* Good, because a hard kill needs no step by hand.
* Bad, because taking over a stale lock safely needs more than the shell offers on both systems.

### C. No lock

* Good, because a rerun after a kill just works.
* Bad, because two installs can leave a mixed set.

## More Information

Issue #2465.
