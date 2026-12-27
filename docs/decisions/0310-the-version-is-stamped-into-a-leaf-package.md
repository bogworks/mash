---
status: accepted
date: 2026-12-27
decision-makers: mash maintainers
---

# The version is stamped into a leaf package, and a release is rebuilt with the variable its own source declares

## Context and Problem Statement

[ADR 0148](0148-releases-build-mashctl-beside-mash-with-the-same-supply-chain-checks.md) says in point 2 that a release
build stamps the version into `internal/endpoint`, "which both link". For 0.7.0 the programs move onto the core package,
and `mashctl`, which is not an endpoint, linked `internal/endpoint` only to print its version.

A `-X` flag that names no variable is silently ignored by the linker. So if the variable moves, a build that uses the
wrong one succeeds and produces a binary that reports `0.0.0-dev`.

## Decision Drivers

* `mashctl` should not link the endpoint core for a version string.
* Releases already published must still rebuild byte for byte.
* A wrong `-X` path must not pass unnoticed.

## Considered Options

* Keep the variable in `internal/endpoint`.
* Move it to a leaf package and always stamp the new path.
* Move it to a leaf package and take the path from the source being built (chosen).

## Decision Outcome

Chosen: move it, and take the path from the source being built. This amends point 2 of ADR 0148.

1. The version lives in `internal/version`, which imports only the standard library. `mashctl` does not link
   `internal/endpoint`.
2. `internal/release` declares the stamped variable as `VersionVar`.
3. A release is rebuilt with the variable and the Go toolchain its own source declares, both by `scripts/buildrelease` and by the check of a
   published release. A source that declares none is stamped into `internal/endpoint.Version`, as releases up to 0.6.6
   were. A declaration that cannot be read, or an absent toolchain, is an error.

### Consequences

* Good, because `mashctl` carries none of the endpoint core.
* Good, because `scripts/buildrelease` from a newer checkout still rebuilds an older release.
* Bad, because the check of a release now depends on one more declaration that it reads from that release's source.

### Confirmation

Tests in `internal/release` cover a source that declares the variable, one that does not and one that cannot be read. A
test in `cmd/mashctl` builds it with the release flags and reads the version it prints, and another refuses a link to
`internal/endpoint`.

## Pros and Cons of the Options

### Keep the variable in `internal/endpoint`

* Good, because nothing in the release build changes.
* Bad, because `mashctl` keeps linking the endpoint core.

### Move it and always stamp the new path

* Good, because it is the smallest change.
* Bad, because rebuilding an older release from a newer checkout silently produces a `0.0.0-dev` binary.

### Move it and take the path from the source being built

* Good, because old and new sources are each stamped where they keep the version.
* Bad, because the build reads a Go declaration from the source it builds.

## More Information

* Amends [ADR 0148](0148-releases-build-mashctl-beside-mash-with-the-same-supply-chain-checks.md), point 2.
