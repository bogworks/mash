---
status: accepted
date: 2026-12-26
decision-makers: the mash maintainers
---

# The Go package writes no files

## Context and Problem Statement

mash's commands leave a note of what an endpoint asked, so that the answer wakes the session that waits for it
([ADR 0294](0294-a-result-wakes-the-agent-that-asked-for-it.md)). Should a program that sends with the Go package
([ADR 0300](0300-mash-has-a-small-public-go-package-and-its-names-come-first.md)) leave such a note too?

## Decision Drivers

* A program has no state folder of mash's.
* A package that writes into a folder that nobody named surprises.

## Considered Options

* A. The package writes no files.
* B. The package takes a state folder as an option and leaves the notes there.

## Decision Outcome

Chosen option: A. The Go package writes no files and leaves no note. So the answer to a mail that a program sent does not
wake a session that shares the program's address; it waits like any result. The package departs here from ADR 0294.

### Consequences

* Good, because a program that uses the package finds nothing written that it did not write.
* Bad, because a session that shares the program's address is not woken by the answer.

### Confirmation

* The configuration that the package opens the core with has no state folder (`internal/mash/open.go`).

## Pros and Cons of the Options

### A. No files

* Good, because there is nothing to set up or to clean up.
* Bad, because the answer does not wake anyone.

### B. A state folder as an option

* Good, because the answer would wake the session.
* Bad, because no one asked for it.

## More Information

* ADR 0294 (a result wakes the agent that asked for it), ADR 0300 (the Go package).
