---
status: accepted
date: 2026-12-28
decision-makers: the mash maintainers
---

# The Go package is public at the module root

## Context and Problem Statement

[ADR 0300](0300-mash-has-a-small-public-go-package-and-its-names-come-first.md) chose a small public package at the root
of the module and held it in `internal/mash` until the commands ran on it.
[ADR 0308](0308-the-commands-reach-what-the-public-package-does-not-name-through-an-internal-door.md) set that condition
to `mash` and `mash-mail`. Both run on it now. Where is the package, and what does a change to it need?

## Decision Drivers

* Another module can import the package.
* Its behaviour and its names stay as they are.
* The checks that read the sources keep reading it.

## Considered Options

* A. The package moves to the module root.
* B. It stays in `internal/mash`.

## Decision Outcome

Chosen option: A. The package is at `github.com/bogworks/mash`, package `mash`, from 0.7.0.

* Its exported names are those in [`testdata/api.txt`](../../testdata/api.txt).
* The move changes no behaviour and no name.
* Release notes name each exported name that was added or changed since the last release, and the release checks it. Before
  1.0 such a change may break callers, within what ADR 0300 allows.
* The example program is in [`example`](../../example/main.go).

### Consequences

* Good, because a Go program can import the package.
* Bad, because the sources of the package share the root of the repository with everything else.
* The Go files at the root, `testdata/` and `example/` are protected paths, and the checks that read the sources read
  them.
* `internal/mash` is gone. The link of ADR 0300 to `internal/mash/mash.go` is broken and is not edited: the file is now
  [`mash.go`](../../mash.go). The Markdown lint lets that one link through.

### Confirmation

* A test compares the exported names with `testdata/api.txt`.
* Each test that reads the sources fails when it reads no file of the package.
* The release compares `testdata/api.txt` with the one at the previous release's tag and the release notes.

## Pros and Cons of the Options

### B. It stays in `internal/mash`

* Good, because nothing moves.
* Bad, because no other module can use it.

## More Information

ADR 0306 says why the package writes no files.
