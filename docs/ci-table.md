# The CI table: which job runs on which event (macOS and eph never run per change)

One table, pinned by `internal/release/ci_table_test.go`: the test reads `.github/workflows/ci.yml`, `release.yml` and `nightly.yml`, works out the events each job runs on from the workflow's triggers and the job's `if`, and fails when the result differs from this table (ADR 0160). To change what runs when, change the workflow and this table in the same pull request.

Events: **pr** an ordinary pull request push; **draft** a Mergify merge-queue draft (a pull request on a `mergify/` branch, tested once per batch); **main** a push to main; **tag** a `v*` tag push (and the release dry run); **nightly** the schedule on main, or a workflow_dispatch of `nightly.yml` on main or a `release/*` branch ([ADR 0325](decisions/0325-the-nightly-job-may-be-dispatched-on-a-release-branch.md)). A docs-only change (every path a Markdown file or under `docs/`, `scripts/ci-changes`) skips the heavy jobs (`test (linux)`, `test (linux, policy)`, `test (changed)`, `reproducible`, `conformance`) at job level; the cheap jobs below still report.

| File | Job (check name) | Events | Gates | Notes |
|---|---|---|---|---|
| ci.yml | changes | pr, draft, main | yes | the classifier (`scripts/ci-changes`) |
| ci.yml | test (linux, part N of 2) | draft, main | through `test (linux)` | heavy; skipped on a docs-only change; not on an ordinary pull request push ([ADR 0273](decisions/0273-the-full-linux-suite-does-not-run-on-a-pull-request-push.md)); the tree without build tags, in two halves side by side |
| ci.yml | test (linux) | draft, main | yes (required check) | passes only when both halves passed; skipped as they are |
| ci.yml | test (linux, policy) | draft, main | yes (required check) | heavy; skipped on a docs-only change and when no policy code changed and the version is tagged (`policy=false`, `scripts/ci-changes`), and the release gate refuses a commit on which it was skipped; not on an ordinary pull request push; the packages built with the policy tag ([ADR 0270](decisions/0270-the-policy-tagged-tests-run-in-a-required-job-of-their-own.md)) |
| ci.yml | test (changed) | pr | through `pr-check`, on a push only; never a required check | build and vet of the tree, then the tests the change is most likely to break, without the race detector ([ADR 0274](decisions/0274-a-pull-request-push-tests-the-packages-the-change-can-affect.md)); `scripts/ci-test-changed` chooses them; skipped on a docs-only change; not the full suite, which is the queue's |
| ci.yml | reproducible | draft, main | yes (required check) | heavy; not on an ordinary pull request push |
| ci.yml | conformance | pr | no | fast static slice; the review starts after it; never on a queue draft |
| ci.yml | adr-numbers | pr, draft, main | yes | cheap |
| ci.yml | docs-lint | pr, draft, main | yes | cheap; the only job a docs-only change needs |
| ci.yml | full-tier | draft | yes (a merge condition of the default queue, and of `release-lines` except on `release/0.6`) | passes when `test (linux)`, `test (linux, policy)` and `reproducible` succeeded on the draft, or the change is docs-only; a skipped `test (linux, policy)` also passes when no policy code changed |
| ci.yml | pr-check | pr, draft, main | yes | the one verdict the queue and the review read |
| release.yml | test (macos) | tag | holds the publish (ADR 0245, 0323) | macOS runs on tagged releases only, on Apple silicon, and darwin/amd64 is not built (ADR 0256) (a tag push, not the workflow_dispatch dry run); `release-check publish` refuses unless it succeeded on the tag's run, except that a patch release whose job never started on a runner may be published with `--macos-not-run` (ADR 0323), so a macOS runner outage holds the publish of a minor or major release but not the tag or the draft |
| nightly.yml | test (linux, eph) | nightly | no (advisory, ADR 0123) | the ephemeral-runner pilot, both parts of the Linux suite once a day on main, and by dispatch on a `release/*` branch before its tag; in no required check and no Mergify condition |
| nightly.yml | test (policy e2e) | nightly | no (advisory) | the policy end-to-end suite, `scripts/policye2e/run.sh all`, after `test (linux, eph)` and also when that failed, on an ephemeral runner; on `main` only, so a dispatch on a `release/*` branch skips it ([ADR 0326](decisions/0326-the-policy-end-to-end-suite-runs-nightly-on-main.md)) |

Beside the jobs of `ci.yml`, a draft runs `lint` and `changelog-notes` (`lint.yml`), `govulncheck` and `codeql` (`security.yml`) and `policy-tests` (`policy-tests.yml`), on the queue's own runners. When Mergify closes the draft, merged or not, `queue-draft-runs.yml` cancels those of its runs that have not ended ([ADR 0277](decisions/0277-a-closed-queue-drafts-runs-are-cancelled-and-its-advisory-jobs-use-the-queues-runners.md)).

Not in the table, by rule: no macOS and no eph job runs on a pull request, a queue draft or a push to main.

On a queue draft the two halves of `test (linux)` and `test (linux, policy)` run on the runners labelled `mash-queue-test`, and no other job does; the other required jobs run on `mash-queue` ([ADR 0278](decisions/0278-the-queue-s-two-linux-test-jobs-run-on-runners-of-their-own.md)). When no runner carries `mash-queue-test`, these jobs wait until one gets the label. They never move to another runner, so `full-tier` and `pr-check` wait too and no code change merges; the queue stops waiting for a batch after its `checks_timeout` (`.mergify.yml`).
