---
status: accepted
date: 2026-12-11
decision-makers: the project owner, through the planner (ruling for 0.6.5)
---

# Intel Macs are not supported: no darwin-amd64 build, test or download

Amends: ADR-0245 (which platforms its macOS test proves)

## Context and Problem Statement

A release has built, attested and published `mash`, `mashctl` and `mash-mail` for four platforms: linux amd64 and arm64,
darwin arm64 and darwin amd64, and the final gate asked for upgrade-proof receipts on all four. ADR 0245 made a red
`test (macos)` on the tag's run hold the publish. No Intel Mac is available to the project. The darwin amd64 receipts
were made by running x86_64 binaries under Rosetta on an Apple silicon VM, which is not an Intel Mac, and on 0.6.5 that
pass was cut short when the host Mac lost power. The release workflow's comment also called the macOS runner
"Intel x64", while both runners carrying its label are Apple silicon. Should mash keep building and claiming Intel Macs?

## Decision Drivers

* The project owner, 11 Dec 2026: "skip intel Mac.  Those are 7 years old now.  I might be the only with an ancient
  x86 laptop lying around.  LOL."
* And, the same night, replacing an interim plan to keep building the binaries: "no more macos Intel anywhere.  Assume
  it's gone for now.  If needed we build from source, but right now it's a non-requirement for all projects."
* A release must not ship or claim a platform nobody tests.

## Considered Options

* Keep darwin amd64 as it was, tested under Rosetta.
* Keep building and publishing darwin-amd64, and take it out of the gate.
* Stop building, testing and publishing darwin-amd64 (chosen).

## Decision Outcome

Chosen option: the third, from 0.6.5 on. darwin amd64 is gone from the release: no build, no test, no release asset,
SBOM or attestation, no line in `SHA256SUMS`, and no row in the gate. A release ships `mash`, `mashctl` and `mash-mail`
for three platforms (linux amd64, linux arm64, darwin arm64), nine binaries. The `--receipts` gate requires receipts for
those three. The installer and the plugin's launcher, run on an Intel Mac, say plainly that Intel Macs are not supported
and that mash can be built from source, and fetch nothing. darwin arm64 stays required exactly as ADR 0245 says, and
`test (macos)` now names its runner's architecture (`ARM64`), so the tag's run proves darwin arm64.

### Consequences

* Good, because the release claims only platforms it builds and tests.
* Good, because the gate no longer waits on a platform the project cannot test natively.
* Bad, because a person on an Intel Mac has no download from 0.6.5 on and must build from source.
* Neutral, because releases before 0.6.5 keep their darwin-amd64 assets; nothing published is changed.
* Neutral, because ADR 0245's hold on the publish is unchanged for darwin arm64.

### Confirmation

`release.Targets` lists three platforms, and the tests that count binaries and `SHA256SUMS` lines expect nine.
`.github/workflows/release.yml` builds no darwin amd64 target and runs `test (macos)` on `[self-hosted, rh-macos, ARM64]`.
The installer's and launcher's tests cover the Intel Mac message.

## Pros and Cons of the Options

### Keep darwin amd64 as it was, tested under Rosetta

* Bad, because Rosetta on Apple silicon is not an Intel Mac, so the receipt claims more than it shows, and it doubles the
  Mac pass.

### Keep building and publishing, and take it out of the gate

* Good, because Intel Mac users would keep a download.
* Bad, because it ships a binary no test has seen, and the owner ruled Intel Macs out everywhere.

### Stop building, testing and publishing

* Good, because what is shipped matches what is tested.
* Bad, because Intel Mac users must build from source.

## More Information

Amends ADR 0245 (the platforms only); its publish hold stands. `docs/compatibility.md` and `docs/install.md` say that
Intel Macs are not supported.
