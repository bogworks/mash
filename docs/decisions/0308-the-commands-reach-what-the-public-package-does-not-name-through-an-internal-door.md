---
status: accepted
date: 2026-12-27
decision-makers: the mash maintainers
---

# The commands reach what the public package does not name through an internal door

Amends: ADR-0300

## Context and Problem Statement

ADR 0300 gives mash a small public package and says it moves to the module root when the commands run on it. The commands
need more than its names: kept mail read by number, the inbox listing, the lease holder, a send that says it was a
duplicate, their state-directory records, and for `mash serve` the agent name `claude-code`. How do they open through the
package without making all of that public?

## Decision Drivers

* The commands, their output and the stored data stay as they are.
* The public names do not grow.
* There is one connection.

## Considered Options

* A. An internal door: a package under `internal/` that the public package fills in.
* B. Public names for everything the commands use.

## Decision Outcome

Chosen option: A. `internal/mashdoor` declares two functions, which `internal/mash` sets when it is loaded: one opens a
`mash.Endpoint` from the command's whole configuration and core options, one returns the core behind such a handle as a
small interface. The public package gets no exported name for it.

* A command uses a public name where it does exactly the same, and the door elsewhere. There is one connection.
* The door passes configuration and options on unchanged and returns the core's errors as they are.
* Records and the registration's agent name are chosen only through the door. A program that uses the package keeps no
  state files (ADR 0306) and registers as `mash`.
* The interface holds only what a command calls now. Each later move adds its own methods.
* A handle opened through the door is held and received from through the core only: its `Hold`, `Receive`, `Fetch`,
  `Confirm` and `NextPrompt` return an error, so there is never a second holder of the name.

This amends ADR 0300 twice:

1. The commands may open through the door, not only through the public names.
2. The package moves to the root of the module when `mash` and `mash-mail` run on it. `mashctl` administers mailboxes and
   is not an endpoint: it does not run on the package, it keeps its boundary (it does not depend on the core), and what it
   shares with the commands stays below the core.

### Consequences

* Good, because the commands behave as before and the public names do not grow.
* Good, because what the commands take from the core is one list that the compiler holds.
* Bad, because the commands run on the package's handle and not on its public names alone, so they do not prove those names.
  What proves them is the example program and the package's own tests (ADR 0300, Confirmation).

### Confirmation

* A test compares the exported names of the public package with a list in the repository.
* A test compares the door's methods and options, and the packages under `cmd/` that import it, with a list. It reads the whole tree, so it joins the tests
  of ADR 0291 that a push always runs.
* A test shows that a handle opened through the door refuses `Hold`, `Receive`, `Fetch`, `Confirm` and `NextPrompt`.

## Pros and Cons of the Options

### B. Public names for everything

* Good, because the commands would use what any program can use.
* Bad, because it is a much wider promise, and part of it is about Claude Code and administration, which ADR 0300 keeps out.

## More Information

ADR 0300 has the public package and its names, ADR 0306 why the package writes no files.
