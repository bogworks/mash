# The CI table: which job runs on which event (macOS and eph never run per change)

One table, pinned by `internal/release/ci_table_test.go`: the test reads `.github/workflows/ci.yml`, `release.yml` and `nightly.yml`, works out the events each job runs on from the workflow's triggers and the job's `if`, and fails when the result differs from this table (ADR 0160). To change what runs when, change the workflow and this table in the same pull request.

Events: **pr** an ordinary pull request push; **draft** a Mergify merge-queue draft (a pull request on a `mergify/` branch, tested once per batch); **main** a push to main; **tag** a `v*` tag push (and the release dry run); **nightly** the schedule on main. A docs-only change (every path a Markdown file or under `docs/`, `scripts/ci-changes`) skips the heavy jobs (`test (linux)`, `reproducible`, `conformance`) at job level; the cheap jobs below still report.

| File | Job (check name) | Events | Gates | Notes |
|---|---|---|---|---|
| ci.yml | changes | pr, draft, main | yes | the classifier (`scripts/ci-changes`) |
| ci.yml | test (linux) | draft, main | yes (required check) | heavy; skipped on a docs-only change; not on an ordinary pull request push (ADR 0273, on main) |
| ci.yml | reproducible | draft, main | yes (required check) | heavy; not on an ordinary pull request push |
| ci.yml | conformance | pr | no | fast static slice; the review starts after it; never on a queue draft |
| ci.yml | adr-numbers | pr, draft, main | yes | cheap |
| ci.yml | docs-lint | pr, draft, main | yes | cheap; the only job a docs-only change needs |
| ci.yml | pr-check | pr, draft, main | yes | the one verdict the queue and the review read |
| release.yml | test (macos) | tag | holds the publish (ADR 0245) | macOS runs on tagged releases only, on Apple silicon, and darwin/amd64 is not built (ADR 0256) (a tag push, not the workflow_dispatch dry run); `release-check publish` refuses unless it succeeded on the tag's run, so a macOS runner outage holds the publish but not the tag or the draft |
| nightly.yml | test (linux, eph) | nightly | no (advisory, ADR 0123) | the ephemeral-runner pilot, once a day on main; in no required check and no Mergify condition |

Not in the table, by rule: no macOS and no eph job runs on a pull request, a queue draft or a push to main.

On a queue draft `test (linux)` runs on the runners labelled `mash-queue-test`, and no other job does; the other required jobs run on `mash-queue` (ADR 0278, on main). When no runner carries `mash-queue-test`, the test waits until one gets the label. It never moves to another runner, so `pr-check` waits too and no code change merges; the queue stops waiting for a batch after its `checks_timeout` (`.mergify.yml`).
