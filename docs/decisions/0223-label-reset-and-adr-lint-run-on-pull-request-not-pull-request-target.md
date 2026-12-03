---
status: accepted
date: 2026-12-03
decision-makers: mash lead <!-- adrlint:allow vocabulary -->
---

# label-reset and adr-lint run on pull_request, not pull_request_target

Amends: ADR-0078, ADR-0178

## Context and Problem Statement

[ADR 0078](0078-queue-entry-needs-an-approval-or-the-lead-approved-label-that-a-push-removes.md) put `label-reset` on <!-- adrlint:allow vocabulary -->
`pull_request_target`, and [ADR 0178](0178-decision-confirmed-survives-a-push-that-leaves-the-pull-requests-own-change-unchanged.md)
kept both `label-reset` and `adr-lint` there. The reasons were that GitHub runs the workflow file from the base branch, so
a pull request cannot edit its own gate, and that the token can edit labels on a fork's pull request.

On 2 December 2026 GitHub blocked `pull_request_target` for this repository. Both workflows now fail at startup. The
queue requires `@github-actions/label-reset` and `@github-actions/adr-lint`, so no pull request can enter it.

## Decision Drivers

* The two required checks must run again, today, under their existing names (the ruleset and `.mergify.yml` name them).
* Nothing from a pull request may be built or run by a job that holds a write token.
* The gate must not get weaker without saying so.

## Considered Options

* Move both workflows to `pull_request`.
* Wait for GitHub to lift the block.
* Drop the two checks from the queue conditions and the ruleset.

## Decision Outcome

Chosen option: move both workflows to `pull_request`, with the same `types`, the same job names (`label-reset`,
`adr-lint`), the same check names and the same runner (`[self-hosted, rh-gate]`).

* `label-reset.yml` keeps `contents: read` and `checks: read` and now also declares `issues: write` beside
  `pull-requests: write`.
* Every guard stays: the `adr-lint` job-level skip for Mergify's same-repo draft (head ref `mergify/merge-queue/`, same
  repository, author `mergify[bot]`), the `synchronize`-only keep-label steps, the live label reads and the chain.
* Both workflows check out the trusted checker with an explicit `ref` of the BASE sha and `persist-credentials: false`.
  This matters more now: the default checkout under `pull_request` is the merge commit, so a checkout without a `ref`
  would be the pull request's code. There is none. `adr-lint` still checks out the head sha into `pr/` as data. The
  `allow-unsafe-pr-checkout` input was only needed under `pull_request_target` and is removed; a test refuses it in any
  workflow.
* **Same-repo pull requests** get a write token under `pull_request`, so `label-reset` removes the labels as before.
* **Fork pull requests** get a read-only token whatever `permissions` says, so `label-reset` cannot edit their labels.
  The job still reads the labels. If `lead-approved` or `decision-confirmed` is set, `gh pr edit` is refused and the job <!-- adrlint:allow vocabulary -->
  fails, so that head has no green `label-reset` and cannot enter the queue. If neither is set there is nothing to remove
  and it passes. A maintainer handles a fork pull request (lands the change through a same-repo branch, or removes the
  labels and re-runs the job). `adr-lint` needs only reads, so it runs the same for a fork.

### The trade-off

A pull request now runs its own copy of these two workflows, so a pull request that edits them gates itself. This
removes the property ADR 0078 relied on. The mitigations:

* `.github/` is an exception path ([ADR 0182](0182-pull-requests-on-exception-paths-need-the-lead-approved-label-to-queue.md), the regex in <!-- adrlint:allow vocabulary -->
  `.mergify.yml`): a pull request that touches a workflow needs
  `lead-approved`, which only the maintainer adds, after reading the diff, and `label-reset` removes it on every push. <!-- adrlint:allow vocabulary -->
* The checker (`scripts/adrlint`) is still built from the base commit and run on the pull request as data, so a pull
  request cannot change the checker that judges it.

What stays unprotected is the workflow text itself, and the exception path alone covers that.

### Consequences

* Good, because both required checks start again and the queue can move.
* Good, because job names, check names, runner and guards are unchanged, so the ruleset and `.mergify.yml` need no edit.
* Bad, because a pull request that edits `label-reset.yml` or `adr-lint.yml` is judged by its own copy; only the
  `lead-approved` exception path stands between it and the queue. <!-- adrlint:allow vocabulary -->
* Bad, because `label-reset` cannot reset the labels on a fork pull request; a maintainer must.
* Neutral, because `adr-lint.yml` loses the `allow-unsafe-pr-checkout` exception and the guard that pinned it.

### Confirmation

* `internal/release/workflows_test.go`: `TestADRLint_selfHostedRunner`, `TestADRLint_confirmationNeedsALabeledRun`.
* `internal/release/mergify_test.go`: `TestWorkflows_labelResetRemovesApprovalLabels` (trigger, types, permissions, the
  base-sha-only checkout) and the queue-check name test.
* `internal/release/workflows_adrlint_test.go`: `TestADRLint_noWorkflowSetsAllowUnsafePRCheckout` and
  `TestADRLint_noRunStepExecutesFromThePullRequestCheckout`.

## Pros and Cons of the Options

### Move both workflows to `pull_request`

* Good, because it is the supported trigger and keeps every name.
* Bad, because a pull request runs its own copy of the workflow, and a fork's token is read-only.

### Wait for GitHub to lift the block

* Good, because nothing changes in the repository.
* Bad, because nothing can queue until then.

### Drop the two checks from the queue

* Good, because the queue moves without the workflows.
* Bad, because the label reset and the decision check are the gate ADR 0078 and ADR 0178 built; removing them is a larger
  change than a trigger.

## More Information

* Amends the `pull_request_target` clauses of ADR 0078 (the reset workflow) and ADR 0178 (the workflows run on
  `pull_request_target`). [ADR 0079](0079-ci-and-release-jobs-run-on-self-hosted-runners-only.md) says `adr-lint` keeps its
  `pull_request_target` handling; that now reads `pull_request`, and the runner rule there is unchanged.
* `.github/workflows/label-reset.yml`, `.github/workflows/adr-lint.yml`, `docs/branch-protection.md`,
  `docs/security/threat-model.md`.
