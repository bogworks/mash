# Releasing mash

A release is a **tag `vN.N.N` at a candidate commit X on main** (SSH-signed below the cutover version in `docs/release-cutover`; annotated and unsigned from it up to the `signed-from` version; annotated and SSH-signed with the `mash-release` key at or above `signed-from`, the first being v0.6.2; v0.6.1 is also signed, by the same key, but its gate is the keyless one). X is built from fresh clones in different
directories with a pinned toolchain; the build is byte-reproducible and `mash version` prints
`mash v<N.N.N> (<first 7 characters of X>)`. The tag is made (see below); CI builds and drafts; the maintainer publishes after the gate.

## Publishing: one command

The cutover version (v0.4.0) and the `signed-from` version (v0.6.2) are recorded in `docs/release-cutover`. Below the cutover, the command runs on the maintainer's machine, which signs the tag with the release SSH key; at or above it, the tag is made outside the command and `release-check publish` never makes it: between the cutover and `signed-from` the minting service pushes an unsigned tag (see "Keyless releases"), and from `signed-from` the release operations make and sign the tag and the deploy key pushes it (see step 4 and "Verify a release"). In every case `gh` must be authenticated for the release repository:

    scripts/release-check publish [--wait 45m] [--not-latest] [--receipts <dir>] [--scale <file>] <version> <X>

It runs the pre-tag gate, the signed tag and push, waits for `release.yml`'s draft, runs the `--assets` gate, publishes
the draft, and verifies the published release: the latest marker, then every latest-download asset against the tagged release (digest and attested commit, AT-13; not with `--not-latest`). It finds its state from the world and resumes there, so after a
failure or an interruption you rerun the same command: no tag means the gate and the tag; a tag at X and no release
means waiting for the draft (`--wait`, default 45 minutes; it stops early if the tag's `release.yml` run failed); a
draft means the pre-tag gate (again, for a tag pushed by hand; not twice in one run), the `--assets` gate and publishing; a published release is only verified, and nothing is created. The plain publish passes `--draft=false --latest` and reads `gh release list` back, retrying briefly (5 reads, 2 s apart) for the marker to settle; a release that is not Latest after that fails with exit 4 (it is published: rerun to re-verify, or `gh release edit v<version> --latest`). Re-verifying an older, already published release without `--not-latest` fails, because it is not the latest; pass `--not-latest` to verify it that way. `--not-latest` publishes with `--draft=false --latest=false` and reads the list back the same way: one still marked latest, or missing from the list, is an error (use it for a release above every published version that must not become the repository's latest, for example a pre-release that deployments should not pick up; it does not relax the ordering gates, and a lower backport is still refused). A tag at
a commit other than X is refused and nothing is changed. The pre-tag gate also validates the `signed-from` record in `docs/release-cutover` at X (one well-formed line at or above the cutover), so a malformed record is refused before any tag is pushed. It also refuses a version that is not strictly
above the latest published release, and the same ordering checks run again immediately before publishing (another version may have been published during the asset gate; a violation is refused, exit 3). The tag is signed with `git -c gpg.format=ssh -c user.signingkey=$RELEASE_SIGNING_KEY` (an SSH public key path, default
`~/.ssh/id_ed25519.pub`; a missing file fails before any tag is made), independent of the machine's git signing
config. Before pushing, the local tag is verified against `$RELEASE_SIGNERS` (default `docs/allowed_signers`); a tag that fails is refused (exit 3), never pushed, and deleted if this run
created it. Exit 0 published and verified, 2 usage, 3 refused, 4 the command failed or timed
out (rerun to resume). The reasoning is in [decision 0001](decisions/0001-publishing-is-one-resumable-command.md).
Run one publish of a release at a time: nothing stops a second `release-check publish` of the same release while the first runs (it reads empty draft digests and refuses, which is safe, but it is not a guard). Wait for the first to exit, then rerun it to resume.
`scripts/release-check --compat [--candidate <mash>] [--evidence <file>] [--commit <sha>] [--environment <text>] <older> <newer>` (two versions, N.N.N) downloads each version's `mash` for this host, checks it against the `SHA256SUMS` of its release before running it (a mismatch or a missing digest is `could not decide`, exit 4: `<version> failed its checksum`), and runs a fixed corpus of mail both ways: the newer binary writes and the older reads, then the reverse. `--candidate` runs the given binary as the newer side instead of downloading it (the switch-on candidate is not yet published when its AT-012 receipt is needed; the version arguments stay as labels), and `--evidence` writes an AT-012 receipt (`kind` `at-012`, in the gate's own receipt schema) without changing standard output: the older and newer versions, the sha256 of the older and newer `mash` it ran, the corpus's sha256, `goos` and `goarch`, `result` (`passed`, else `failed`) and `exit_status` (3 refused, 4 could not decide, 1 error). `--commit <sha>` and `--environment <text>` fill the receipt's `commit` and `environment`. The run drives `mash` only, so the `mashctl` digests are left empty, and so are the commit and the environment when the flags are absent: the proof wrapper fills the `mashctl` digests, the commit and the environment before the file is given to the gate, which refuses a receipt with any empty field. The download repository is `$RELEASE_CHECK_REPO`, else the checkout's origin on github.com, else `bogworks/mash`. Each message must be delivered exactly once, seen both in the reader's stored inbox and in what the reader's `mash hook` shows the session (the message blocks in its `additionalContext`, counted per message; `serve` keeps running to spool the mail, and its channel notifications, which only wake an idle session, are not counted; a version without `mash hook` is judged by the stored inbox alone); a second hook run must show nothing new, and every hook run must exit 0 (a non-zero exit is an unexpected error, exit 1, not a pass). The content must come through too: the body the reader stored, and the body its hook showed in a full message block, must equal the body sent line for line (a digest shows only a first line and a size, so for it the size must match and the full body is compared in the stored copy). A failure names the first failing message and one reason (`missing`: not in the stored inbox; `delivered twice`: stored more than once, or shown to the session more than once, on one hook run or across two; `not delivered`: not stored by the writer, or stored but never shown by the hook; `corrupted`: stored or shown with the marker but not the body that was sent; or `refused: <class>`) and the corpus's sha256 is what a receipt records. Results go to standard output. It keeps its own exit codes, unlike the other release-check modes: 0 passed, 1 an unexpected error (a panic included), 2 usage, 3 refused, 4 could not decide (a version could not be downloaded).
`scripts/release-check [--receipts <dir>] <X> <version>` holds the upgrade-proof receipts (AT-011 and, for AT-012, one per platform; one JSON file each in `<dir>`) to the candidate: the gate builds all nine binaries itself (twelve before 0.6.5) and a receipt must match its digests, build configuration, `install.sh`, `SHA256SUMS`, the previous release's digests, the upgrade page's git blob id and the mail corpus's sha256; a receipt that passes but differs, or covers fewer executables or platforms than the release ships, counts as missing. From 0.6.0 (the switch-on release) the receipts are required: with no `--receipts` the gate refuses (`receipts: none given: the proofs of AT-011 and AT-012 are required from 0.6.0`), and both AT-011 and AT-012 receipts are checked. Below 0.6.0 the check runs only when `--receipts` is given, and holds the AT-011 receipts alone; without the flag the gate is unchanged. `--receipts` goes with the plain and `--consumer` forms and with `publish` (its pre-tag gate, which from 0.6.0 refuses without it, is held to the same directory); not with `--assets`. The wrapper makes a relative `--receipts` directory absolute from the directory you run it in, so it may be a relative path. Every problem is listed, a refusal exits 3, and a failure to build or read what the receipts are held to exits 4.
`scripts/release-check [--scale <file>] <X> <version>` holds the record of a scale-test run to the candidate. From 0.7.1 the record is required: with no `--scale` the gate refuses (`scale test: no record given: a passing record is required from 0.7.1`). The record must be a PASS, of commit X, with the release profile, and name exactly `mash` and `mashctl` with the sha256 of the gate's own linux/amd64 builds of X. Below 0.7.1 it is checked only when `--scale` is given. The flag goes where `--receipts` goes, and a relative file is made absolute the same way. Every problem is listed, a refusal exits 3, and a failure to build X exits 4. A missed time limit is the maintainer's decision, and that needs no switch: the gate refuses, and no flag gets round it ([ADR 0331](decisions/0331-the-pre-tag-gate-requires-a-passing-scale-test-record-from-0-7-1.md)).

Then do step 7 (record the version and commit, optional) and step 8 (pin the plugin, required).

The paragraph above describes releases below the cutover. For a release **at or above the cutover** the differences
are in "Keyless releases" below; from `signed-from` the tag is also signed (step 4).

### Keyless releases (at or above the cutover version)

The tag is annotated and unsigned. It is pushed by the minting service with a deploy key, at the maintainer's request
(tag rulesets: creation by deploy keys only, update and deletion blocked; see
[branch-protection.md](branch-protection.md)). `release-check publish` never creates a tag there: with no tag it
refuses, and the maintainer asks for the tag. There is no `SHA256SUMS.sig` and no SSH tag signature. `SHA256SUMS` is an
attested subject instead. Every attestation check pins four facts: `-R <repo>`, `--signer-workflow
<repo>/.github/workflows/release.yml`, `--source-ref refs/tags/v<version>` and `--source-digest <X>` (X is the release
commit). `release-check --assets` verifies the nine binaries (twelve before 0.6.5) (`mash`, `mashctl` and `mash-mail`, see [ADR 0148](decisions/0148-releases-build-mashctl-beside-mash-with-the-same-supply-chain-checks.md)) and `SHA256SUMS` that way and rebuilds the binaries. After
`--assets` passes, publication is `scripts/release-check publish <version> <X>` (for 0.5.6 and later: no `--not-latest`, see below): once the service's tag exists at X it
runs the pre-tag gate, `--assets` and the final checks (the sums and every attestation again) immediately before
the publish edit (`--draft=false --latest`), so the publish step is bound to what was just verified. It makes no tag and
signs nothing. Publish only with `scripts/release-check publish`; a bare `gh release edit` is not used.

**Releases are published as Latest: no `--not-latest`.** `install.sh` and the one-line install
commands download from `releases/latest/download`, so a release that is not Latest is not what they install. `release-check publish` passes `--latest` and checks the read-back itself; rerunning it re-verifies. A tag never moves: once the release is published, its page text may still be corrected with `gh release edit`, but the tag and the
assets are not changed. `--assets` compares the page with the notes at X for a draft only; a published page is still
held to the other body checks ([ADR 0290](decisions/0290-a-published-releases-page-may-differ-from-the-notes-at-its-commit.md)).

### What a keyless release does not prove

Where the tag is signed (from `signed-from`), the signature proves that the holder of the `mash-release` key made the
tag; it does not prove that the gate ran. The items below still apply.

- That a checked gate run authorized the release: only that the maintainer asked for the tag and ran the gate by hand.
- That the tag rulesets held: others could still edit them, and this repository does not verify them.
- That the published bytes are the ones the maintainer checked: the maintainer's `--assets` run is the only check.
- Anything beyond what the attestations say: that `release.yml` of this repository, at the tag and the commit X, built
  the files on the maintainers' runner ([ADR 0087](decisions/0087-release-attestations-from-our-own-runners-are-accepted-and-say-only-that-we-built-them.md)).

### Exceptions to the release process

A release made before the standard process exists is recorded here with what it skipped and what ran instead.

**v0.4.0 (exception, 2026-11-12), commit 5d907947e06cf6ebc6ff1f2827527dafe85d56f8.**

- Gate: `scripts/release-check 5d907947e06cf6ebc6ff1f2827527dafe85d56f8 0.4.0` passed (exit 0) once main's push CI on that commit was green (the first push run failed on a flaky test, `TestServeLeaseRetryFromConfig`, and passed on its rerun, attempt 2). Mail latency: urgent mail 0.14s against 0.15s for v0.3.3.
- Tag: `v0.4.0` annotated, unsigned, pushed at X by the minting service (cutover v0.4.0, [ADR 0095](decisions/0095-releases-from-the-cutover-version-are-keyless-the-tag-is-pushed-by-the-minting-service-and-attestations-replace-the-signatures.md)).
- Build: `release.yml` run 43268250316. Its `attest` job failed its exact-subject check because the persistent runner's `dist/` still held a stale SBOM from an earlier job; the check failed closed, the failed jobs were rerun, and the rerun (attempt 2) passed with exactly the four binaries and `SHA256SUMS`. The workflow now starts every job from an empty `dist` and names the subjects explicitly (pull request #491).
- Publication: `scripts/release-check publish 0.4.0 5d907947e06cf6ebc6ff1f2827527dafe85d56f8` from a clean checkout at X exited 0 ("v0.4.0 is published and verified"): tag at X, no signature, fresh build of X equal to the assets, build provenance and SBOM attestations for all four binaries, `SHA256SUMS` checked against the builds and its attestation verified; the release was then published and re-verified read-only. Published 2026-11-12T17:31:19Z.
- Skipped, as the exception says: the gate was run by hand, not in the workflow; there was no gate-run binding for the publish and no release watch; the release used the shared runners; the tag rulesets were not verified by the repository's tests.
- Not proven: that a checked gate run authorized the release; that the published bytes are the ones the maintainer checked beyond the `--assets` run; the claims in the list above.

## Signing

This section applies to releases below the cutover version. From the cutover nothing is signed: there is no
`SHA256SUMS.sig`, and `SHA256SUMS` is attested (see "Keyless releases").

The `--assets` gate signs `SHA256SUMS`, and `publish` always runs it. There is no flag to skip it. The signature is made
last: the build provenance attestations, the SBOMs and the attached build provenance are verified first, and if any of them fails
nothing is signed or uploaded (a draft that already carries a `SHA256SUMS.sig` still has them verified). Then it checks
every line of `SHA256SUMS`. Each `mash-<os>-<arch>`, `mashctl-<os>-<arch>` and `mash-mail-<os>-<arch>` line must equal a fresh, reproducible build of X made on the maintainer's
machine with the release recipe. A malformed line, a duplicate, a name that is not attached, or an attached `mash*`
asset that is not listed is refused. Then it signs with `ssh-keygen -Y sign -n mash-release` and uploads
`SHA256SUMS.sig` to the draft. It verifies the signature against `ci/release.allowed_signers` as it stands at X, before
the upload and again on the draft read back. The key is the maintainer's release key, the one that signs the tag, named the one way the tag's is: `RELEASE_SIGNING_KEY`
(default `~/.ssh/id_ed25519.pub`, signing through ssh-agent; a private key file also works). It is looked up only
when the draft has no signature yet. `RELEASE_SIGNERS` is for the tag only: the sums are checked against the committed
`ci/release.allowed_signers`. A draft that already
has a `SHA256SUMS.sig` that verifies keeps it, and the rerun needs no key. One that does not verify is refused, never
replaced. Publishing is refused unless the draft carries a verifying `SHA256SUMS.sig`, and a published release is never
amended.

### Anyone can verify a download

Releases at or above the cutover version (see `docs/release-cutover`) are not signed with a key. Each binary has a
build attestation: a statement, signed by GitHub, that this file was built from this tag by the release workflow.
Download the binary and `SHA256SUMS` from the release page, then check the checksum and the attestation (`gh` must be
installed and logged in; `<commit>` is the commit the tag points to):

```sh
REPO=bogworks/mash                                            # the repository the release came from
grep ' mash-linux-amd64$' SHA256SUMS | sha256sum -c -         # macOS: shasum -a 256 -c -
gh attestation verify mash-linux-amd64 -R "$REPO" \
  --signer-workflow "$REPO/.github/workflows/release.yml" \
  --source-ref refs/tags/v<version> --source-digest <commit>
```

Without `--source-digest` the check still proves the tag; with it, it also proves the commit. Releases below the
cutover had no attestation and used the signature instead: `ssh-keygen -Y verify -f ci/release.allowed_signers -I
release -n mash-release -s SHA256SUMS.sig < SHA256SUMS`. The reasoning is in
[decision 0042](decisions/0042-sign-sha256sums-with-sshsig.md).

## Procedure by state

The numbered steps are what the command does in each state, and the manual path when it cannot run.

1. **Candidate.** X is a commit on `main` of the release repository with CI green: `test (linux)`,
   `test (linux, policy)` and `reproducible` (all from GitHub Actions, run on the maintainers' self-hosted runners) on X
   itself. A docs-only X, whose heavy jobs are skipped, is judged by the newest commit below it on `main`'s first parent whose required checks
   ran and passed, and only when every commit between that commit and X changes documentation alone (the same definition as
   `scripts/ci-changes`; at most 50 commits back; a failed, cancelled or spoofed run, or a code commit without passing
   checks, is refused). `scripts/release-check` prints the run it accepted for each required check (name, check-run id, URL
   and commit; for a docs-only X, the tested ancestor and how many docs-only commits sit above it), and the release record
   cites those lines. The record is normally the queue run (the merge queue's test on the commit `main` fast-forwards to); the gate does not check which workflow event produced a run, so read the URL and cite a queue run, never a
   nightly or a hand-started run, since the nightly gates nothing. `test (linux, policy)` runs in the queue when policy code
   changed, and on every code change while the version in `plugin/.claude-plugin/plugin.json` has no tag yet, so the preparation commit
   and any fix after it have their policy run. The gate refuses a commit without one ([ADR 0330](decisions/0330-a-push-tests-what-it-touches-the-queue-tests-in-two-halves-and-the-policy-build-when-policy-changes.md)) ([ADR 0160](decisions/0160-macos-runs-on-tagged-releases-only-and-the-ephemeral-pilot-runs-nightly.md);
   [ADR 0180](decisions/0180-release-check-cites-the-run-it-accepted-for-each-required-check.md)). `test (macos)` runs
   on every `v*` tag (release.yml; macOS runs on tagged releases only, ADR 0160) but it is not a pre-tag check and the gate does not read it: `release-check publish` refuses (exit 3) to publish unless `test (macos)` succeeded on the tag's run (its tag-push run; a manual dispatch run is not read), which must be the run on the candidate commit (ADR 0245, amending ADR 0079). There is one exception, for a patch release (X.Y.Z with Z above 0): if the job never started on a runner in any attempt of the run (it is still queued, or it was cancelled before a runner took it), `publish --macos-not-run` publishes anyway and prints that the macOS tests did not run, with the run's address ([ADR 0323](decisions/0323-a-patch-release-may-be-published-without-the-macos-tests.md)). A job that ran and failed, was cancelled part way, is still running or is missing holds the publish with or without the flag, and the flag is refused for a minor or major release. The job runs on Apple silicon (`ARM64`) and proves darwin arm64; darwin amd64 is not built, tested or published from 0.6.5 ([ADR 0256](decisions/0256-intel-macs-are-not-supported-no-darwin-amd64-build-test-or-download.md)). A Mac runner outage therefore holds only minor and major releases; a patch release can be published with `--macos-not-run`. In either case the tag and the draft are still made, and a rerun of `publish` goes on.
2. **Prepare the release commit** (a pull request like any other, before the gate). Release preparation is where the
   shared files are written ([ADR 0068](decisions/0068-a-change-log-entry-is-a-fragment-file-and-the-adr-index-is-generated.md)):
   ```sh
   go run ./scripts/changelog assemble --version X.Y.Z --date YYYY-MM-DD   # fragments and Unreleased into CHANGELOG.md
   go run ./scripts/adrlint index --write                                    # docs/decisions/INDEX.md
   ```
   and set the `version` of `plugin/.claude-plugin/plugin.json` to `X.Y.Z`, and the supported version named in `SECURITY.md` ("currently vX.Y.Z") and its `known-` label link in "Known limits" to the same `X.Y.Z`. `assemble --dry-run` prints the section first.
   Set the release markers of the specification (`x-release` and the MCP `release` fields in `spec/`) and its `info.version` to the release's number, and regenerate the reference (`go run ./scripts/refgen`); the conformance tests in `cmd/mash` and `cmd/mashctl` name the release they hold the build to, so change that number too.
   Also add to `docs/compatibility.md` the section `## Upgrading from <previous> to X.Y.Z`, with numbered steps and the statement that an open session keeps its old version until it restarts.
   **Then replace the two placeholders.** (0.5.6 and earlier: a release's notes and its change-log section are the same text, and it opens
   with prose before any list; from 0.5.7 see "Two documents for a release" below.) ([ADR 0105](decisions/0105-a-releases-notes-are-its-change-log-section-and-open-with-a-summary-and-an-upgrading-section-and-the-release-gate-refuses-one-that-does-not.md)).
   `assemble` writes, directly under the new `## [X.Y.Z] - date` heading, a `### Summary` whose paragraph starts
   `REPLACE THIS PARAGRAPH:` and a `### Upgrading` whose sentence starts `REPLACE THIS:`, above the fragment-derived lists.
   * **Summary:** at least 40 words of paragraph text, before any list or heading. Say what the release is for and who
     should care, what changed for the user, how to verify the download, and any known limits. It is prose, not a
     shortened list of the bullets below it.
   * **Upgrading:** at least one sentence of paragraph text before any list: what an operator must do after upgrading
     (steps may follow as a list), or, when there is nothing to do, the sentence "Nothing to do."
   A release may also list the documentation it requires in `docs/release-notes/X.Y.Z.requires`, one requirement
   per line as `<file> | <phrase> | <why>` (blank lines and lines starting with `#` are ignored). The gate reads the
   file at X, never the working tree, and refuses unless each named file exists at X and contains the phrase as a
   plain, case-sensitive substring; `<why>` names the requirement and may not be empty. A malformed line is refused
   by number. With no such file there is nothing to check.
   From 0.7.0, also check that the notes name every exported name of the Go package added or changed since the last
   release. The release job checks this only after the tag is pushed, so run it here, with the previous release's tag:
   ```sh
   go run ./scripts/changelog check-api docs/release-notes/X.Y.Z.md --prev vA.B.C
   ```
   Merge it and take its merge commit as X.
3. **Gate, before tagging:** `scripts/release-check <X> <version>` (for example `… 3f2a… 0.5.6`). From 0.6.0 it needs `--receipts <dir>`, from 0.7.1 also `--scale <file>` (see "Publishing: one command"). It fetches main from
   the release repository (never a configured origin), checks X is an ancestor, reads X's check runs through `gh`
   (every page, latest run per name, from `github-actions` only), builds X twice in fresh clones, and runs the binary to
   compare `mash v<version> (<first 7 characters of X>)` exactly. Under the CI step it prints one indented line per required check
   naming the accepted run (`<name>: check run <id> <url> on <12-character commit>`); a release record cites those lines, and
   the record is the queue run, never a nightly or a hand-started run (step 1). It prints the version and commit in a neutral form, `version: <version> commit: <X>`, that any consumer can copy. Exit 0 passed, 3 refused,
   4 could not decide (gh, the network), 2 usage.
   The release repository (owner/name) is `$RELEASE_CHECK_REPO` if set, else taken from the checkout's `origin` when that
   is a github.com URL (https, `git@github.com:` or `ssh://git@github.com/`), else `bogworks/mash`. Main and the tag
   are always read from `https://github.com/<owner/name>.git`, never from origin's own URL.
   It also checks that mail reaches a fresh session no slower than in the previous release (v0.2.6 held it ~45 s
   where v0.2.5 took ~0.1 s). The previous release is the highest earlier published `vN.N.N` (a tag listed in `docs/skipped-releases.txt` is passed over), for this and every comparison below. It runs `mash serve` as the plugin's `.mcp.json` launches it (args and env), as a bare MCP
   client against an embedded NATS server, with the candidate's and the previous release's binaries, which it builds and
   downloads once for this and the plugin check. Unkinded mail to a fresh session must arrive within twice the previous
   release's time (never less than a second more), `--urgent` mail within 10 s, and `--kind fyi` mail must not wake a
   session whose hook has run (5 s). The previous release's own violations are notes. The baseline is the previous release as shipped, its binary under its own plugin's `.mcp.json` args and env. The candidate is also measured launched as the previous release's plugin launches serve (its `.mcp.json` args and env at its tag), judged as strictly as the candidate (an older plugin without `MASH_SPOOL_FROM_START` must not make mail late); that is skipped with a note when there is no previous release or its `.mcp.json` cannot be read. It adds about the previous
   release's first-mail time (up to ~45 s) to the gate, since the two are measured at once.
   It also pins the render contract: `internal/render/testdata/contract.txt` (what `render.One` and `render.Line` print
   for a fixed set of messages, which a downstream parser, such as a downstream consumer's, may depend on) must equal its
   content at the previous release, or some commit since then must have a subject starting with `render-contract:`
   (that subject lands in the release notes). Changing the file (`go test ./internal/render -run TestRenderContract
   -update`) therefore takes a `render-contract:` commit describing the change, and any downstream parser updating its fixtures.
   It runs the plugin (`hooks.json` and `.mcp.json`, with its env block) against the candidate's binary and the previous
   release's, and the previous release's plugin (read at its tag) against the candidate's binary too, since Claude Code
   updates an installed plugin only on a version change and users run an older plugin with a newer mash; a previous
   plugin that cannot be run (no `hooks.json`, an unreadable file) is a note, not a refusal.
   Before tagging v`X.Y.Z`, the `version` of `plugin/.claude-plugin/plugin.json`
   must be `X.Y.Z`: release-check refuses otherwise (naming the file), because Claude Code updates an installed plugin only on a version change.
   It refuses a candidate that still has a file under `changelog.d/` other than `README.md` ("changelog fragments were
   not assembled"), and one whose `docs/decisions/INDEX.md` differs from what `adrlint index` generates from the
   records at X ("is stale"); both are read from git at X, not the working tree, and a candidate without
   `docs/decisions/` has no index to check.
   It also refuses a candidate whose `CHANGELOG.md` at X has no `## [<version>] - date` section that opens with a
   `### Summary` (the first heading, then at least 40 words of paragraph text before the first list or heading) and a
   `### Upgrading` heading followed by at least one sentence before any list, or whose section still contains
   `REPLACE THIS`. Paragraph text is a line that is not a heading, a list item, a table row or inside a code fence. Only
   the section of the version being released is judged, and only when X records a cutover (`docs/release-cutover`) and
   the version is at or above it; below it, or with no cutover record, nothing is judged.
   It also refuses while any earlier `vN.N.N` tag has a release that is a draft or missing, unless `docs/skipped-releases.txt` at X lists that tag with a reason (a bare tag line without one does not count; publish it with `scripts/release-check publish <version> <X>` for that release, never with `gh release edit --draft=false`, which skips its gates); pre-release tags are ignored. It also refuses unless `plugin/scripts/mash.pins` at X names the newest release before this one (skipped tags aside), taken from this clone's tags and the remote's (a remote that cannot be read stops the check); step 8 below is how to pin it. The output names the release it compared with. On a release branch, take main's pin commit first (`git cherry-pick -x`).
   Before tagging, also run the two mail proofs, which release-check does not run (see "Before every release: the two mail proofs").
4. **Tag** (state: no tag). Below the cutover: `git tag -s v<version> X && git push origin v<version>` (annotated and signed; the maintainer's key). At or above the cutover and below `signed-from`: the maintainer asks the minting service to push the annotated, unsigned tag at X with its deploy key; nobody signs it. At or above `signed-from` (v0.6.2): release operations make the tag on the release host with `git tag -s v<version> X`, using the `mash-release` key (`gpg.format` ssh, `user.signingkey` set to that key), and the deploy key pushes it. In both keyless cases `release-check publish` refuses when no tag exists.
5. **CI** (state: tag at X, no release): `release.yml` guards the tag (name `vN.N.N`, annotated, X on main, and below the cutover or at or above `signed-from` an SSH signature present), builds all three programs for three platforms (linux/amd64, linux/arm64 and darwin/arm64; darwin/amd64 stopped in 0.6.5, [ADR 0256](decisions/0256-intel-macs-are-not-supported-no-darwin-amd64-build-test-or-download.md)), named `<program>-<os>-<arch>`, so `mash-linux-amd64`, `mash-linux-arm64` and `mash-darwin-arm64`, and the same for `mashctl` and `mash-mail`; `mash-mail` is a basic diagnostic mail program, and `install.sh` installs all three) twice each in
   fresh clones and fails on any mismatch, and an `attest` job
   attests build provenance for the nine binaries (see "Build provenance"). From 0.3.2 the workflow also generates a
   CycloneDX SBOM per binary and attests it, and keeps the Sigstore bundle of its build provenance attestation as `mash.intoto.jsonl` (see "SBOM and
   build provenance"). Only after all of these succeed does it create a **draft** release with the nine binaries, the nine
   `<program>-<os>-<arch>.cdx.json` SBOMs, the two scripts `install.sh` and `mash-local-nats-setup.sh` (the tagged `scripts/` files, copied unchanged by the
   `sums` job; no SBOM), `mash.intoto.jsonl`,
   `SHA256SUMS` (which lists the binaries, the two scripts and the SBOMs, in that order) and the release notes. For 0.5.6 and
   earlier the notes are the change-log section of the released version; from 0.5.7 they are `docs/release-notes/<version>.md`
   (see "Two documents for a release"). Where the notes are the change-log section (`go run ./scripts/changelog section --version X.Y.Z`), one final
   paragraph, `Full changes: [v<previous>...v<tag>](https://github.com/<repository>/compare/v<previous>...v<tag>)`, where the
   previous release comes from `scripts/notes-base` (the first release has no such line). The job fails before the draft
   exists when the version has no section or the notes fail `go run ./scripts/changelog check-notes`, which applies the opening test (and, given `--version`, the compare link and, from 0.5.7,
   the Summary and Upgrading comparison with the change log entry) the gate applies (below). Raw commit subjects are never the notes.
   A failed attestation leaves no draft; fix the cause and rerun the workflow.
6. **Gate, before publishing** (states: draft, then published, where it only verifies): `scripts/release-check --assets <version> <X>`: the remote tag exists, is annotated,
   verifies against `docs/allowed_signers` (the release key; never this machine's own git config), peels to X and is still that object after the assets were read; the release
   carries the binaries of the three programs, the two scripts `install.sh` and `mash-local-nats-setup.sh`, the nine `<program>-<os>-<arch>.cdx.json` SBOMs, `mash.intoto.jsonl` and `SHA256SUMS`: each binary equal to a fresh build of X made here, each script byte-equal to `scripts/<name>` at X (`git show X:scripts/<name>`), and `SHA256SUMS` listing the binaries, the scripts and the SBOMs (the order the `sums` job writes: binaries, scripts, SBOMs); and, for each of the nine binaries and the three scripts, `gh attestation verify <binary> -R bogworks/mash --signer-workflow bogworks/mash/.github/workflows/release.yml --source-ref refs/tags/v<version>` (build provenance) and the same with `--predicate-type https://cyclonedx.org/bom` (SBOM; the attached `<binary>.cdx.json` must equal the attested predicate) pass on the files downloaded from the release, (the SBOM check applies to the binaries only: the scripts have no SBOM) and the same with `--bundle mash.intoto.jsonl` passes on each binary and each script (and `mash.intoto.jsonl` must name `.github/workflows/release.yml` as its workflow entry point) (a missing or failing check is refused, exit 3, naming the file; there is no skip flag; this covers an older or hand-made draft that the workflow never saw, and runs only after the tag, asset and build checks passed); the release body must also pass the same opening test (a Summary and an Upgrading section, as above), hold a link containing `compare/v<previous>...v<version>` (the previous release is the highest earlier published `vN.N.N`; with none, any `/compare/v` link ending `...v<version>`), have no line ending in a parenthesized commit hash of 7 to 40 hex digits, and not contain `REPLACE THIS`. The body is judged only for a version strictly above the cutover: the cutover release itself (v0.4.0) was published before this rule and is not re-judged, and earlier ones never are. Only when all of these pass is `SHA256SUMS.sig` made, verified and uploaded (see Signing), so a draft that fails any of them is never signed. Publish only with `scripts/release-check publish`; a bare `gh release edit` is not used.
   Anyone can check a tag below the cutover the same way: `git -c gpg.ssh.allowedSignersFile=docs/allowed_signers verify-tag v<version>`.
   Every build of X uses the Go toolchain X's own `internal/release/build.go` declares. A release that is already published is re-verified with it and held to the set of binaries that `internal/release` declares at X, not the checkout's, so an older release (0.6.4, with darwin/amd64) still verifies. A candidate that is not a published release (before the tag, or a draft) is refused (exit 3) if its toolchain is not the checkout's, and a draft is always held to the checkout's set.
   At or above the cutover (keyless), the checks are the remote tag (annotated, peels to X, unchanged after the assets were read) and, for the nine binaries, the two scripts **and** `SHA256SUMS`, `gh attestation verify <file> -R bogworks/mash --signer-workflow bogworks/mash/.github/workflows/release.yml --source-ref refs/tags/v<version> --source-digest <X>`; no `SHA256SUMS.sig` is made. Then the maintainer or the lead publishes the draft with `scripts/release-check publish`; a bare `gh release edit` is not used.
7. **Record the version and commit (optional):** anyone who tracks mash releases can copy the `version: <version> commit: <X>` line the gate printed into their own records; mash prescribes no format.
   AT-13 (latest-download identity): after the latest marker, `scripts/release-check publish` fetches each `https://github.com/bogworks/mash/releases/latest/download/<asset>` of the release and compares its digest with the same asset of the tagged release. For a keyless release it also runs `gh attestation verify` on the downloaded `SHA256SUMS` with the downloaded `mash.intoto.jsonl`, pinned to the release workflow, the tag and the tag's commit. Any mismatch fails with exit 4, naming the asset and both digests. `--not-latest` skips it. Owner: the operator who ran publish. Receipt: the `latest-download: N assets of v<version> match by digest; attestation pinned to <commit> verified` line it printed, copied into the release's Gate 7 record.
8. **Pin the plugin (after publishing; required, not optional).** Run `plugin/scripts/pin-plugin <version> --attested <dir>` on the three published `mash-<os>-<arch>` binaries (four before 0.6.5) (see "Pinning the plugin after a release"), commit `plugin/scripts/mash.pins` and the `<version>-pin.1` bump of `plugin/.claude-plugin/plugin.json` by pull request, and put a row for this step in the release record.
   After each pin pull request merges, release operations create a signed tag `plugin-v<version>-pin.<n>` on the pin commit (for example `plugin-v0.6.1-pin.1`), with the same release signing key. `release.yml` does not start on it: its trigger is `tags: ['v*']`, which does not match a tag that begins `plugin-v`. This starts from 0.6.1's pin; no such tag exists before it.
   The release is done, and is reported as done, only when this tag is on GitHub and verifies. Until then the release record's row for this step stays open. The author of the pin pull request asks release operations for the tag the day it merges, naming the commit.

### Two documents for a release

From 0.5.7 a release has two documents with two jobs, and the release page is built
from `docs/release-notes/<version>.md`, not from the change log. 0.5.6 and earlier used the change-log section as the page
([ADR 0105](decisions/0105-a-releases-notes-are-its-change-log-section-and-open-with-a-summary-and-an-upgrading-section-and-the-release-gate-refuses-one-that-does-not.md)).

- **The change-log entry** in `CHANGELOG.md` is the record, 60 lines or fewer: a `### Summary` of prose, a `### Upgrading`
  section, then only the headings Added, Changed, Removed, Fixed and Security, one line per change with one pull request
  or issue link, then a one-line known-issues count with a link, and a line of links to the release notes, the compare
  view and the verify instructions. It holds no quick start, tutorial, install steps, full known-issues list or roadmap.
- **The release notes** are the reading document: Summary and Upgrading (the same sentences as the entry), why this
  release, upgrading in detail, how to verify the download, `### Known issues` (the ones a reader is most likely to meet, with a link to the full list), what is not in it and what
  comes next, the quick start, and links.

The change-log entry is judged by a 13-question rubric that must all be yes: (1) 60 lines or fewer; (2) a Summary of at
least 40 words before any list; (3) a newcomer can tell what changed for them; (4) Upgrading says what to do and names every
breaking change; (5) each line says what a user sees; (6) only the fixed headings; (7) exactly one pull request or issue link
per line, no commit hash; (8) no quick start, tutorial or install steps; (9) no roadmap text; (10) known issues are one
line with a count and a link; (11) security changes are under Security; (12) it links the release notes, the compare view
and the verify instructions; (13) no internal words. The release check judges nine of them by machine (1, 2, 4, 6, 7, 8,
9, 10 and 12) and refuses on a no; 3, 5, 11 and 13 are a reader's call in the review of the release notes.

## Patch release lines

A patch release line is a branch `release/X.Y`, for a fix to a released version when `main` holds work that is not ready to ship. Otherwise release from `main` as above. The line starts at the last released tag of X.Y (or, when a release candidate on `main` that is not yet released needs a fix, at that candidate) and is protected like `main`; its merge queue and rulesets are in [branch-protection.md](branch-protection.md#patch-release-lines).

The gate refuses a version that is not strictly above the latest published release (see [Publishing: one command](#publishing-one-command)). So a line can release only while no higher version is published.

Every fix on the line must be on `main` too: only the release text and the version may be on the line alone. Operations' tag tool, which is not in this repository, checks this and names each commit that is missing from `main`.

1. **Ask operations for the line.** They create `release/X.Y` at that tag, or at the unreleased candidate that needs the fix; creating or removing the branch is restricted to them.
   The line has the tests and the CI settings of its release, not those of `main`, so its first commits bring the settings `main` has needed since: the time limit of `test (linux)` and the runners its queue run uses. Compare `.github/workflows/ci.yml` and the packages' test times at the tag and on `main`: an older time limit can cut `test (linux)` off. Do not add a push trigger for release branches to `ci.yml`: the release check takes the checks of the merge queue's run on the commit that lands ([ADR 0289](decisions/0289-a-push-to-a-release-line-does-not-run-ci-yml.md)).
2. **Put the fix on `main` and on the line.** Both go by pull request, and both can be open at the same time. The one for the line has the base `release/X.Y` and the same queue entry conditions as one for `main`. Its checks are those of the line's own workflows.
   - Pick every commit of the fix, in order, with `git cherry-pick -x <commit>`, and keep the "(cherry picked from commit ...)" line. Then look for later corrections: `git log origin/main -- <the changed files>`.
   - A pick that applies cleanly can still need another commit. Before you push, run on the line the tests of the packages you changed, `go run ./scripts/doclint --root .` and `go run ./scripts/adrlint docs --root . --base origin/release/X.Y`. A decision record that links to records the line does not have stays on `main`; write "ADR NNNN, on main" without a link.
   - Ask for the labels as soon as the pull request is open; they do not carry over from the one for `main`. "Decision: none" on a change to a protected path needs `decision-confirmed`, and a change to an exception path of `.mergify.yml` needs `lead-approved`. A push removes `lead-approved`, and also `decision-confirmed` unless the pull request's own change is unchanged.
   - Reviewers read the picked fix again. If they find something that is wrong on `main` too, file it, name the issue in the answer, and decide whether the release can wait for it.
   - If the fix had to be changed to fit the line, say so in the pull request. A second person compares it with the original, and the request for the tag names the commit as adapted.
3. **Prepare the release** in the line's last commit (a line from an unreleased candidate has it already), as in step 2 of [Procedure by state](#procedure-by-state): change log, release notes, ADR index, and the version in `plugin/.claude-plugin/plugin.json` and `SECURITY.md`. Also add to `docs/compatibility.md` the section `## Upgrading from <previous release> to X.Y.Z`, with numbered steps and the statement that an open session keeps its old version until it restarts: the upgrade proof reads it at X. It can be in the same pull request as the fix. First `git cherry-pick -x` the commit on `main` that pinned the previous release ([Pinning the plugin after a release](#pinning-the-plugin-after-a-release)): the line starts at a tag, which is older than its own pin. A line that starts at an unreleased candidate has no pin to pick. The commit the queue lands on the line is X. The queue has already run `test (linux)` and `reproducible` on that commit.
4. **Merge the line back into `main`** by a pull request from a branch of its own: `git switch -c <branch> origin/main`, then `git merge --no-ff <X>`. Never merge `main` into the line. Do not squash or rebase: X itself must end up in `main`'s history. `main` has moved on, so conflicts are normal:
   - code, tests and workflows: keep `main`'s side (`git checkout --ours <file>`);
   - the version in `plugin/.claude-plugin/plugin.json`: keep the higher one;
   - `CHANGELOG.md`, the release notes and the upgrade sections of `docs/compatibility.md`: keep both sides;
   - `docs/decisions/INDEX.md`: generate it again with `go run ./scripts/adrlint index --write`.

   A `changelog.d/` fragment that `main` got with the fix survives this merge without a conflict, although the line has assembled it. Delete it in the merge, or the next release from `main` lists the fix again.

   Then `git diff origin/main` must show nothing but the release text, the deleted fragments and the version. Anything else is old code from the line that came back, or a fix that `main` does not have.
5. **Run the release check on X**, from a checkout of X and not of `main`: `scripts/release-check --receipts <dir> --scale <file> X X.Y.Z` (receipts are required from 0.6.0, the record of a scale-test run of X from 0.7.1). The script of each version knows the checks that version has. Before step 4 has landed it refuses with "the candidate is not an ancestor of main".
6. **Ask for the tag** `vX.Y.Z`, the new version, at X. It needs the maintainer's word. The request names the line, X and any adapted commits. The release workflow refuses a tag that is not on `main`.
7. **Publish** as for any release ([Publishing: one command](#publishing-one-command)). The line stays for the next patch.

In a trial on 24 December 2026, with one pull request into the line, the times from the push were: labels, short checks and reviews 6 minutes; answers to the review findings 4 minutes; `test (linux)` on the pull request 41 minutes, alongside those; the queue run on the line 25 minutes. The line's queue run did not wait behind `main`'s. Merging back takes one more pull request with its own checks and queue run, and the release check on X comes after that.

## Optional: check a downstream consumer

This step is for mash's maintainers who have a checkout of a downstream consumer of mash (a project that runs its own
live checks of mash). It is not part of the normal gate, and mash knows nothing about any particular consumer: the
consumer's checkout says how it is run.

`scripts/release-check --consumer <consumer checkout> <X> <version>` is the gate above plus one last step, "the
consumer's check passes against the candidate". It is **opt-in**: without the flag nothing changes, and the step can take
30+ minutes (a 2 hour limit) if the consumer starts a container and real agent sessions. The flag must be the first
argument and does not combine with `--assets`.

**The manifest.** The checkout must carry a committed file `.mash-consumer-check` in its root. Without it (or if it is
invalid, or its command is not a file) the step is exit 4, could not decide, and nothing is run. It is read from the
clone below, so an uncommitted manifest is never used. Lines are `key=value`; blank lines and `#` comments are ignored and
a value may be wrapped in single or double quotes:

| key | meaning |
| --- | --- |
| `command` | the script, a path inside the checkout, run as `sh <command> <commit> <version>` |
| `bin_env` | the variable that receives the absolute path of the binary under test |
| `plugin_env` | the variable that receives mash's plugin directory (`plugin/` of a fresh clone of X) |
| `set_env` | the variable that receives the value of `set` |
| `set` | the test set to run, the part of the consumer's tests that exercise mash |
| `results_env` | the variable that receives the path the script writes its JSONL results to |
| `marketplace_env` | optional: the variable that receives the root of that clone of X |
| `drop_env` | optional: comma-separated variables removed from the inherited environment (those the script rejects together with `set_env`) |
| `parts` | comma-separated parts of the set that must each appear in the results |

All keys but `marketplace_env` and `drop_env` are required. For example:

    command=ci/live/run.sh
    bin_env=MASH_CONSUMER_BIN
    plugin_env=MASH_CONSUMER_PLUGIN
    set_env=MASH_CONSUMER_SET
    set=mash
    results_env=MASH_CONSUMER_RESULTS
    marketplace_env=MASH_CONSUMER_MARKETPLACE
    drop_env=MASH_CONSUMER_ONLY
    parts=PartA,PartB

**The run.** mash runs the manifest's command from a fresh clone of the checkout at its HEAD commit (uncommitted changes
in the checkout never reach the run; the clone is removed afterwards), with the commit and, as the version label, the
highest `vMAJOR.MINOR.PATCH` tag reachable from the checkout (compared numerically, so v1.10.0 is above v1.9.0;
pre-release tags are ignored) as its two arguments. The candidate is handed over by the environment variables the manifest
names: the binary (X built for linux on the host's architecture; a linux host reuses the build of the plugin step), the
plugin directory and, if named, the marketplace root (a fresh clone of X, never the checkout running the gate), the set,
and the results path. The script's output streams to the terminal. No receipt variable is ever set.

**The results and exit codes.** The script writes one JSON object per line: `id`, `part`, `result` (`start`, `pass`, or
anything else for a failure) and `candidate_mash`. Exit 0 passes only if the results file exists, every part in it passed,
every line's `candidate_mash` equals the exact `bin_env` value mash passed, and every part in the manifest's `parts` appears
(a 0 with no evidence is a refusal). Exit 3 is a refusal naming the failing parts, only when a failed part can be read from
the results (a script also exits 3 for setup failures such as missing credentials, which is could not decide). Anything else
(exit 2; no consumer release tag; no or an invalid manifest; a failure to start; the limit) is exit 4, could not decide.
On the limit the script's shell, which runs in its own process group, gets TERM (a well-behaved script forwards it and
cleans up its containers); after a 10 minute grace the whole group is killed.

The results (`results.jsonl`, part logs in `results.jsonl.logs/` if the script writes them) are in a
`release-check-consumer-*` directory under the temp directory whose path is printed whatever the outcome; it is kept.
This never makes a consumer receipt: only the downstream consumer's own pin certifies, and a candidate run keeps results alone.

## Before every release: the two mail proofs

Neither CI nor `scripts/release-check` runs these. Run both before the tag, from a clean checkout of X, on a Linux
amd64 machine with network access. Each makes one container and removes it. Keep what they print with the release record.

1. **Mail scenarios:** two endpoints on a local server send, read and answer mail, one of them with
   `mash-mail`. Needs podman.

       scripts/mailmodee2e/container.sh <new or empty folder>

   Passed when it exits 0. The receipt is `out/receipt.md` in that folder, the log is `container.log`.

2. **Stored mail (AT-006, AT-018):** this tree reads mail that published releases stored, and treats repeated mail
   exactly as the previous release does. Needs docker.

       AT006_BASE=v<previous release> scripts/storedmail/at006.sh

   Passed when it prints `container result: PASS` and `AT-018 diff: IDENTICAL`. With `AT006_BASE` set, the script always
   ends with `RESULT: FAIL` and exit 1, whatever the result, so read those two lines and not the exit code. It is set
   here because the default, `origin/main`, is refused when X is the newest commit on main. If a change since the
   previous release alters the handling of repeated mail on purpose, the lines differ: name that change in the record.

## Before every release: the scale test

Run the [scale test](scale-test.md) on X, and keep its record: from 0.7.1 the gate of step 3 needs it (`--scale <file>`).

## Before a minor release: the live stranger tier

Before tagging a minor release, run the live tier of the "setups unlike ours" matrix against the
installed Claude Code. It is opt-in and spends a few short haiku turns (at most 8 turns and 5 minutes per scenario):

    MASH_LIVE_CLAUDE=1 MASH_LIVE_CLAUDE_CREDS=<path to a Claude Code .credentials.json> \
      MASH_LIVE_RECEIPT_DIR=docs/evidence/<date>-stranger-matrix-v<version> \
      go test ./cmd/mash -run LiveStranger -count=1 -v -timeout 40m

`MASH_LIVE_CLAUDE_CREDS` is copied into each scenario's isolated config (mode 0600) and deleted afterwards; no key is ever
put in the child's environment. Without it, or without `MASH_LIVE_CLAUDE=1`, the tests skip. The scenarios are L1 (plain
claude), L3 (minimal environment) and L4 (hooks disabled; it skips until the DEGRADED status line exists); L2 needs an
organisation account and always reports "not run: no organisation account". The receipt directory (a fresh temp dir if
`MASH_LIVE_RECEIPT_DIR` is unset; the path is logged) gets `timeline.log` and `RECEIPT.md` only, both scrubbed; never commit
raw streams or transcripts. Fill in the result line and the manual add-ons (VS Code, desktop app, `/clear` and `--resume`
session ids) in `RECEIPT.md`, and commit the directory. The run fails if the installed Claude Code's version, resolved
path or sha256 changes during it.

Alternatively, set `MASH_LIVE_CLAUDE_CONFIG_DIR` to an existing directory that already holds a logged-in Claude Code
config (a dedicated seat) instead of `MASH_LIVE_CLAUDE_CREDS`. Then nothing is copied: every scenario, L3 included, runs
with `CLAUDE_CONFIG_DIR` set to that directory, the plugin is installed into it at user scope, and each scenario's cleanup
runs `claude plugin uninstall mash@mash` and `claude plugin marketplace remove mash` (failures are logged, not fatal). The
directory's path is scrubbed from the receipt. It must have a single consumer for the whole run, and the tests must not
run with `-parallel`.

Or set `MASH_LIVE_CLAUDE_TOKEN_FILE` to a file that holds a token from `claude setup-token`. Then nothing is copied and
no signed-in directory is needed: each scenario gets an empty config directory of its own. The token reaches Claude Code
in its environment only. It is not on a command line, and it is scrubbed from the test's output and the receipt.

## Writing the release notes

A release's notes are its change-log section, and the release page carries the same text. They follow these ten
principles. The v0.5.0 notes are the example: <https://github.com/bogworks/mash/releases/tag/v0.5.0>. A plain-language
read by someone outside the work comes before publishing.

1. **Write for someone who doesn't know the project.**
   - Use the words a user would use, not internal names: "agent", not "endpoint".
   - Explain any term the reader needs.
   - Say what each feature is for in one sentence before how it works.
2. **Lead with what the release means for the reader.**
   - The Summary opens with one or two sentences.
   - A breaking change is said in the first line, bold, with a pointer to Upgrading.
3. **Say why, plainly and kindly, especially for removals.** If something was a misfire, say so honestly, in kind words, with what replaces it.
4. **Underpromise.**
   - Name future work only as "planned for <version>", with no dates.
   - Pick the later version when in doubt.
5. **Upgrading is a checklist, split by audience.**
   - Example split: "If you never used X: two steps." / "If you used X: the order matters."
   - Use numbered steps, each starting with the action.
   - Step 1 checks the install: write `mash doctor` and `mashctl doctor`. With several endpoints installed, a bare `mash doctor` checks every one and prints a row for each; add `--endpoint <address>` to see one endpoint's rows.
6. **Details come after the story.**
   - Group them as Added, Changed and Fixed.
   - Each bullet opens with a bold lead of a few words, then one or two short sentences.
   - Link decision records (ADRs) for whoever wants the depth.
7. **Leave out the project's own plumbing.** CI, merge queue, review process and internal roles are not release notes; they belong in the repo's history.
8. **Links work outside the repo.** Use absolute URLs pinned to the release tag, never repo-relative paths.
9. **Tell people how to trust the download.** Use one line, such as "every download has a build attestation; verify it".
10. **Keep the mechanical requirements** the release gate checks:
    - a Summary section;
    - an Upgrading section;
    - a full-changes compare link;
    - no commit lists.

The gate's mechanical checks (above) do not change.

## Pinning the plugin after a release

The launcher `plugin/scripts/mash` downloads a binary only when `plugin/scripts/mash.pins` names a version and the
sha256 of each platform binary. After the release is published:

For a keyless release (at or above the cutover), `--attested` is the documented path: download the three `mash` binaries (four before 0.6.5) (the launcher pins only `mash`; the `mashctl` binaries are not pinned) into
one directory and run `plugin/scripts/pin-plugin <version> --attested <dir> [--repo owner/name --remote <url>]`. It reads X from
`git ls-remote <origin URL> refs/tags/v<version>^{}` (the configured origin itself, or `--remote <url>`; `--repo` requires
`--remote`, since the name alone does not say where the tag lives) and refuses (exit 1, nothing written) when the
tag cannot be read or the output is not exactly one 40-hex sha. It then runs `gh attestation verify` on each binary
with `-R`, `--signer-workflow <repo>/.github/workflows/release.yml`, `--source-ref refs/tags/v<version>` and
`--source-digest <X>`, and pins the sums it computes itself. For a release below the cutover use `--sig` (refused at or above `docs/release-cutover`, and when that file is malformed, its `signed-from` record included):

1. Download the release's `SHA256SUMS` and `SHA256SUMS.sig` (the armored SSHSIG made with
   `ssh-keygen -Y sign -f <key> -n mash-release SHA256SUMS`).
2. Run `plugin/scripts/pin-plugin <version> <SHA256SUMS> --sig <SHA256SUMS.sig>`. It verifies the signature
   (`ssh-keygen -Y verify`, principal `release`, namespace `mash-release`) against `ci/release.allowed_signers` (override with
   `--signers`), validates the three assets (four before 0.6.5) and 64-hex sums, and writes `plugin/scripts/mash.pins` and also bumps `plugin/.claude-plugin/plugin.json`'s `version` to `<version>-pin.1`
   (nothing else in the manifest changes), so installed plugins update and receive the pin (Claude Code updates a plugin only when
   its version changes, ADR 0033). The next release's gate requires plugin.json to be the new tag's version again, which the
   normal pre-tag edit sets. It is idempotent.
3. Commit `plugin/scripts/mash.pins` and `plugin/.claude-plugin/plugin.json` to main through a PR.

pin-plugin fails closed: with no verification mode it exits 2, and a missing or bad signature, a signers file with no key
(`ci/release.allowed_signers`, added with the signing work in #156) or with `sk-*` hardware-token keys, a failed
attestation, a missing binary, or a manifest without a single `"version"` line exits 1 and writes nothing (neither file). `--unverified` exists for local testing only; it warns loudly
and must never be used for a release.

The plugin download (#135) must not ship in a release until signed `SHA256SUMS` (#156) or attestation (#158) is
available: pins taken from an unauthenticated `SHA256SUMS` give integrity only, not authenticity.

The pins live in their own file, `plugin/scripts/mash.pins`, beside the launcher, written by a post-release commit. The
plugin is published to its marketplace directly from the repository's `.claude-plugin/marketplace.json` and `plugin/`
directory (`claude plugin marketplace add bogworks/mash`, then `claude plugin install mash@mash`); a checkout without the
pins file is unpinned and uses `mash` from PATH.

## What makes the build reproducible

`scripts/buildrelease -src <clone> -out <file> -version <N.N.N> -commit <X>` (also used by CI) builds `./cmd/mash` with
`GOTOOLCHAIN=<toolchain> GOENV=off GOWORK=off GOFLAGS= CGO_ENABLED=0`, every other `GO*`/`CGO_*` variable removed, `-trimpath
-buildvcs=false -mod=readonly` and `-ldflags "-X …/internal/version.Version=<N.N.N> -X main.commit=<X>"` (the variable is
the one `VersionVar` names in the built source's `internal/release/build.go`; a source without it stamps
`…/internal/endpoint.Version`). The toolchain is the one `Toolchain` names in that same file (go1.27.5 here); a source that
declares none is refused. It refuses a
source tree whose HEAD is not X, that holds any untracked or ignored file, or that contains the output, and runs
`go mod download` + `go mod verify` first, so the module cache is what `go.sum` names.

The plugin launcher's own install hint uses `REPO_URL` in `plugin/scripts/mash`, a shell setting.

## Build provenance

The `attest` job attests each of the nine `dist/` binaries with `actions/attest-build-provenance` (pinned to a commit; the job,
and only that job, holds `id-token: write` and `attestations: write`). Consumers verify a downloaded binary with:

    gh attestation verify mash-linux-amd64 -R bogworks/mash --signer-workflow bogworks/mash/.github/workflows/release.yml \
      --source-ref refs/tags/v<version>

Attestations require a public repository (a private one needs GitHub Enterprise Cloud); this repository is public, so the
attestation is recorded in the public Sigstore transparency log. The `draft` job needs `attest`, so a draft exists only once provenance does: publishing can never precede
or outlive a failed attestation, and a failed attestation leaves no draft (rerun the workflow).

## SBOM and build provenance

From 0.3.2 each release adds, beside build provenance, a CycloneDX 1.5 SBOM per binary and the provenance bundle. The SBOM
(`<program>-<os>-<arch>.cdx.json`, one for each of the nine binaries) is generated from the built binary by `cyclonedx-gomod bin`, which reads the module build
information embedded in the binary, so it lists what is inside the artifact. It is attached, listed in the signed
`SHA256SUMS`, and attested with `actions/attest-sbom` (predicate type `https://cyclonedx.org/bom`). The provenance
(`mash.intoto.jsonl`) is the Sigstore bundle of the one `actions/attest-build-provenance` attestation the `attest` job
makes in-job, on the self-hosted runner, with the nine binaries and the two scripts as its subjects (and `SHA256SUMS`); the job uploads it as the `provenance`
artifact and the draft job attaches it. No reusable workflow of another repository runs: a test fails on any job-level
`uses:` outside this repository, because such a job would run on a runner this repository does not pick
([ADR 0079](decisions/0079-ci-and-release-jobs-run-on-self-hosted-runners-only.md)). mash meets SLSA v1.0 Build L2, not L3: the
attestation is made by a step inside mash's own workflow, with the signer identity of `release.yml`. The `attest` job holds
`id-token: write`, `attestations: write` and `contents: read`, and no other job but `attest-sbom` holds the signing
permissions. The release assets from 0.3.2 are the four binaries, the four `.cdx.json` files (from the release that adds `mashctl`: eight and eight, ADR 0148; from the release that adds `mash-mail`, a basic diagnostic mail program that `install.sh` installs with the other two: twelve and twelve, nine and nine from 0.6.5; from the release that adds the two scripts, also `install.sh` and `mash-local-nats-setup.sh`, [ADR 0150](decisions/0150-releases-carry-install-and-local-nats-setup-scripts-as-attested-assets.md); from the release that adds the migration script, also `mash-migrate-0.5.5.sh` (releases 0.5.8 and 0.5.9 only; 0.5.10 and later do not carry it), [ADR 0152](decisions/0152-the-release-carries-a-one-time-0-5-5-migration-script.md), removed again by [ADR 0181](decisions/0181-the-0-5-5-migration-script-and-the-refusal-of-a-0-5-5-configuration-folder-are-removed-in-0-5-10.md)), `mash.intoto.jsonl`,
`SHA256SUMS` and `SHA256SUMS.sig`. The reasoning, and what is not yet true, is in
[decision 0051](decisions/0051-releases-carry-an-sbom-per-binary-and-slsa-provenance.md) (whose isolated generator ADR 0079 replaces
with the in-job attestation).

## Policy tests on every release

The policy tests run on every release and on every change of the NATS server version mash ships with, and a failure
blocks the release. `scripts/release-check <X> <version>` runs them as one of its steps, in a fresh clone of X, under the gate's pinned Go settings (`-race` needs cgo, so `CGO_ENABLED` is the one
setting it turns back on). They need no network: the live tests start an in-process nats-server.

In v0.5.0 these tests check the internal policy engine; no command line for it ships in this release ([ADR 0129](decisions/0129-the-policy-commands-are-not-part-of-v0-5-0-and-the-engine-stays-internal-until-it-works-standalone.md)).

The list is `scripts/releasecheck/policytests.txt`, one row per test: an AT id (`AT-NNN`, required in the first field), package, test name, `required` or `pending`. The table below keeps a short label beside each id.

`go run ./scripts/releasecheck/scenarioreport` reports, from this list and `scripts/releasecheck/scenariotests.txt` (the end-to-end scenarios of the contracts), which ids have no test, no receipt for the commit or are waiting. It knows only the ids in those two files: a contract id that is missing from them is not reported. It blocks no release, and it judges policy-tag builds, not released mash.

| Label | AT id | What | Status |
| --- | --- | --- | --- |
| compile | AT-004 | the compile test over the corpus, and the no-template-function case (`TestAT004_Corpus`, `TestEndpointTemplatesHaveNoTemplateFunctions`) | required |
| shape | AT-001 | the template for the shape names no peer (`TestAT001TemplateNamesNoPeer`), and the live run against a real server (`TestLiveMatchesCheck/AT-001_shape`) | required |
| deny key | AT-003 | the live deny-key case (`TestLiveMatchesCheck/deny_key_(AT-003)`); closing mail drops the owner line, sharing restores it, and a deny holds with every user of the key carrying a deny tag (`TestAT003OwnerLineDroppedAndDenyHolds`) | required |
| deny all | AT-005 | a deny-all sender, with no allow entry or with its tags removed by a new list set, is refused everywhere and still reaches its own inbox (`TestAT005DenyAllSenderIsRefused`) | required |
| raw client | AT-020 | a raw client with tags-only credentials gets no more than its lists: the whole live run (`TestLiveMatchesCheck`), and the open reply and plumbing subjects pinned to a table (`TestAT020OpenReplyAndPlumbingSubjectsArePinned`, [threat model 5.3.1](security/threat-model.md)) | required |
| template change | AT-011 | does a template change reach open connections, against the recorded result for the shipped server (`TestAT011TemplateChangeReachesOpenConnections`) | required |
| cluster | AT-010 | the applied gate runs against a live two-server cluster, an in-process nats-server pair, with the policy applied and with a server held back (`TestAT010Live`, subtests `applied` and `held_back`) | required |

Every row is `required` now. The step can still print `pending` for a row whose test does not exist yet: it
prints a notice and does not fail, and it refuses once a test for that row exists in the tree, so the row must then be
promoted to `required`.

The step refuses (exit 3) when `go test` itself exits nonzero for a required test's package (a panic after the pass, a build failure, a timeout,
a data race report: the refusal names the package, the exit status and the last lines of stderr), when a required test fails, when it did not run (a renamed or deleted test has no started and
passed event in the `go test -json` stream, and a skip is not a pass), or when a `pending` row has a `func TestAT<NNN>`
in the tree: that row must be promoted to `required`. A unit test checks that every required row names a test that
exists, so a rename fails CI, not the release.

Run it alone, from a checkout of the commit you want to judge:

    scripts/release-check --policy-tests

It prints one `policy pass|FAIL|pending` line per AT and exits 0, 3 (refused) or 4 (go itself could not run).

When the NATS server version changes, `.github/workflows/policy-tests.yml` runs the same command: on a pull request that
changes, at all, a file that can alter module resolution (`go.mod`, `go.sum`, `go.work`, `go.work.sum` or anything under
`vendor/`: a `require` bump, a `replace`, an `exclude`, a toolchain line or a checksum can each change the NATS server the
build uses), or the list or the step; `scripts/ci-nats-version-changed` reads the changed file names, and runs the tests
when it cannot read them or the base. It also runs on every push to `main` or a `release/*` branch, so a version change that
landed is still gated. A pull request from a fork runs it too, held for a person's approval by the repository setting as for the other jobs. The job is named `policy-tests`; making it a required
status check is a repository setting a maintainer changes ([branch-protection.md](branch-protection.md)).

## Dry run

The SBOM and attestation jobs only run for a real release, so a change to the pipeline can be tried without tagging one:

    gh workflow run release.yml --ref main
    gh run watch

A `workflow_dispatch` run on `main` builds the nine binaries twice and compares them, makes the SBOMs, attests the binaries and
the SBOMs, and keeps the provenance bundle, with version `0.0.0-dryrun` at the dispatched HEAD. The `dry-run-verify` job then runs
a check that the provenance's workflow entry point is `release.yml`, `gh attestation verify` (with
`--signer-workflow` and `--source-ref refs/heads/main`) for the attached bundle (`--bundle mash.intoto.jsonl`), for build provenance and for the CycloneDX SBOM, and checks that the attested SBOM predicate equals the `.cdx.json`, as
`release-check --assets` does. The `dry-run-notes` job also runs the release-notes step (`scripts/changelog section` and `check-notes`, with the compare line) against the latest released change log section, so a change to the notes path is proven before a tag. It creates no release and no tag and uploads nothing to a release. A dispatch from any other
ref builds nothing.

A dry run is only meaningful if the verify job ran: check that `dry-run-verify` shows success, not skipped. A skipped job anywhere
in a job's `needs` chain skips everything below it unless the job has its own status-function `if`, which is why each job below
`build` has one; a green run in which `dry-run-verify` was skipped verified nothing.

Release jobs start from an empty `dist` (`rm -rf dist provenance && mkdir -p dist` is the first step of each) because the self-hosted runners are persistent and a file left by an earlier job's workspace must never reach a later one.

After ANY change to `release.yml`, run a dry run (a `workflow_dispatch` on `main`, above) and check it is green, with `dry-run-verify` showing success, before the next tag.

It does not exercise the tag guard (tag shape, signature, on main, older drafts), the maintainer's signing, the draft job or
publishing, and it does not run `release-check`. It must be green on `main` before a release that changes the pipeline is tagged.

## Verify a release

**From v0.6.1, the release tag is signed.** From a clone of the repository, check the tag, then check the downloaded files as the items below describe:

    git -c gpg.ssh.allowedSignersFile=docs/allowed_signers verify-tag v<version>
    gh attestation verify <file> -R bogworks/mash --signer-workflow bogworks/mash/.github/workflows/release.yml \
      --source-ref refs/tags/v<version> --source-digest <X>

For example, for the latest release, v0.6.2: `git -c gpg.ssh.allowedSignersFile=docs/allowed_signers verify-tag v0.6.2`, and `--source-ref refs/tags/v0.6.2` in the second command.

The first command prints `Good "git" signature` when the tag was signed by a key in `docs/allowed_signers`; the key for v0.6.1 and later is the one with fingerprint `SHA256:AtXzPvoOLeTfX05xeum8jJl6fvlmIB+BIFlun7qhQzA`. `<X>` is the commit the tag points to (`git rev-parse v<version>^{commit}`). Checking an SSH tag signature needs git 2.34 or later. Tags from v0.4.0 to v0.6.0 are not signed; v0.3.x and older were signed with the earlier key.

These commands apply to releases from 0.3.2 on. 0.3.1 and older have no SBOM and no `mash.intoto.jsonl`, and 0.3.1 is the
first release with build provenance. Download the assets of `v<version>` into one directory (for example
`gh release download v<version> -R bogworks/mash`) and run the commands from there. Each proves something different;
none of them replaces the others. For a keyless release (at or above the cutover), add `--source-digest <X>` (the release
commit) to every `gh attestation verify` below, as item 1 shows.

**1. The checksums.**

For a keyless release (at or above the cutover), verify the attestation of each of the binaries (`mash-<os>-<arch>` and, from the releases that add them, `mashctl-*` and `mash-mail-*`) and of `SHA256SUMS`, with X the release commit (`git ls-remote <remote-url> 'refs/tags/v<version>^{}'`; for mash `<owner>/<repo>` is `bogworks/mash` and `<remote-url>` is `https://github.com/bogworks/mash.git`):

    gh attestation verify <file> -R <owner>/<repo> --signer-workflow <owner>/<repo>/.github/workflows/release.yml \
      --source-ref refs/tags/v<version> --source-digest <X>
    sha256sum -c --ignore-missing SHA256SUMS

This proves `release.yml` of this repository, at the tag and commit X, built and attested these bytes; the second command ties each file to `SHA256SUMS`. There is no `SHA256SUMS.sig`. For a release below the cutover, from a checkout of mash at the tag (for `ci/release.allowed_signers`):

    ssh-keygen -Y verify -f ci/release.allowed_signers -I release -n mash-release -s SHA256SUMS.sig < SHA256SUMS
    sha256sum -c --ignore-missing SHA256SUMS

(on macOS use `shasum -a 256 -c --ignore-missing SHA256SUMS`, or compare by hand). This proves the maintainer's release key
signed these sums, and that each downloaded file matches them. Before signing, the maintainer rebuilt each binary from the
tagged commit and compared it byte for byte. It does not show who built the file or what is in it.

**2. Build provenance.**

    gh attestation verify mash-linux-amd64 -R bogworks/mash --signer-workflow bogworks/mash/.github/workflows/release.yml \
      --source-ref refs/tags/v<version>

This proves the release workflow (`release.yml`) of the `bogworks/mash` repository, run at the tag `v<version>` on a
runner the maintainers operate, built and attested these exact bytes, recorded in Sigstore. `-R` alone would accept any
workflow of the repository on any ref, so the signer workflow and the source ref are what make the check mean something.

It does not prove the runner was uncompromised or ephemeral. The release jobs run on self-hosted runners
([ADR 0079](decisions/0079-ci-and-release-jobs-run-on-self-hosted-runners-only.md)) that also run pull request jobs, so the
signature comes from a machine the maintainers operate, and you decide whether to trust the maintainers' runners. The
`--deny-self-hosted-runners` flag is not used because it would refuse every release we can make; it was dropped by decision
([ADR 0087](decisions/0087-release-attestations-from-our-own-runners-are-accepted-and-say-only-that-we-built-them.md)): for
now we attest that we did it, and people can decide if they trust us. A trusted-build mechanism is on the backlog. It also does
not prove the workflow's steps were not tampered with: that attestation is made by a step inside that workflow (SLSA v1.0
Build Level 2).

**3. SBOM.**

    gh attestation verify mash-linux-amd64 -R bogworks/mash --signer-workflow bogworks/mash/.github/workflows/release.yml \
      --source-ref refs/tags/v<version> --predicate-type https://cyclonedx.org/bom
    jq '.components | length' mash-linux-amd64.cdx.json

The first command proves the SBOM was attested for these exact bytes by the same release workflow at the same tag. The second counts the
modules listed. Any scanner that reads CycloneDX can take the file as input, for example `grype sbom:mash-linux-amd64.cdx.json`
or `osv-scanner --sbom mash-linux-amd64.cdx.json`. The SBOM lists Go modules as recorded in the binary; it is generated
and attested by mash's own workflow (Build L2-grade), and it says nothing about vulnerabilities by itself.

**4. The attached provenance.** Verify each binary against the one provenance file, offline:

    gh attestation verify mash-linux-amd64 -R bogworks/mash --signer-workflow bogworks/mash/.github/workflows/release.yml \
      --source-ref refs/tags/v<version> --bundle mash.intoto.jsonl

This proves `mash.intoto.jsonl` is the Sigstore bundle of an attestation by the release workflow at that tag, with this binary
among its subjects. Also check that the provenance names `release.yml` as its workflow entry point:

    jq -r '.dsseEnvelope.payload // .payload' mash.intoto.jsonl | base64 -d | jq '.predicate.buildDefinition.externalParameters.workflow.path'

The level met is SLSA v1.0 **Build L2**, not L3. The attestation is made by a step in mash's own workflow, so a compromised
build step would still get a genuine signature. The control beyond L2 is the two-clone reproducibility check in CI plus the
maintainer's independent rebuild before signing `SHA256SUMS`. The trust roots are GitHub's OIDC and Sigstore and the
maintainer's key. The release provenance comes from a self-hosted runner that also runs pull request jobs, so the attestation says the
maintainers' own runner built these bytes, not that a hosted or isolated builder did; `--deny-self-hosted-runners` is not
used (ADR 0087), and a trusted-build mechanism is on the backlog.

## Versions

`mash version` (and the SAP service version) is, in order: the release ldflag; the module version of a clean
`go install github.com/bogworks/mash/cmd/mash@vN.N.N`; else `0.0.0-dev` (a development build; SAP requires SemVer).

## Not covered

Public publication is `release-check publish` (or its steps by hand) and follows the gate. Every `uses:` of an action in the workflows is pinned to a full commit SHA (a test enforces it), and no job calls a reusable workflow of another repository (a test enforces that too). See decisions 0051 and 0079.

## Daily publish check

`.github/workflows/publish-check.yml` runs every day and on demand. It audits the repository with its own `github.token`
(no secret) through `scripts/publishcheck`: every `v*` tag has a release (an rc tag with none is exempt, and so is a tag
that `docs/skipped-releases.txt` lists with a reason as never published), a tag listed there has no published release
(even if the tag is gone), published non-rc releases went out in version order, and no draft is older than 2 hours. A
violation opens or updates an issue and ends the run red. Fix a missing release or a stale draft by publishing the release
or deleting the draft; fix a listed tag that has a published release by correcting the list or the release.

## New repository setup

A checklist so a new repository for this project comes up complete in one pass. Do it before the first pull request,
and tick it off in the repository's setup issue.

**GitHub settings** (Settings of the repository):

- [ ] Private vulnerability reporting: on (it is the reporting route in [SECURITY.md](../SECURITY.md)).
- [ ] Dependabot alerts and Dependabot security updates: on.
- [ ] Secret scanning with push protection: on.
- [ ] CodeQL: code scanning runs from the repository's own workflow (`.github/workflows/codeql.yml`), so the **default
      setup must be off**: GitHub refuses to process both ("CodeQL analyses from advanced configurations cannot be
      processed when the default setup is enabled").
- [ ] Actions: require approval for fork pull requests from all outside collaborators; the default workflow token is
      read-only.
- [ ] Ruleset for `main`, as specified in [branch-protection.md](branch-protection.md) (follow that file; the points
      that are easy to miss): require a pull request, with the Mergify app as the bypass actor for its tested
      fast-forward merges; require the status checks `test (linux)`, `test (linux, policy)`, `reproducible`,
      `lint`, `govulncheck`, `codeql` and `Mergify Merge Protections` (Merge Protections is only enforced once the
      ruleset requires that check), plus code scanning results; block deletion and force pushes; linear history.
      Do **not** require signed commits: contributors' and automation's commits are not all signed. (Releases below the cutover are
      signed with the key in `docs/allowed_signers`, see "Signing"; from the cutover they are keyless.)
- [ ] Repository variable `MASH_FORBIDDEN_WORDS`: the words internal to the maintainers that must not appear in the
      tree; set by the maintainers (comma-separated, whole words, case-insensitive). `adr-lint` and the standalone
      tests in `cmd/mash` read it, so the guard needs no names in the tree.
- [ ] Rulesets for `v*` tags: A, creation by deploy keys only; B, update and deletion blocked, no bypass; the single write deploy key is held by the minting service (see [branch-protection.md](branch-protection.md)).
- [ ] Immutable releases: switch on after the first release is published.

**Merge queue (Mergify):**

- [ ] Install the Mergify app on the repository.
- [ ] In its dashboard enable **both** Merge Queue and Merge Protections: `auto_merge_conditions` in `.mergify.yml`
      need Merge Protections.

**Labels:** `critical`, `pipeline`, `docs`, `hold`, `lead-approved` (optional; the queue no longer requires it or the `lead-review` commit status, [ADR 0116](decisions/0116-the-maintainers-review-is-a-commit-status-on-the-exact-head-and-the-queue-requires-it-beside-the-label-for-one-week.md), posted by `scripts/lead-approve`), `decision-confirmed`, `queued`, `dequeued`, `safe-to-review`, `security-ok`.

**Maintainer automation** (kept outside this repository; add the repository to each):

- [ ] The review watcher's checkout of the repository.
- [ ] The pull-request notifier's instance.
- [ ] The repository list of the velocity metrics.

**CI:**

- [ ] Self-hosted runners only ([ADR 0079](decisions/0079-ci-and-release-jobs-run-on-self-hosted-runners-only.md)): every
      job runs on `[self-hosted, rh-linux]`, `[self-hosted, rh-macos]` or, for the gate jobs, `[self-hosted, rh-gate]`, with no GitHub-hosted fallback. The jobs of the merge queue's run, required or not, run instead on
      `[self-hosted, mash-queue]` when the pull request head branch starts with `mergify/merge-queue/`, comes from this repository and is authored by `mergify[bot]` ([ADR 0222](decisions/0222-queue-jobs-run-on-the-mash-queue-runners.md), [ADR 0277](decisions/0277-a-closed-queue-drafts-runs-are-cancelled-and-its-advisory-jobs-use-the-queues-runners.md)), so register the `mash-queue` runners too. Register runners
      with those labels only on machines the maintainers control. Pull requests from forks run on them too, so keep the
      Actions setting that holds an outside contributor's run for a person's approval (the item above).
- [ ] Runners labelled `mash-queue-test`: in the queue, the two halves of `test (linux)` and `test (linux, policy)` run on them, not on
      `mash-queue` ([ADR 0278](decisions/0278-the-queue-s-two-linux-test-jobs-run-on-runners-of-their-own.md)).
      Without one, no code change merges.
