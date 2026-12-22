---
status: accepted
date: 2026-12-22
decision-makers: the mash lead
---

# CI runs the runners' pinned staticcheck and govulncheck and never fetches them

## Context and Problem Statement

CI ran both tools with `go run <module>/cmd/<name>@<version>`, which fetches and builds them in the job. A DNS timeout
in one such fetch failed a merge batch. Operations provisions both tools on the self-hosted runners in
`/opt/ci-tools/bin`, mounted read-only into jobs. How should CI get them?

## Decision Drivers

* A merge must not depend on reaching the module proxy to get a linter.
* The pinned versions stay: staticcheck v0.8.2 and govulncheck v1.9.0.
* A missing or wrong install fails loudly, with no fallback.
* What the job trusts is stated.

## Considered Options

* Keep `go run` at a pinned version.
* The runners' copy, checked by command path and module version (chosen).
* The runners' copy, checked by sha256 as well, as [ADR 0202](0202-the-release-sbom-uses-the-runners-pinned-cyclonedx-gomod-checked-before-use.md) does.

## Decision Outcome

Chosen option: the runners' copy, checked by command path and module version. CI never fetches either tool.
`scripts/ci-tool` reads `go version -m` and requires the command path `<module>/cmd/<name>` and the pinned module
version. Otherwise it fails the step; there is no `go run`, `go install` or download.

The guarantee is narrower than ADR 0202's. The script reads what the binary says about itself and checks no sha256. It
trusts the runner's `/opt/ci-tools/bin`. It guards against a wrong or missing install, not against a hostile runner or a
replaced binary that carries the same build information.

No digest, because these tools run only for their findings and produce no released artifact, and a pinned digest would
need a change here every time operations rebuilds a tool.

govulncheck still downloads its vulnerability database when it runs, so its job still needs the network.

### Consequences

* Good, because no job fetches or builds these tools.
* Bad, because a runner without the right tool fails the job until operations fix it.
* Bad, because changing a version is a change on the runners and in the workflows together.
* Bad, because the tools' integrity rests on operations, not on a digest in this repository or the Go checksum database.

### Confirmation

`internal/release/ci_tool_test.go` checks what `scripts/ci-tool` refuses, that no workflow fetches either tool, and that
each scan is present with its version, arguments and failure policy. In `conformance`, findings are tolerated
(`continue-on-error`), and a separate `--check` step fails the job on a missing or wrong tool. In `lint` and
`govulncheck`, the scan itself fails the job.

## Pros and Cons of the Options

### Keep `go run` at a pinned version

* Good, because the module's source is checked against the public checksum database.
* Bad, because every job depends on reaching the module proxy and builds the tool.

### The runners' copy, checked by command path and module version (chosen)

* Good, because nothing is fetched or built, and a missing or wrong install fails at once.
* Bad, because it does not detect a replaced binary that carries the same build information.

### The runners' copy, checked by sha256 as well

* Good, because a copy that differs on any runner fails the job.
* Bad, because every rebuild by operations needs a change here, for tools that produce no released artifact.

## More Information

[ADR 0202](0202-the-release-sbom-uses-the-runners-pinned-cyclonedx-gomod-checked-before-use.md) is the precedent for
using a runner's pinned copy. It covers the release SBOM and is unchanged.
