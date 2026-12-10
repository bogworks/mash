---
status: accepted
date: 2026-12-10
decision-makers: the project owner, through the planner (ruling for 0.6.5)
---

# A red test (macos) on the tag's run holds the publish

Amends: ADR-0079 (the macOS leg only)

## Context and Problem Statement

ADR 0079 made the macOS test leg advisory: `test (macos)` is not in `release.RequiredChecks` and no job needs it, so a
Mac runner outage never blocks a tag. ADR 0160 moved the job to release.yml, where it runs on every `v*` tag push and
nowhere else. Since then `mashctl` and `mash-mail` (ADR 0238) have joined `mash` as release programs, and both are used
on macOS. A release can now ship a macOS failure that nobody has to look at. Should a red `test (macos)` stop a release?

## Decision Drivers

* The project owner ruled that, from 0.6.5 on, a red `test (macos)` holds any release that ships `mashctl` or `mash-mail`.
* A release must never be published with a macOS failure that was visible on its own tag's run.
* The tag and the draft are cheap and can be redone; the publish is the step that cannot be taken back (ADR 0001).
* `release.RequiredChecks` is also what the gate reads on a commit of `main`, where macOS never runs (ADR 0160).

## Considered Options

* Keep the macOS leg advisory (ADR 0079 as written).
* Add `test (macos)` to `release.RequiredChecks`, so the pre-tag gate requires it.
* Have `release-check publish` read the tag's run and refuse unless `test (macos)` succeeded (chosen).

## Decision Outcome

Chosen option: the third. Before `release-check publish` runs its `--assets` gate and publishes the draft, it reads the
latest release.yml run for the tag and its `test (macos)` job. It refuses (exit 3, the gate's "refused") unless the job
finished with success. The line names the run. A job that is queued or in progress is refused too, and the line says it
is still running; a job that is not in the run at all is refused. When the run cannot be read, `publish` fails (exit 4)
and a rerun goes on. Once the job has finished green, a rerun of `publish` publishes.

The pre-tag gate does not change, and `test (macos)` stays out of `release.RequiredChecks`. That list is also what the
gate reads on `main`'s commits, and it would then demand a macOS job that never runs there (ADR 0160). The macOS result
exists only after the tag is pushed, so only the publish can wait for it.

This amends ADR 0079 for the macOS leg only: the rest of ADR 0079 (self-hosted runners only) stands, and so does ADR 0160.

### Consequences

* Good, because a release cannot be published over a macOS failure on its own tag's run.
* Good, because the tag and the draft are still made; a Mac runner outage costs time, not a redone release.
* Bad, because a Mac runner outage now holds the publish until the runner is back and the job is green, or until a person
  decides what to do about the release.
* Neutral, because the job still runs only on tags (ADR 0160 is unchanged), and the `workflow_dispatch` dry run does
  not run it and is unchanged.
* Neutral, because every release ships `mashctl` and `mash-mail` today, so in practice this holds every release. A later
  release that ships neither has no separate rule; changing that is a new decision.

### Confirmation

`TestMacOSJobRefusal` covers a failed, cancelled, skipped, queued, running and missing job and a success.
`TestPublish_macOSGateHoldsThePublish` checks that a refusal stops `publish` before the assets gate and the publish, and
that it is exit 3. `TestCI_prCheckGatesOnEveryRequiredJob` still fails if a release.yml job `needs` `test-macos`, so the
tag and the draft never wait on it.

## Pros and Cons of the Options

### Keep the macOS leg advisory

* Bad, because a macOS failure on a release's own tag run would not stop the release.

### Add test (macos) to release.RequiredChecks

* Bad, because the same list judges commits on `main`, where macOS never runs, so every release would be refused.
* Bad, because the pre-tag gate runs before the tag exists, and so before the macOS job has run.

### Have release-check publish read the tag's run

* Good, because the result exists by the time the draft does, and the irreversible step is the one that waits.
* Bad, because a Mac runner outage holds the publish.

## More Information

Amends ADR 0079 (the macOS leg only); ADR 0160 and ADR 0238 are unchanged. The mechanism is `MacOSGate` in
`scripts/releasecheck/publish.go`; `docs/release.md` and `docs/ci-table.md` say it in words.
