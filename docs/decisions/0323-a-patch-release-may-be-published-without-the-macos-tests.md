---
status: accepted
date: 2026-12-28
decision-makers: the mash maintainers
---

# A patch release may be published when test (macos) never started on a runner

Amends: ADR-0245 (patch releases only)

## Context and Problem Statement

ADR 0245 has `release-check publish` refuse unless `test (macos)` succeeded on the tag's run. A Mac runner outage
therefore holds every release, including a patch release that carries an urgent fix, although no macOS test has failed:
none has run. Should a patch release be able to go out without the macOS result?

The macOS condition in ADR 0245 was not set by the project owner, and ADR 0245's statement that it was is mistaken.

## Decision Drivers

* A release must never be published over a macOS failure that was visible on its own tag's run.
* A patch release should not wait for the length of a Mac runner outage.
* Going out without the macOS tests must be a person's choice each time, and must be said when it happens.

## Considered Options

* Keep the hold for every release (ADR 0245 as written).
* Make the macOS leg advisory again for patch releases, with no flag.
* Let a person publish a patch release with `publish --macos-not-run` when the job never started on a runner (chosen).

## Decision Outcome

Chosen option: the third.

* A minor or major release still needs the green job.
* A patch release (X.Y.Z with Z above 0) may be published with `release-check publish --macos-not-run` when the job never
  started on a runner. The flag with any other version is refused as the command line is read (exit 2), before anything
  is read or changed.
* "Never started on a runner" means the job is `queued`, or `completed` as `cancelled`, and in both cases has no runner
  id, no runner name and no steps. A job that failed, was cancelled part way, is in progress, has any other status or is
  missing is refused as before, with or without the flag.
* With the flag, this must hold for every `test (macos)` record of the run, in every attempt (the jobs API with
  `filter=all`). So the rerun of a failed job that is now queued is still refused.
* When the job succeeded, the flag changes nothing.
* When `publish` goes ahead because of the flag, it prints that the macOS tests did not run on the release, with the
  run's address. Nothing else records it.

The rest of ADR 0245 stands: the run must be the tag's latest tag-push run on the candidate commit, a run that cannot be
read is exit 4, and `test (macos)` stays out of `release.RequiredChecks`.

### Consequences

* Good, because a Mac runner outage no longer holds a patch release.
* Good, because a macOS failure on the tag's run still holds every release.
* Bad, because a patch release may ship with a macOS failure that nobody has seen yet.
* Neutral, because the release notes are not changed: the printed line is the only notice.

### Confirmation

`TestParseArgs_macOSNotRun` covers the flag against patch, minor and major versions. `TestMacOSNeverStarted` and
`TestMacOSGate_notRun` cover the job states with and without the flag, and an earlier failed attempt.
`TestPublish_macOSNotRunLine` checks that the line is printed once, and not when the job succeeded.

## Pros and Cons of the Options

### Keep the hold for every release

* Good, because no release goes out without a macOS result.
* Bad, because an urgent patch release waits for as long as the Mac runner is away.

### Make the macOS leg advisory for patch releases

* Good, because a patch release never waits.
* Bad, because a red macOS job would no longer stop a patch release, and nobody would have to choose that.

### A flag, only for a job that never started

* Good, because it covers the outage and nothing else: a macOS failure still holds the release.
* Bad, because it is one more flag, and a patch release published with it has no macOS result.

## More Information

Amends ADR 0245. The mechanism is `MacOSGate` in `scripts/releasecheck/publish.go`; `docs/release.md` and
`docs/ci-table.md` say it in words.
