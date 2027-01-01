# Branch protection for `main`

These are **repository settings, made by a repository admin in GitHub**. They are not code: nothing in this repository applies or enforces them, and changing this file changes nothing until the settings are made. This page states what is required of `main` and why. The merge queue is configured in `.mergify.yml`; the checks are jobs in `.github/workflows/`.

## What is set

**One ruleset, `main-protection`, with these rules:**

- **`update` (restrict updates).** Nothing can move `main` except an actor on the ruleset's bypass list. The only bypass actor is the Mergify app (mode `always`). There is no user or role bypass: a user bypass would let every contributor push to `main`. Mergify's queue merges by fast-forward and pushes the tested queue commit to `main` itself (`.mergify.yml`), which is why it is the one actor that bypasses. The effect is that a direct merge (`gh pr merge`, or the merge button) is refused, and the queue is the only way into `main`.
- **Deletion and non-fast-forward are blocked.**
- **Required status checks: four.** `pr-check`, `label-reset` and `adr-lint` are pinned to GitHub Actions as their expected source (`integration_id`), so a check of that name posted by anything else does not satisfy the ruleset. `Mergify Merge Protections` is required too. These four are the only checks the ruleset requires today. The longer list under "Required status checks" below is a recommendation, except where it says a check is one of these four.

There is no required pull-request rule and no required-reviews rule, and classic branch protection is not used.

**Break-glass.** An admin edits the ruleset (for example to add a temporary bypass) and restores it afterwards from a saved copy of the ruleset JSON. The ruleset history and the organisation audit log record both changes.

**No human approving review is required in the ruleset, by design.** The merge bypass is closed (only Mergify can update `main`), and the model is an independent automated review (`codex-review`) plus the required checks, with `hold` as a deliberate brake, so a required-reviews rule is not recommended. See [ADR 0078](decisions/0078-queue-entry-needs-an-approval-or-the-lead-approved-label-that-a-push-removes.md).

## Patch release lines

A patch release line is a branch `release/X.Y`. It is protected like `main`: changes arrive only by pull request through the merge queue, and creating or removing the branch is restricted to operations, which does it at a released tag or at an unreleased release candidate that needs a fix. Two rulesets, `release-lines` and `release-lines-create`, carry this; they are settings, tracked outside this repository, and this page does not state their contents ([ADR 0280](decisions/0280-patch-release-lines-have-their-own-merge-queue-on-checks-the-released-tag-reports.md)).

In `.mergify.yml` the `hold` rule, the label rules and the docs queue take `main` and `release/X.Y` alike. A code pull request into a release line takes the `release-lines` queue: the default queue's entry conditions, `hold` and `lead-approved` included, and merge conditions `pr-check`, `lint`, `changelog-notes`, `test (linux)`, `reproducible` and, on every line but `release/0.6`, `full-tier` on the queue's draft. `full-tier` covers `test (linux, policy)`. A release line runs the workflows of its own branch, which start as those of the released tag, and v0.6.5 has neither job, so `release/0.6` waits for neither ([ADR 0289](decisions/0289-a-push-to-a-release-line-does-not-run-ci-yml.md)). When that line gains such a job, or any line gains a required job that `full-tier` does not cover, add it to the queue's conditions. Mergify reads `.mergify.yml` from `main`, not from the release line. A fast-forward moves the line to the commit the draft tested, so that commit carries the draft's checks; a push to a line runs only what that branch's own workflows run on it.

## Required status checks

The ruleset requires only `pr-check`, `label-reset`, `adr-lint` and `Mergify Merge Protections` today (see "What is set"). The rest of this list is recommended, not applied: the release gate and the queue conditions already depend on several of these checks, but the ruleset does not require them. Recommended settings: require status checks to pass, with branches up to date, for:

- `test (linux)`, `test (linux, policy)` ([ADR 0270](decisions/0270-the-policy-tagged-tests-run-in-a-required-job-of-their-own.md)) and `reproducible` (from `ci.yml`). The release gate in `scripts/release-check` requires exactly these names, so never rename them. `test (linux)` is the verdict of two jobs, `test (linux, part 1 of 2)` and `test (linux, part 2 of 2)`, which are required nowhere themselves; `test (linux, policy)` runs when policy code changed, on a release line and while the version in `plugin/.claude-plugin/plugin.json` has no tag yet ([ADR 0330](decisions/0330-a-push-tests-what-it-touches-the-queue-tests-in-two-halves-and-the-policy-build-when-policy-changes.md)). `test (macos)` runs on tagged releases only (`release.yml`; the macOS and eph legs never run per change, [ADR 0160](decisions/0160-macos-runs-on-tagged-releases-only-and-the-ephemeral-pilot-runs-nightly.md)) and holds the publish of a release, not a merge or a tag ([ADR 0245](decisions/0245-a-red-test-macos-on-the-tags-run-holds-the-publish.md), amending [ADR 0079](decisions/0079-ci-and-release-jobs-run-on-self-hosted-runners-only.md)): it is not a check on a pull request, so it is never required here, never in `pr-check`'s needs and never in `release.RequiredChecks`.
- `pr-check` (from `ci.yml`), the aggregate of every required job. Required today, pinned to GitHub Actions.
- `lint` (from `lint.yml`: gofmt, vet, change-log fragments, staticcheck). A condition of both Mergify queues: `check-success` in the default queue; the docs queue (docs-only pull requests, which skip the job, and Mergify's `check-success` does not accept a skipped check) also accepts `check-skipped` and does not repeat it in its merge conditions. The default queue also requires it on the queue branch's combined commit. Not in the ruleset's required list today (mash#1782).
- `changelog-notes` (from `lint.yml`): the release-notes check. A queue condition and a merge condition of both Mergify queues (ADR 0241 amends ADR 0157), because a release-prep pull request is docs-only and takes the docs queue. The job has no `needs`, so it always reports; it passes at once when the diff touches none of its paths. It runs on the gate runners (ADR 0305): the script and the checker come from the base revision, the change log and the release notes from the pull request. Only `check-success` is accepted, as a plain condition: the job never skips, so a cancelled run cannot satisfy it. It has no draft skip, so it reports on the queue's draft too (a draft-skipped check as a merge condition deadlocked the queue, #424). Not in the ruleset's required list today (mash#1782).
- `adr-lint` (from `adr-lint.yml`). It checks the ADRs and the `Decision:` line in the pull request body, and is also a Mergify queue condition. Required today, pinned to GitHub Actions.
- `label-reset` (from `label-reset.yml`). It is also a Mergify queue condition. Required today, pinned to GitHub Actions.
- `govulncheck` and `codeql` (from `security.yml`). `codeql` runs on public repositories only, since code scanning is not available on a private one.
- **Code scanning results** (the separate check GitHub adds once code scanning is on). The `codeql` job passing only proves the analysis finished, so also require code scanning results in the ruleset, with the alert threshold set to block high and above (Settings > Rules > the ruleset > Require code scanning results > CodeQL).
- `Mergify Merge Protections`, see below. Required today.

A check can only be selected as required after it has run once, so add `lint`, `govulncheck` and `codeql` after their first runs on `main`.

`lint` and `govulncheck` run on every pull request, and `codeql` reports on every one (skipped unless the head is a merge-queue branch, ADR 0251), with no path filter, so docs-only pull requests are not left pending.

### Docs-only pull requests

A docs-only pull request skips the heavy jobs (`test (linux)`, `test (linux, policy)`, `reproducible`, `lint`, `govulncheck`, `codeql`) with a job-level `if` on the `changes` job's `code` output, never with a workflow-level `paths` or `paths-ignore`, because a required check that never reports stalls the queue. `conformance` (advisory, in no `needs` and no queue condition) is skipped on docs-only pull requests too, since the review watcher waits only on `pr-check`; a Mergify draft still runs it. Every check name still reports, as skipped, and `pr-check`, `adr-lint`, `label-reset` and `adr-numbers` run as always. `pr-check` accepts a skipped heavy job when `changes` succeeded and said `code=false`. `test (linux)`, `test (linux, policy)` and `reproducible` also skip on an ordinary pull request push, where `pr-check` accepts that too: they run on the queue's draft and on `main` ([ADR 0273](decisions/0273-the-full-linux-suite-does-not-run-on-a-pull-request-push.md)). On such a push `test (changed)` runs instead: it builds and vets the whole tree and runs the tests of what the change touches, chosen by `scripts/ci-test-changed` ([ADR 0274](decisions/0274-a-pull-request-push-tests-the-packages-the-change-can-affect.md), [ADR 0330](decisions/0330-a-push-tests-what-it-touches-the-queue-tests-in-two-halves-and-the-policy-build-when-policy-changes.md)). `pr-check` and `full-tier` also accept a skipped `test (linux, policy)` when `changes` succeeded and said `policy=false`. The release check does not: it wants a run that tested. `pr-check` needs it to succeed there when code changed, and accepts its skip on a docs-only change, on a draft and on `main`. It covers a part of the suite, so it is not a required check in the ruleset, not in `release.RequiredChecks` and not in `full-tier`'s needs. The default queue's `merge_conditions` also require `full-tier`, which succeeds only on a draft where those three succeeded (or the change is docs-only, or only the policy job was skipped because no policy code changed), so the checks of a push cannot merge a pull request without that run. It is not in the ruleset and not a queue condition.

Docs-only means every changed path is a `*.md` file (anywhere, whatever its name: README, CHANGELOG, AGENTS.md, CLAUDE.md, every SKILL.md, anything under a skills, plugins, commands or agents directory) or is under `docs/` (images and SVG included); `scripts/ci-changes` is the definition (Markdown is documentation, and a classifier may not call it code because of its name, its directory or because a build or test reads it). One exception by kind: a non-Markdown file under `docs/` that the release tooling, a build or a test reads as data is code: `docs/allowed_signers`, `docs/review/policy.json`, `docs/skipped-releases.txt`, `docs/release-cutover` and the release notes' `docs/release-notes/*.requires` files. Code, and so the full set, is everything else, wherever it sits: Go sources and module files, `.github/` workflows, `.mergify.yml`, scripts, hook scripts, manifests and templates (also inside a skills or plugin directory), test data, `changelog.d/` and `spec/` files that are not Markdown. The same rule applies in the queue and on `main` (only the docs lint runs on a docs-only change): a Mergify queue draft is classified by its diff against `main`, which is the whole batch, so a batch of docs-only pull requests skips the heavy jobs and a batch holding one code pull request runs the full set; a push to `main` is classified by the paths it added. A merge group and a schedule always run the full set. The release gate judges a docs-only head of `main` by the newest commit below it whose required checks passed, provided every commit between is docs-only (`internal/release` `CheckCIWalk`). `docs-lint` (`scripts/doclint`: closed code fences, relative links that resolve) runs on every change and is in `pr-check`'s `needs`; a docs-only pull request has its own queue (ADR 0157).

**What is compared.** The checkout is GitHub's merge of the pull request into its base branch, and the `changes` job compares it with that merge's first parent, so a merge into `main` after the pull request's last push doesn't count as the pull request's change. When the checkout isn't the merge of exactly this head, or its first parent is missing, the job says `code=true`.

**Hardening of the classifier.** For a pull request the `changes` job runs `scripts/ci-changes` from the base revision (`git show "$BASE:scripts/ci-changes"`, the same first parent), not from the pull request, and the step itself says `code=true` whenever the diff touches `.github/` or `scripts/ci-changes`, without asking the classifier. A base with no classifier also means `code=true`. `internal/release/workflows_docsonly_test.go` runs the step against a rewritten classifier and a changed workflow. In each of these cases the policy tests run too. `test (changed)` uses `scripts/ci-test-changed` as the pull request has it: it is no gate, the queue's full run is ([ADR 0330](decisions/0330-a-push-tests-what-it-touches-the-queue-tests-in-two-halves-and-the-policy-build-when-policy-changes.md)).

**Residual risk.** GitHub runs a pull request's own workflow files, so a pull request that edits the `changes` step itself is controlled by review only; the step's guard cannot protect against its own removal.

## The merge queue and queue entry

mash queues with Mergify (`.mergify.yml`), which tests a queued pull request on its own branch and pull request, so the required workflows' `pull_request` trigger already runs on queued merges. If GitHub's native merge queue is ever enabled instead, first add a `merge_group` trigger to every required workflow, or queued merges will wait for checks that never start.

**Entry conditions.** A pull request enters a queue only when all of that queue's `queue_conditions` in `.mergify.yml` hold, and Mergify takes the first queue whose conditions it meets. No queue takes a pull request from a fork: an accepted outside contribution comes in through a branch of this repository, with the contributor as the author of its commits ([ADR 0332](decisions/0332-a-pull-request-from-a-fork-never-enters-the-merge-queue.md)). Each list below is one queue's conditions, in the file's order; `or` joins the members of an `or` group. `<code-paths>` stands for the regex of what is not documentation and `<exception-paths>` for the regex of the exception paths, both written in `.mergify.yml`. `internal/release/mergify_test.go` fails when these lists and the file differ.

Queue `docs` (docs-only pull requests into `main` or a release line):

- `base = main` or `base ~= ^release/[0-9]+\.[0-9]+$`
- `-from-fork`
- `-draft`
- `-conflict`
- `label != hold`
- `#files >= 1`
- `#files < 300`
- `-files ~= <code-paths>`
- `-files ~= <exception-paths>` or `label = lead-approved`
- `check-success = @github-actions/pr-check`
- `check-success = @github-actions/adr-lint`
- `check-success = @github-actions/label-reset`
- `check-success = @github-actions/lint` or `check-skipped = @github-actions/lint`
- `check-success = @github-actions/changelog-notes`

Queue `default` (other pull requests into `main`):

- `base = main`
- `-from-fork`
- `-draft`
- `-conflict`
- `label != hold`
- `-files ~= <exception-paths>` or `label = lead-approved`
- `#files < 3000` or `label = lead-approved`
- `check-success = codex-review`
- `check-success = @github-actions/pr-check`
- `check-success = @github-actions/adr-lint`
- `check-success = @github-actions/label-reset`
- `check-success = @github-actions/lint`
- `check-success = @github-actions/changelog-notes`

Queue `release-lines` (other pull requests into a release line):

- `base ~= ^release/[0-9]+\.[0-9]+$`
- `-from-fork`
- `-draft`
- `-conflict`
- `label != hold`
- `-files ~= <exception-paths>` or `label = lead-approved`
- `#files < 3000` or `label = lead-approved`
- `check-success = codex-review`
- `check-success = @github-actions/pr-check`
- `check-success = @github-actions/adr-lint`
- `check-success = @github-actions/label-reset`
- `check-success = @github-actions/lint`
- `check-success = @github-actions/changelog-notes`

**What the conditions mean.**

- `hold` is the brake: while it is set, the pull request is neither auto-queued nor allowed into a queue.
- The `medium-dispositions` status is still posted and shown, but nothing waits on it: only a High or Critical finding holds a merge ([ADR 0246](decisions/0246-only-a-high-or-critical-finding-holds-a-merge-so-the-medium-dispositions-status-no-longer-gates-either-queue.md), which supersedes 0186).
- A check written `@github-actions/<name>` is bound to the check posted by GitHub Actions, so a forged commit status of that name does not satisfy it. `codex-review` is a commit status and stays plain. The `docs` queue does not require it.
- No lead approval is needed, except on exception paths: a pull request is queued by itself once it is not a draft and not held, and waits there for its queue's conditions. A pull request that changes a file on an exception path (CI and queue configuration, release tooling, the end-to-end tests that judge a change and their run scripts (`scripts/policye2e/`, `scripts/mailmodee2e/`, `scripts/liveat/`, `scripts/ownerproof/`, `scripts/replayproof/`, `scripts/storedmail/`, `scripts/upgradeproof/`, `scripts/scale/`, `scripts/scale-test`, `scripts/policymigrate/live/`, `internal/endpoint/stored_dup_oracle_test.go`), `spec/`, `docs/decisions/`, `contracts/` and the order-16 policy packages; the regex is in `.mergify.yml`) also needs the `lead-approved` label, which `label-reset` removes on every push ([ADR 0182](decisions/0182-pull-requests-on-exception-paths-need-the-lead-approved-label-to-queue.md), extended by [ADR 0261](decisions/0261-the-end-to-end-tests-that-judge-a-change-are-exception-paths.md)). The label is a convention, not authentication: all lanes share one GitHub account and the approver is an agent. `hold` is a deliberate brake with its reason written on the pull request; it is kept for contract requirements, ADRs that change one, spec files, CI and queue configuration, and order-16 code ([ADR 0177](decisions/0177-a-pull-request-enters-the-queue-by-itself-when-its-checks-and-codex-are-clean.md)).

Create the `lead-approved`, `decision-confirmed` and `hold` labels (Settings > Labels).

**`label-reset`.** `.github/workflows/label-reset.yml` removes `lead-approved` on every push, so a label never covers code pushed after it, and removes `decision-confirmed` on every push except one that leaves the pull request's own change unchanged (a rebase onto a newer `main`, [ADR 0178](decisions/0178-decision-confirmed-survives-a-push-that-leaves-the-pull-requests-own-change-unchanged.md)). `adrlint keep-label` decides, on `synchronize` only, and every doubt (a checker that did not build, objects that did not fetch, an old head whose own `label-reset` was not a success, a different patch, path set or file) removes the label too. It runs on `opened`, `reopened` and `synchronize` (on `opened` too, because either label can be preset when a pull request is created), under `pull_request` ([ADR 0223](decisions/0223-label-reset-and-adr-lint-run-on-pull-request-not-pull-request-target.md); GitHub blocked `pull_request_target` on 2 Dec 2026), so a pull request runs its own copy of the workflow: one that edits it gates itself, which the `lead-approved` exception path on `.github/` covers. The only code it checks out is the base commit (an explicit `ref`, not the merge commit), from which it builds the checker; the pull request's commits are fetched as data and nothing from the pull request runs. It holds `pull-requests: write`, `issues: write`, `contents: read` and `checks: read` (the old head's `label-reset` run) and nothing else, and only a same-repo pull request gets a write token: on a fork's pull request the token is read-only, the label edit is refused, and the job fails if either label is set (it passes if neither is), so a maintainer handles a fork's pull request, and the token is used in the fetch step alone. After removing the labels it reads them again and fails the job if one it should have removed is still set (re-applied meanwhile, or the removal did not take). `label-reset` is a queue condition, so the gate fails closed: a head without a green `label-reset` check cannot enter the queue. It takes effect only once it is on `main`.

On a `synchronize` run `adr-lint` runs the same `keep-label` verdict instead of treating `decision-confirmed` as absent, because it runs beside `label-reset` and could read the label before a removal, which starts no new run: the label counts only if the verdict is `keep`. On `opened` and `reopened` it never counts. `adr-lint` reads the labels from the API with `gh pr view` on every run, never from the event, so a label added later is seen by the run its `labeled` event starts.

**Runners.** Every job, `adr-lint` and `label-reset` included, runs on the self-hosted labels `[self-hosted, rh-linux]`, `[self-hosted, rh-macos]` or, for the gate jobs (`adr-lint` and `label-reset` among them), `[self-hosted, rh-gate]` ([ADR 0079](decisions/0079-ci-and-release-jobs-run-on-self-hosted-runners-only.md)). The jobs of the merge queue's run (`pr-check` and what it needs, `full-tier`, `lint`, `changelog-notes`, `govulncheck`, `codeql` and `policy-tests`) run on `[self-hosted, mash-queue]` instead on Mergify's own draft (head branch starts with `mergify/merge-queue/`, same-repository head, author `mergify[bot]`), so queue runs do not compete with pull-request runs; with no `mash-queue` runner online they wait ([ADR 0222](decisions/0222-queue-jobs-run-on-the-mash-queue-runners.md)). Fork pull requests run there once a person approves the run; both gate workflows are safe there because they run from the base branch and execute nothing from the pull request. If no runner with the label is online, `label-reset` never starts and its check never appears, so the queue keeps the pull request out (fail closed). When Mergify closes a draft, `queue-draft-runs` cancels the draft's unfinished runs, so they stop holding runners ([ADR 0277](decisions/0277-a-closed-queue-drafts-runs-are-cancelled-and-its-advisory-jobs-use-the-queues-runners.md)); it holds `actions: write` and is no required check.

**Runners of the queue's Linux tests.** The Linux tests are the exception to `mash-queue` above: on Mergify's own draft, the two halves of `test (linux)` and `test (linux, policy)` run on `[self-hosted, mash-queue-test]`, and with no such runner online they wait ([ADR 0278](decisions/0278-the-queue-s-two-linux-test-jobs-run-on-runners-of-their-own.md)).

**Stale approvals.** Dismiss stale pull request approvals when new commits are pushed. Without it an outside contributor can get a maintainer's approval, push more code, and keep a recorded approval that no longer matches the code (approval is no longer a queue condition, [ADR 0177](decisions/0177-a-pull-request-enters-the-queue-by-itself-when-its-checks-and-codex-are-clean.md)). `.mergify.yml` dismisses approvals on an outside author's push; it skips pull requests authored by the maintainers' own login, which agents also push as,  GitHub's own setting would cover every author, but the ruleset has no pull-request rule, so it is not set.

**The `lead-review` status** ([ADR 0116](decisions/0116-the-maintainers-review-is-a-commit-status-on-the-exact-head-and-the-queue-requires-it-beside-the-label-for-one-week.md)). The reviewer's approval can still be posted as a commit status `lead-review` = success on the exact head SHA, by `scripts/lead-approve <pr>`, which needs `LEAD_LOGIN` and refuses unless `codex-review` and `label-reset` are success on that head, the caller is `LEAD_LOGIN` and `hold` is absent. scripts/lead-approve stays as an optional tool; the queue no longer requires its status. [ADR 0177](decisions/0177-a-pull-request-enters-the-queue-by-itself-when-its-checks-and-codex-are-clean.md) removed the status, the approval and the `lead-approved` label from the queue conditions and from the merge protection. `scripts/lead-approve --audit <pr>` still flags statuses from any creator other than `LEAD_LOGIN`.

### The `Mergify Merge Protections` check

The ruleset requires `Mergify Merge Protections`. `.mergify.yml` defines one `merge_protections` rule, "not held before merge", whose one condition, the one Mergify evaluates on the pull request itself, is `label != hold`. It applies to pull requests into `main` and into patch release lines and skips Mergify's own queue drafts, recognised by both their head ref (`mergify/merge-queue/<hash>`) and their author (`mergify[bot]`); a head ref alone is not enough, since any same-repository writer can name a branch that way.

**The rule holds no `check-success` condition, on purpose.** Mergify applies a rule's conditions to the queue draft's commit as merge conditions too, and `adr-lint` is skipped on a draft, so a rule that waited for `adr-lint` or `codex-review` made the queue refuse every pull request ("failing checks: adr-lint") and deadlocked it. `codex-review` and `adr-lint` are enforced by the queue's `queue_conditions` at entry and, for `adr-lint`, by the ruleset, and the `update` rule refuses any merge that is not Mergify's, so no gate is lost. `internal/release/mergify_test.go` compares the rule's label conditions with the queue conditions and fails if the rule gains a check condition.

Not verified live: whether the check goes red on a pull request that carries the `hold` label. To check, read it on such a pull request:

```sh
gh api repos/{owner}/{repo}/commits/<head-sha>/check-runs --jq '.check_runs[] | select(.name=="Mergify Merge Protections") | .conclusion'
```

It should print `failure` (not `success`), and on a queue draft it should not be `failure`.

### Residual risk: `codex-review`

Apart from `Mergify Merge Protections`, `pr-check`, `label-reset` and `adr-lint`, nothing in GitHub pins `codex-review`. It is a condition only in the queue rule of `.mergify.yml`, and Mergify's `check-success = <name>` matches a check run or commit status of that name, whoever posted it. A pull request that adds or edits a workflow can post a check (or, with a token, a status) named `codex-review`, so that check proves nothing against a pull request author who controls workflows. What holds instead:

- changes to `.github/workflows/`, `.github/actions/`, `.mergify.yml`, `scripts/adrlint/`, `internal/release/` and this file are protected paths (judged on `git diff --no-renames`, so a rename out of one counts), so `Decision: none` on them needs the reviewer's `decision-confirmed` label, and otherwise an ADR is required;
- `label-reset` and `adr-lint` run on `pull_request`, so a pull request runs its own copy; the checker they run is built from the base commit ([ADR 0223](decisions/0223-label-reset-and-adr-lint-run-on-pull-request-not-pull-request-target.md));
- nothing else is required for entry beyond the checks above (no lead approval; [ADR 0177](decisions/0177-a-pull-request-enters-the-queue-by-itself-when-its-checks-and-codex-are-clean.md)).

What would close it: require `codex-review` in the ruleset with an expected source, that is a `required_status_checks` entry with an `integration_id` (the GitHub App that must post it), as is already done for `pr-check`, `label-reset` and `adr-lint`. That is a repository-settings change, not part of any pull request.

## Other settings

- **Require linear history** (squash or rebase merges only).
- **Block force pushes and deletions** of `main`.
- **Code owners review is not required** (no CODEOWNERS file).

## Releases

Below the cutover version (`docs/release-cutover`) releases are **signed annotated tags** `vN.N.N` pushed by a maintainer at a commit on `main` (see `release.md`). From the cutover the tag is annotated and unsigned, pushed by the minting service, and the tag rulesets below carry the trust that the SSH tag signature carried before.

**Tag rulesets.** Two rulesets on `v*` tags:

- **Ruleset A (creation):** only deploy keys may create a `v*` tag.
- **Ruleset B (update and deletion):** updating and deleting a `v*` tag are blocked, with no bypass actor.

There is a single write deploy key, held by the minting service; no person and no other automation holds it. **Immutable releases** are on, so a published release's assets cannot change. These are set by a repository admin in GitHub. They are not applied or checked by this repository: the gate cannot read them, and this repository's tests do not yet verify they are applied.

## Security features

Settings > Code security: enable **Dependabot alerts** and **Dependabot security updates** (version updates are configured by `.github/dependabot.yml`), **secret scanning** with **push protection**, and **private vulnerability reporting**. CodeQL results appear under Security > Code scanning.
