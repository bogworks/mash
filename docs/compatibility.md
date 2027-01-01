# Compatibility

This page says which versions of the things mash depends on go with mash 0.7.0. Three kinds of entry are kept apart:

- **Tested** is an exact version someone ran, with the date and the record that shows it. Where the record is not in yet, the cell says so.
- **Minimum** is a floor, with the feature that needs it.
- **Expected** is a rule we state, not a run. It is a guess until someone tests it.

The runs below were made on 0.6.0 and on 0.5.9 and are not repeated on 0.6.1, 0.6.2, 0.6.3, 0.6.4, 0.6.5, 0.6.6, 0.6.7 or 0.7.0. 0.6.3 was tagged and never published; its changes are in 0.6.4. 0.6.1 is 0.6.0 plus one `mash doctor` warning; 0.6.2 changes how often an endpoint reads its lease, how it reads the directory, and the setup path, and keeps mail, keys and endpoints as they are; 0.6.3 changes how `mash inbox` and `mash read` take a credential delivery and read mail from a deleted sender, adds an experimental-features switch that is off by default, and changes some `mash status`, `mash doctor` and `mashctl` outputs, and keeps mail, keys and endpoints as they are; 0.6.4 adds `mash-mail`, a basic diagnostic mail program, and changes nothing in mail, keys or endpoints; 0.6.5 adds a count of the signals sent to Claude Code to `mash status --detail` and `mash doctor`, changes two certificate error messages, masks more of a mistyped server address, has no download for Intel Macs, and changes nothing in mail, keys or endpoints; 0.6.6 uses the record of an endpoint only if the administrator's account key signed it, so the administrator signs the records once before any session is updated, and keeps mail, keys and endpoints as they are; 0.6.7 adds `mashctl endpoint renew`, wakes an agent for the answer it asked for, saves and replaces an existing credentials or join file instead of refusing it, and needs nothing converted from 0.6.6; 0.7.0 adds a Go package for a program that wants its own mailbox, changes how `mash serve` takes waiting mail, and keeps mail, keys and endpoints as they are. On 2026-11-27 the 0.6.0 release candidate (commit `d49d7007`; the release commit `debcd2ac` differs from it only in docs, version strings and one test runner) was run in throwaway environments on Linux amd64, Linux arm64, macOS arm64 and macOS amd64 (x86_64 binaries under Rosetta): 0.5.10 and 0.6.0 exchanged mail both ways, the 0.5.10 to 0.6.0 upgrade steps passed, and a restarted endpoint refused a replayed prompt. The mixed 0.5.8 and 0.5.9 runs were made on 2026-11-25 in throwaway Linux containers (Go 1.27 image, `nats-server` 2.15.1), on a build from source of the 0.5.9 release candidate (commit `3fd115b1`). Each cell says which version it was run on. Cells marked **PENDING** are not filled in yet and make no claim.

## What 0.7.0 goes with

| Component | Tested | Minimum | Expected to work (a rule, untested) |
|---|---|---|---|
| Claude Code | Tested on 0.6.0: 2026-11-27, a real Claude Code 2.1.330 on a Debian 13 VM, with the release candidate: both plugin updates exited 0, the restarted session reported `mash v0.6.0`, the doctor tool showed no problems, mail before and after the update was delivered, and replies reached the peer (two runs, one with a clean home and one with the real home; no `claude` check on 0.6.1 or 0.6.2). Tested on 0.5.9: 2026-11-25, with a stand-in `claude` command that prints a version: 2.1.311 makes `mash doctor` fail (exit 1), 2.1.312 passes, 2.2.0 warns. Also 2026-11-25, a real Claude Code 2.1.330 on a Linux VM, with the from-source candidate: both plugins updated from 0.5.8 to 0.5.9 and a new session after the restart got mail. The other automated checks use a stand-in for Claude Code. | 2.1.312, which `mash doctor` enforces: it fails below it. `mash doctor` warns above the 2.1 series, because mash was tested with 2.1 only. | Later 2.1 versions. 2.2 or later may work; `mash doctor` warns. |
| `mash`, `mashctl` and `mash-mail` together | All built from one commit, in the automated checks. | Not stated. Install them from the same release. | Using the same release for all. |
| `mash` 0.5.10 next to `mash` 0.6.0, on one server | Tested on 0.5.10 and 0.6.0: 2026-11-27, on all four platforms below (darwin amd64 is not supported from 0.6.5), 0.5.10 reads 0.6.0 mail and 0.6.0 reads 0.5.10 mail. Not run on 0.6.1, 0.6.2, 0.6.3, 0.6.4, 0.6.5, 0.6.6, 0.6.7 or 0.7.0. Earlier, on 0.5.8 and 0.5.9: 2026-11-25, Linux amd64, one server: `mash send`, `inbox`, `read` and `who` work in both directions between a 0.5.8 endpoint and a 0.5.9 endpoint, mail reads as `verified`, exit 0 each time. | Not stated. | Nothing beyond what the runs show. |
| `mashctl` 0.5.8 and 0.5.9 on one server | Tested on 0.5.8 and 0.5.9, not yet run on 0.6.0: 2026-11-25, Linux amd64: each `mashctl` created, listed, showed and deleted endpoints made by the other, and each `mashctl doctor` ended with no problems afterwards (16 steps, all ok). | Not stated. | Use the same release for both. The upgrade is one-way; see the release notes. |
| 0.5.0 | Untested. | 0.5.0 state is not read by 0.5.9, and 0.6.0, 0.6.1, 0.6.2, 0.6.3, 0.6.4, 0.6.5, 0.6.6, 0.6.7 and 0.7.0 have not been checked against it; start a fresh deployment. | Nothing. |
| `nats-server` | 2.15.4, the version the source pins (`go.mod`), run inside the automated tests. The mixed-version runs of 2026-11-25 (0.5.8 and 0.5.9) used the older 2.15.1 on their test server. | 2.10.7, which `mash-local-nats-setup.sh` enforces. `mash` and `mashctl` themselves check no server version. | Other 2.x releases that have JetStream and operator mode. |
| Synadia Cloud | Untested. | Not stated. | Not supported ([#876](https://github.com/bogworks/mash/issues/876)). |
| SAP protocol | 0.3, the version the source declares and the only one it implements. | 0.3. | Other SAP versions: not expected to work. |
| Go toolchain (only to build from source) | 1.27.5: the automated checks use it (`go.mod`). | 1.27.5. | Later Go releases. |
| Linux, amd64 | The automated tests on the release commit. The mixed-version runs of 2026-11-25 (0.5.8 and 0.5.9) were on a Go 1.27 container image. The nightly run on the 0.5.9 candidate (commit `3fd115b1`, job `test (linux, eph)`, run 45567864348, 2026-11-25) passed. On 0.6.0 (2026-11-27, rootless Docker): mixed-version mail, the upgrade proof and the replay check passed. Not run on 0.6.1, 0.6.2, 0.6.3, 0.6.4, 0.6.5, 0.6.6, 0.6.7 or 0.7.0. | Not stated. | Any current Linux distribution. |
| Linux, arm64 | The release binary is built and checked for a reproducible build. On 0.6.0 (2026-11-27, Debian 13 VM, rootless Podman): mixed-version mail, the upgrade proof and the replay check passed. The automated tests are not run on it. Not run on 0.6.1, 0.6.2, 0.6.3, 0.6.4, 0.6.5, 0.6.6, 0.6.7 or 0.7.0. | Not stated. | Works as on amd64. |
| macOS, amd64 (Intel) | Not supported from 0.6.5 ([ADR 0256](decisions/0256-intel-macs-are-not-supported-no-darwin-amd64-build-test-or-download.md)): no download; build from source. History only: releases up to 0.6.4 had a darwin-amd64 build, and on 0.6.0 (2026-11-27, x86_64 binaries under Rosetta on an Apple silicon VM, not an Intel Mac) mixed-version mail, the upgrade proof and the replay check passed. | Not supported. | Build from source and set `MASH_BIN` ([install.md](install.md#build-from-source)); it is not tested. |
| macOS, arm64 (Apple silicon) | The automated tests on the release commit. On 0.6.0 (2026-11-27, macOS 15.7.7 arm64 in a throwaway tart VM): mixed-version mail, the upgrade proof and the replay check passed; not run on 0.6.1, 0.6.2, 0.6.3, 0.6.4, 0.6.5, 0.6.6, 0.6.7 or 0.7.0. Tested on 0.5.9: on 2026-11-25, on macOS 15.7.7 arm64 in a throwaway tart VM, from the from-source candidate (`3fd115b1`): installing 0.5.9 by rename over 0.5.8 (release files checked against their checksums) exited 0 and the running server was left alone; six numbered messages were each delivered exactly once; `mash doctor` and `mashctl doctor` exited 0 before and after; and the 0.5.9 setup script's `--start` and `--stop` worked on 0.5.8 setup files. Not run on macOS: a live Claude Code session, the plugin update (no `claude` on the VM; the Linux run covers it), the 0.5.9 installer and `--remove`. | Not stated. | Other current macOS releases. |
| Windows | Untested. | Not supported. | Does not work natively. WSL 2 with the Linux binary is expected to work. |

Notes:

- Release binaries exist for Linux on amd64 and arm64 and for macOS on arm64 (Apple silicon) only. Releases up to 0.6.4 also had macOS amd64.
- The automated tests run on the project's own machines: Linux amd64 and macOS arm64.
- Version numbers above are those we saw, not promises that other versions fail.

## Upgrading from 0.6.7 to 0.7.0

0.7.0 adds a [Go package](go-package.md) for programs that send and receive mail. Nobody has to use it.

**From 0.6.7 there is nothing to convert, and the administrator has nothing to sign or reissue.** **From 0.6.5 or earlier, first do the [0.6.6 upgrade](#upgrading-from-065-to-066).**

No command or option is removed. A waiting backlog arrives in far fewer notifications, and when `mash serve` stops, some messages it had read but not yet shown are delivered again later.

**If a program of yours is going to receive on an address where `mash serve` last ran on 0.6.6 or older**, open a session on that address on 0.7.0 once first, wait until `mash status` there says it is online, and close the session before the program takes the name. An agent host starts `mash serve`; running it yourself in a terminal is refused ([why](go-package.md#receive)).

Do these steps on each machine that has endpoints, and on each machine where you run `mashctl`:

1. Check what you run now. `mash version` says `mash v0.6.7`. Where you have endpoints, `mash doctor` ends with no problem. Where you run `mashctl`, `mashctl doctor` does too.
2. Install `mash`, `mashctl` and `mash-mail` 0.7.0 together. What the lines check, and what a failure means, is in [the steps from 0.6.4](#upgrading-from-064-to-065).

   ```sh
   BASE=https://github.com/bogworks/mash/releases/download/v0.7.0
   curl -fsSLO $BASE/install.sh -O $BASE/SHA256SUMS -O $BASE/mash.intoto.jsonl &&
   COMMIT=$(curl -fsSL -H 'Accept: application/vnd.github.sha' https://api.github.com/repos/bogworks/mash/commits/v0.7.0) &&
   gh attestation verify SHA256SUMS -R bogworks/mash --bundle mash.intoto.jsonl \
     --signer-workflow bogworks/mash/.github/workflows/release.yml --source-ref refs/tags/v0.7.0 --source-digest "$COMMIT" &&
   grep ' install.sh$' SHA256SUMS | sha256sum -c - &&
   MASH_VERSION=v0.7.0 bash install.sh
   ```

   On macOS use `shasum -a 256 -c -` instead of `sha256sum -c -`.

3. Update the plugin: `claude plugin marketplace update mash`, then `claude plugin update mash@mash`. The plugin that runs the 0.7.0 program comes out shortly after the release.
4. Restart each Claude Code session, and each `mash serve` you run yourself. An open session keeps running the old version, with its mail, until you restart it. Then ask a restarted session "which mash version is this?": it says `mash v0.7.0`. If it still says 0.6.7, you do not have the 0.7.0 plugin yet: do step 3 again later, and restart the session again.
5. Check again: `mash version` says `mash v0.7.0`. Where you have endpoints, `mash doctor` ends with no problem. Where you run `mashctl`, `mashctl doctor` does too.

## Going back from 0.7.0 to 0.6.7

Nothing to sign or reissue: the same credentials files serve.

On each machine that has endpoints, and on each machine where you run `mashctl`:

1. Stop a program of yours that holds an endpoint's name: one program holds a name at a time.
2. Install `mash`, `mashctl` and `mash-mail` 0.6.7.

   ```sh
   BASE=https://github.com/bogworks/mash/releases/download/v0.6.7
   curl -fsSLO $BASE/install.sh -O $BASE/SHA256SUMS -O $BASE/mash.intoto.jsonl &&
   COMMIT=$(curl -fsSL -H 'Accept: application/vnd.github.sha' https://api.github.com/repos/bogworks/mash/commits/v0.6.7) &&
   gh attestation verify SHA256SUMS -R bogworks/mash --bundle mash.intoto.jsonl \
     --signer-workflow bogworks/mash/.github/workflows/release.yml --source-ref refs/tags/v0.6.7 --source-digest "$COMMIT" &&
   grep ' install.sh$' SHA256SUMS | sha256sum -c - &&
   MASH_VERSION=v0.6.7 bash install.sh
   ```

   On macOS use `shasum -a 256 -c -` instead of `sha256sum -c -`.

3. Put the plugin back too. It runs its own `mash`, not the one you installed. Removing the marketplace uninstalls the plugin, so install it again:

   ```sh
   claude plugin marketplace remove mash
   claude plugin marketplace add 'bogworks/mash#plugin-v0.6.7-pin.1'
   claude plugin install mash@mash
   ```

4. Restart each Claude Code session, and each `mash serve` you run yourself.
5. Check: `mash version` says `mash v0.6.7`. Where you have endpoints, `mash doctor` ends with no problem. Where you run `mashctl`, `mashctl doctor` does too. In each session ask "which mash version is this?": it says 0.6.7.

The plugin stays on 0.6.7 until you move it. To upgrade again later, follow the upgrade steps above, but in place of step 3 run `claude plugin marketplace remove mash`, `claude plugin marketplace add bogworks/mash` and `claude plugin install mash@mash`.

Mail that a session had not yet shown when it ended arrives once in the new session, at once or within about half a minute of its start; a hook cut off while showing mail shows it again, marked as re-delivered.

Go on to 0.6.6 only if you have never used `mashctl endpoint renew`: an older `mashctl` says that a renewed key was revoked.

## Upgrading from 0.6.6 to 0.6.7

**From 0.6.6 there is nothing to convert.** **From 0.6.5 or earlier, first do the [0.6.6 upgrade](#upgrading-from-065-to-066):** the administrator signs the endpoint records once, or a newer session gets no mail.

No command or option is removed. These behave differently:

- An existing credentials or join file is replaced, not refused. `mashctl endpoint create` and `reissue` first rename the old file to `<name>.bak.<time>` and say so. A script that relied on the refusal must check for the file itself. A file holding only a private key is still never replaced ([ADR 0213](decisions/0213-protections-that-guard-only-the-person-are-warnings-and-private-keys-stay-protected.md)). An existing file is also still refused if a `.pending` file is beside it, and `reissue` without `--out` still refuses another endpoint's credentials.
- A `result` can now wake an idle agent, when it answers what that agent asked.
- Some text output is worded differently. `mash inbox` writes `(counts may be off)` where it wrote `About` before each number, and a wrong `mash` command line now ends with a `hint:` line. Scripts should use `--json`.

Update every session and every administrator machine before you use [`mashctl endpoint renew`](mashctl.md#mashctl-endpoint-renew), and do not go back to an older `mashctl` afterwards: it says that a renewed key was revoked.

Do these steps on each machine that has endpoints, and on each machine where you run `mashctl`:

1. Check what you run now. `mash version` says `mash v0.6.6`, and `mash doctor` ends with no problem. Where you run `mashctl`, `mashctl doctor` ends with no problem too.
2. Install `mash`, `mashctl` and `mash-mail` 0.6.7 together. What the lines check, and what a failure means, is in [the steps from 0.6.4](#upgrading-from-064-to-065).

   ```sh
   BASE=https://github.com/bogworks/mash/releases/download/v0.6.7
   curl -fsSLO $BASE/install.sh -O $BASE/SHA256SUMS -O $BASE/mash.intoto.jsonl &&
   COMMIT=$(curl -fsSL -H 'Accept: application/vnd.github.sha' https://api.github.com/repos/bogworks/mash/commits/v0.6.7) &&
   gh attestation verify SHA256SUMS -R bogworks/mash --bundle mash.intoto.jsonl \
     --signer-workflow bogworks/mash/.github/workflows/release.yml --source-ref refs/tags/v0.6.7 --source-digest "$COMMIT" &&
   grep ' install.sh$' SHA256SUMS | sha256sum -c - &&
   MASH_VERSION=v0.6.7 bash install.sh
   ```

   On macOS use `shasum -a 256 -c -` instead of `sha256sum -c -`.

3. Update the plugin in Claude Code: `claude plugin marketplace update mash`, then `claude plugin update mash@mash`. The plugin that runs the 0.6.7 program comes out shortly after the release.
4. Restart each Claude Code session, and each `mash serve` you run yourself. An open session keeps running the old version, with its mail, until you restart it. Then ask a restarted session "which mash version is this?": it says `mash v0.6.7`. If it still says 0.6.6, you do not have the 0.6.7 plugin yet: do step 3 again later, and restart the session again.
5. Check again: `mash version` says `mash v0.6.7`, and `mash doctor` ends with no problem. Where you run `mashctl`, `mashctl doctor` does too.

## Upgrading from 0.6.5 to 0.6.6

**The administrator signs the endpoint records once, before any session is updated.** From 0.6.6 on, `mash` and `mashctl` use the record of an endpoint only if the account's key signed it, and the records you have are not signed yet. A session on 0.6.6 has no mail until they are. Sessions on 0.6.5 keep working all the time.

On the machine where you run `mashctl`, as the user you run it as:

1. Finish any `endpoint create`, `reissue` or `delete` that was interrupted: run it again with the `mashctl` you have. The 0.6.6 `mashctl` finishes a `delete` that 0.6.5 left halfway only if it can still learn the endpoint's key, most often from its credentials file.
2. Sign the records, before you install 0.6.6: signing needs no 0.6.6 `mashctl`. With Go 1.27.5 or newer:

   ```sh
   go run github.com/bogworks/mash/scripts/signrecords@v0.6.6
   ```

   Without Go, let the official Go container build the program, and run it yourself. The container sees an empty folder and none of your keys:

   ```sh
   mkdir signrecords && docker run --rm -e CGO_ENABLED=0 -v "$PWD/signrecords:/go/bin" \
     golang:1.27.5 go install github.com/bogworks/mash/scripts/signrecords@v0.6.6
   ./signrecords/signrecords
   ```

   On a Mac add `-e GOOS=darwin -e GOARCH=arm64` before `-v`, and run `./signrecords/darwin_arm64/signrecords`. Nobody has run that on a Mac yet; if it fails there, install Go and use the first line.

3. It ends with `Signed 3 now, 0 signed before.` and exit 0. If it lists endpoints it could not sign, or stops, see [signed records](operations.md#signed-records): most often it needs the credentials file of an endpoint whose session is not running.
4. Now install 0.6.6 there, with the lines of step 2 below. Not earlier: until the records are signed, the 0.6.6 `mashctl` shows every record as damaged and `mashctl endpoint inbox` opens no mailbox, and the 0.6.6 `mash` and `mash-mail` say that the endpoint records are not signed yet.
5. `mashctl doctor` ends with no problem.

The signing command has 5 minutes. Over a slow connection that is enough for about 50 records at 250 ms per round trip (calculated, not measured). If the time runs out, run it again: it goes on where it stopped. `-timeout 30m` at the end of the line gives it longer.

If you run `mashctl` on a second machine, run the same command there once, then install 0.6.6 there too: the command records that machine's own administrator key. Do not use a 0.6.5 `mashctl` afterwards. It removes the signature of each record it writes; if that happened, sign again.

Then do these steps on each machine that has endpoints:

1. Check what you run now. `mash version` says `mash v0.6.5`, and `mash doctor` ends with no problem.
2. Install `mash`, `mashctl` and `mash-mail` 0.6.6 together. What the lines check, and what a failure means, is in [the steps from 0.6.4](#upgrading-from-064-to-065).

   ```sh
   BASE=https://github.com/bogworks/mash/releases/download/v0.6.6
   curl -fsSLO $BASE/install.sh -O $BASE/SHA256SUMS -O $BASE/mash.intoto.jsonl &&
   COMMIT=$(curl -fsSL -H 'Accept: application/vnd.github.sha' https://api.github.com/repos/bogworks/mash/commits/v0.6.6) &&
   gh attestation verify SHA256SUMS -R bogworks/mash --bundle mash.intoto.jsonl \
     --signer-workflow bogworks/mash/.github/workflows/release.yml --source-ref refs/tags/v0.6.6 --source-digest "$COMMIT" &&
   grep ' install.sh$' SHA256SUMS | sha256sum -c - &&
   MASH_VERSION=v0.6.6 bash install.sh
   ```

   On macOS use `shasum -a 256 -c -` instead of `sha256sum -c -`.

3. Update the plugin in Claude Code: `claude plugin marketplace update mash`, then `claude plugin update mash@mash`. Without the first command, Claude Code can say that mash is "already at the latest version" although there is a newer one. The plugin that runs the 0.6.6 program comes out shortly after the release.
4. Restart each Claude Code session, and each `mash serve` you run yourself. An open session keeps running the old version, with its mail, until you restart it. Do not leave one on 0.6.5: it still uses records that nobody signed. Then ask a restarted session "which mash version is this?": it says `mash v0.6.6`. If it still says 0.6.5, you do not have the 0.6.6 plugin yet: do step 3 again later, and restart the session again. It keeps its mail meanwhile.
5. Check again: `mash version` says `mash v0.6.6`, and `mash doctor` ends with no problem. If it says that the endpoint records are not signed yet, the first part of this section was not done.

## Upgrading from 0.6.4 to 0.6.5

0.6.5 keeps endpoints, keys and mail as they are. `mash status --detail` and `mash doctor` say how many signals mash has sent to Claude Code, two certificate errors say how to fix them, and more of a mistyped server address is masked, so `mashctl init` refuses an address with an `@` in its path or query. On an Intel Mac there is no 0.6.5 download, and the 0.6.5 plugin starts mash there only when `MASH_BIN` names the program to run. To stay on 0.6.4, do none of the steps below, the plugin update included. To use 0.6.5, build it from source in place of step 2 and set `MASH_BIN` before step 4 ([install.md](install.md#build-from-source)). Do the steps in this order, on each machine that has endpoints, and then on the machine where you run `mashctl`. There is nothing to do if you run 0.6.4 and do not want the new version. This upgrade has not been run between 0.6.4 and 0.6.5 endpoints on one server; the steps are those of the 0.6.2 upgrade.

1. Check what you run now. `mash version` shows the version and should say `mash v0.6.4`. `mash doctor` should end with no problem and exit 0. Where you run `mashctl`, run `mashctl doctor` too. If one of them reports a problem, fix that first; see [troubleshooting](troubleshooting.md).
2. Install the programs of 0.6.5 together, `mash`, `mashctl` and `mash-mail`, with the install script of the release. `mash-mail` is a basic diagnostic tool you may never use; the script installs it beside the others. It checks each file against the release's checksums before it installs anything. It installs into `~/.local/bin`. If your current `mash` is in another folder (`command -v mash` shows where), add `MASH_INSTALL_DIR=<that folder>` before `bash install.sh`, so the new programs replace the old ones.

   These lines need `gh` 2.102.0 or newer: `gh --version` shows yours, and [cli.github.com](https://cli.github.com/) has the current one. They verify the release's `SHA256SUMS` with `gh`, check the script against it and run it; the script then verifies the release again and checks each program before it installs anything. If any check fails, the `&&` stops everything after it. If `gh` says it does not know a command or flag, it is too old: update it and run the lines again. A `403` from the GitHub API means too many lookups from your address: try again later. Any other failure of a check, or the script's `error: the release failed verification; nothing was installed`: stop, keep the programs you have and report it as [SECURITY.md](../SECURITY.md) says. Without `gh`, [install.md](install.md#verify-what-you-download) shows how to check the checksums alone, and what that does not prove.

   ```sh
   BASE=https://github.com/bogworks/mash/releases/download/v0.6.5
   curl -fsSLO $BASE/install.sh -O $BASE/SHA256SUMS -O $BASE/mash.intoto.jsonl &&
   COMMIT=$(curl -fsSL -H 'Accept: application/vnd.github.sha' https://api.github.com/repos/bogworks/mash/commits/v0.6.5) &&
   gh attestation verify SHA256SUMS -R bogworks/mash --bundle mash.intoto.jsonl \
     --signer-workflow bogworks/mash/.github/workflows/release.yml --source-ref refs/tags/v0.6.5 --source-digest "$COMMIT" &&
   grep ' install.sh$' SHA256SUMS | sha256sum -c - &&
   MASH_VERSION=v0.6.5 bash install.sh
   ```

   On macOS use `shasum -a 256 -c -` instead of `sha256sum -c -`.

3. Update the plugin in Claude Code: `claude plugin update mash@mash`. The plugin that runs the 0.6.5 program comes out shortly after the release. Ask a session "which mash version is this?": it says `mash v0.6.5` when you have it. Until then, update again.
4. Restart each Claude Code session. Installing the new release, or updating the plugin, does not change the program that an open session uses. An open session keeps running the old version, and keeps sending and receiving mail, until you restart it. Each endpoint has its own session, so restart every one of them. If you run `mash serve` yourself, outside Claude Code, stop it with Ctrl-C, or end the process you started it as, and start `mash serve` again after installing. A new `mash serve` that replaces a still-running one of the same session waits 10 seconds before it reads mail, and the earlier one may take up to 5 seconds to notice.
5. Check again: `mash version` now says `mash v0.6.5`. Run `mash doctor` and, where you run `mashctl`, `mashctl doctor`. Each should end with no problem (a skipped check is not one; the last line counts them); a bare `mash doctor` with more than one endpoint prints one row for each and ends `No problems.` when none has one.

## Upgrading from 0.6.1 to 0.6.2

0.6.2 keeps endpoints, keys and mail as they are; it changes how often a running endpoint reads its lease (every 5 seconds, not every second), how it reads the endpoint directory, a few `mash status`, `mash doctor` and `mashctl` outputs, and how mash is set up. Do the steps in this order, on each machine that has endpoints, and then on the machine where you run `mashctl`. There is nothing to do if you run 0.6.1 and do not want the new version. This upgrade has not been run between 0.6.1 and 0.6.2 endpoints on one server; the steps are those of the 0.6.1 upgrade.

1. Check what you run now. `mash version` shows the version and should say `mash v0.6.1`. `mash doctor` should end with no problem and exit 0. Where you run `mashctl`, run `mashctl doctor` too. If one of them reports a problem, fix that first; see [troubleshooting](troubleshooting.md).
2. Install both programs of 0.6.2 together, `mash` and `mashctl`, with the install script of the release. It checks each file against the release's checksums before it installs anything. It installs into `~/.local/bin`. If your current `mash` is in another folder (`command -v mash` shows where), add `MASH_INSTALL_DIR=<that folder>` before `bash install.sh`, so the new programs replace the old ones.

   These lines need `gh` 2.102.0 or newer: `gh --version` shows yours, and [cli.github.com](https://cli.github.com/) has the current one. They verify the release's `SHA256SUMS` with `gh`, check the script against it and run it; the script then verifies the release again and checks each program before it installs anything. If any check fails, the `&&` stops everything after it. If `gh` says it does not know a command or flag, it is too old: update it and run the lines again. A `403` from the GitHub API means too many lookups from your address: try again later. Any other failure of a check, or the script's `error: the release failed verification; nothing was installed`: stop, keep the programs you have and report it as [SECURITY.md](../SECURITY.md) says. Without `gh`, [install.md](install.md#verify-what-you-download) shows how to check the checksums alone, and what that does not prove.

   ```sh
   BASE=https://github.com/bogworks/mash/releases/download/v0.6.2
   curl -fsSLO $BASE/install.sh -O $BASE/SHA256SUMS -O $BASE/mash.intoto.jsonl &&
   COMMIT=$(curl -fsSL -H 'Accept: application/vnd.github.sha' https://api.github.com/repos/bogworks/mash/commits/v0.6.2) &&
   gh attestation verify SHA256SUMS -R bogworks/mash --bundle mash.intoto.jsonl \
     --signer-workflow bogworks/mash/.github/workflows/release.yml --source-ref refs/tags/v0.6.2 --source-digest "$COMMIT" &&
   grep ' install.sh$' SHA256SUMS | sha256sum -c - &&
   MASH_VERSION=v0.6.2 bash install.sh
   ```

   On macOS use `shasum -a 256 -c -` instead of `sha256sum -c -`.

3. Update the plugin in Claude Code: `claude plugin update mash@mash`. The plugin that runs the 0.6.2 program comes out shortly after the release. Ask a session "which mash version is this?": it says `mash v0.6.2` when you have it. Until then, update again. The `mash-setup` plugin is no longer published and is not updated; if you installed it you can remove it. Setup is now a skill file in the repository.
4. Restart each Claude Code session. Installing the new release, or updating the plugin, does not change the program that an open session uses. An open session keeps running the old version, and keeps sending and receiving mail, until you restart it. Each endpoint has its own session, so restart every one of them. If you run `mash serve` yourself, outside Claude Code, stop it with Ctrl-C, or end the process you started it as, and start `mash serve` again after installing. A new `mash serve` that replaces a still-running one of the same session waits 10 seconds before it reads mail, and the earlier one may take up to 5 seconds to notice.
5. Check again: `mash version` now says `mash v0.6.2`. Run `mash doctor` and, where you run `mashctl`, `mashctl doctor`. Each should end with no problem (a skipped check is not one; the last line counts them); a bare `mash doctor` with more than one endpoint prints one row for each and ends `No problems.` when none has one.

## Upgrading from 0.6.0 to 0.6.1

0.6.1 is the same as 0.6.0 except one doctor warning, with a signed release tag; nothing changes in endpoints, keys or mail. Do the steps in this order, on each machine that has endpoints, and then on the machine where you run `mashctl`. There is nothing to do if you run 0.6.0 and do not want the new version.

1. Check what you run now. `mash version` shows the version and should say `mash v0.6.0`. `mash doctor` should end with no problem and exit 0. Where you run `mashctl`, run `mashctl doctor` too. If one of them reports a problem, fix that first; see [troubleshooting](troubleshooting.md).
2. Install both programs of 0.6.1 together, `mash` and `mashctl`, with the install script of the release. It checks each file against the release's checksums before it installs anything. It installs into `~/.local/bin`. If your current `mash` is in another folder (`command -v mash` shows where), add `MASH_INSTALL_DIR=<that folder>` before `bash install.sh`, so the new programs replace the old ones.

   These lines need `gh` 2.102.0 or newer: `gh --version` shows yours, and [cli.github.com](https://cli.github.com/) has the current one. They verify the release's `SHA256SUMS` with `gh`, check the script against it and run it; the script then verifies the release again and checks each program before it installs anything. If any check fails, the `&&` stops everything after it. If `gh` says it does not know a command or flag, it is too old: update it and run the lines again. A `403` from the GitHub API means too many lookups from your address: try again later. Any other failure of a check, or the script's `error: the release failed verification; nothing was installed`: stop, keep the programs you have and report it as [SECURITY.md](../SECURITY.md) says. Without `gh`, [install.md](install.md#verify-what-you-download) shows how to check the checksums alone, and what that does not prove.

   ```sh
   BASE=https://github.com/bogworks/mash/releases/download/v0.6.1
   curl -fsSLO $BASE/install.sh -O $BASE/SHA256SUMS -O $BASE/mash.intoto.jsonl &&
   COMMIT=$(curl -fsSL -H 'Accept: application/vnd.github.sha' https://api.github.com/repos/bogworks/mash/commits/v0.6.1) &&
   gh attestation verify SHA256SUMS -R bogworks/mash --bundle mash.intoto.jsonl \
     --signer-workflow bogworks/mash/.github/workflows/release.yml --source-ref refs/tags/v0.6.1 --source-digest "$COMMIT" &&
   grep ' install.sh$' SHA256SUMS | sha256sum -c - &&
   MASH_VERSION=v0.6.1 bash install.sh
   ```

   On macOS use `shasum -a 256 -c -` instead of `sha256sum -c -`.

3. Update the plugin in Claude Code: `claude plugin update mash@mash`. The plugin that runs the 0.6.1 program comes out shortly after the release. Ask a session "which mash version is this?": it says `mash v0.6.1` when you have it. Until then, update again.
4. Restart each Claude Code session. Installing the new release, or updating the plugin, does not change the program that an open session uses. An open session keeps running the old version, and keeps sending and receiving mail, until you restart it. Each endpoint has its own session, so restart every one of them. If you run `mash serve` yourself, outside Claude Code, stop it with Ctrl-C, or end the process you started it as, and start `mash serve` again after installing.
5. Check again: `mash version` now says `mash v0.6.1`. Run `mash doctor` and, where you run `mashctl`, `mashctl doctor`. Each should end with no problem; a bare `mash doctor` with more than one endpoint prints one row for each and ends `No problems.` when none has one.

## Upgrading from 0.5.10 to 0.6.0

This is how to move a machine that runs 0.5.10 to 0.6.0. Your endpoints, keys and mail stay where they are. The upgrade is one-way: there is no supported way back to 0.5.10. Do the steps in this order, on each machine that has endpoints, and then on the machine where you run `mashctl`.

1. Check what you run now. `mash version` shows the version. `mash doctor` should end with no problem and exit 0. On 0.5.10, if the machine has more than one endpoint, a bare `mash doctor` stops with exit status 2 and says there is more than one endpoint: run `mash doctor --endpoint <address>` for each endpoint instead, one run per endpoint. Where you run `mashctl`, run `mashctl doctor` too. If one of them reports a problem, fix that first; see [troubleshooting](troubleshooting.md).
2. Install both programs of 0.6.0 together, `mash` and `mashctl`, with the install script of the release. It checks each file against the release's checksums before it installs anything. It installs into `~/.local/bin`. If your current `mash` is in another folder (`command -v mash` shows where), add `MASH_INSTALL_DIR=<that folder>` before `bash install.sh`, so the new programs replace the old ones.

   These lines need `gh` 2.102.0 or newer: `gh --version` shows yours, and [cli.github.com](https://cli.github.com/) has the current one. They verify the release's `SHA256SUMS` with `gh`, check the script against it and run it; the script then verifies the release again and checks each program before it installs anything. If any check fails, the `&&` stops everything after it. If `gh` says it does not know a command or flag, it is too old: update it and run the lines again. A `403` from the GitHub API means too many lookups from your address: try again later. Any other failure of a check, or the script's `error: the release failed verification; nothing was installed`: stop, keep the programs you have and report it as [SECURITY.md](../SECURITY.md) says. Without `gh`, [install.md](install.md#verify-what-you-download) shows how to check the checksums alone, and what that does not prove.

   ```sh
   BASE=https://github.com/bogworks/mash/releases/download/v0.6.0
   curl -fsSLO $BASE/install.sh -O $BASE/SHA256SUMS -O $BASE/mash.intoto.jsonl &&
   COMMIT=$(curl -fsSL -H 'Accept: application/vnd.github.sha' https://api.github.com/repos/bogworks/mash/commits/v0.6.0) &&
   gh attestation verify SHA256SUMS -R bogworks/mash --bundle mash.intoto.jsonl \
     --signer-workflow bogworks/mash/.github/workflows/release.yml --source-ref refs/tags/v0.6.0 --source-digest "$COMMIT" &&
   grep ' install.sh$' SHA256SUMS | sha256sum -c - &&
   MASH_VERSION=v0.6.0 bash install.sh
   ```

   On macOS use `shasum -a 256 -c -` instead of `sha256sum -c -`.

   Optional: a server set up before 0.6.0 still has a bucket named `mash-adoption`, which nothing reads any more. To delete it, run `nats kv del mash-adoption` with the NATS administrator's credentials; leaving it does no harm.

3. Update the plugin in Claude Code: `claude plugin update mash@mash`. The plugin that runs the 0.6.0 program comes out shortly after the release. Ask a session "which mash version is this?": it says `mash v0.6.0` when you have it. Until then, update again.
4. Restart each Claude Code session. Installing the new release, or updating the plugin, does not change the program that an open session uses. An open session keeps running the old version, and keeps sending and receiving mail, until you restart it. It moves to the new version only when it restarts. The first time a session starts on 0.6.0 it checks your stored mail once before it delivers any, and `mash status` says so while it does, in two lines and with exit status 1: `<endpoint>: not ready: mail is waiting while stored mail is checked` and `hint: mash doctor`. The check is quick, so you may not see those lines; that is fine. Each endpoint has its own session, so restart every one of them. If you run `mash serve` yourself, outside Claude Code, stop it with Ctrl-C, or end the process you started it as, and start `mash serve` again after installing.
5. Check again: `mash version` now says `mash v0.6.0`. Run `mash doctor` and, where you run `mashctl`, `mashctl doctor`. Each should end with no problem. On 0.6.0 a bare `mash doctor` works with more than one endpoint: it prints a table with one row for each and ends `No problems.` when none has one.

On 2026-11-26, in a throwaway Linux container, a 0.5.10 install (release files, a local server set up by the 0.5.10 script, endpoints `acme.demo.alice` and `acme.demo.bob`) was upgraded to a build from source of main (commit `ba25c0f`) with these steps, and it worked end to end. This is a run of a from-source candidate, not of published 0.6.0 binaries: the install script ran against a local copy of the release files, and the plugins were not updated (no Claude Code in the container). The run did, in order: the checks of step 1; the install of step 2; a message sent while the old `mash serve` still ran; a restart of `mash serve`; the checks of step 5; and a message sent after the upgrade.

On 2026-11-27 the same upgrade, from the 0.5.10 release files to a build of the 0.6.0 release candidate (commit `d49d7007`), was run again in throwaway environments and passed on Linux amd64, Linux arm64 and macOS arm64: two endpoints on 0.5.10 with mail already stored, each upgraded by these steps one after the other so that for a while one ran 0.6.0 and the other 0.5.10, and every stored and new message accounted for exactly once. As before, this is a run of the candidate and not of published 0.6.0 binaries, and the plugins were not updated.

## Upgrading from 0.5.8

The upgrade is one-way; see the release notes. These runs were made for 0.5.9 and not repeated on 0.6.0. On 2026-11-25 a Linux container run, from a 0.5.8 install and a server set up by the 0.5.8 script, ran these steps and they passed: `mashctl init --config <file>` once more (it adds `signing_key_pub` to `config.json` and changes nothing else), the doctor exit codes, `mashctl status` with no server, and `mashctl init --json`. Mail kept flowing, in both directions, when a session was not restarted after the programs were replaced, and with the 0.5.8 plugin and the 0.5.9 program, and the other way round. In a real Claude Code 2.1.330 on a Linux VM (2026-11-25, from-source candidate, no marketplace refresh), `claude plugin update mash@mash` and `claude plugin update mash-setup@mash` took both plugins from 0.5.8 to 0.5.9 (exit 0, "Restart to apply changes"). After the restart a new session received mail, the doctor tool showed no problems, and a reply reached a 0.5.8 peer. The macOS run is in the macOS row of the table in "What 0.6.0 goes with".

## Run on the published releases

**PENDING** for 0.6.0, 0.6.1, 0.6.2, 0.6.3, 0.6.4 and 0.6.5: filled in after a release is published: the install on Linux and macOS, and the check of each release file against its checksum and build attestation.

## Release scripts

The release scripts, `install.sh` and `mash-local-nats-setup.sh`, are supported on Ubuntu, Debian and macOS only.

| Platform | Release scripts on 0.6.0, 0.6.1, 0.6.2, 0.6.3, 0.6.4 and 0.6.5 |
|---|---|
| Ubuntu 24.04 | Untested on 0.6.0, 0.6.1, 0.6.2, 0.6.3, 0.6.4 or 0.6.5. |
| Ubuntu 22.04 | Untested on 0.6.0, 0.6.1, 0.6.2, 0.6.3, 0.6.4 or 0.6.5. |
| Debian | **PENDING**: the 2026-11-25 runs used a Go 1.27 container image; its Debian release was not recorded. |
| macOS, arm64 | Not run on 0.6.0, 0.6.1, 0.6.2, 0.6.3, 0.6.4 or 0.6.5. On 0.5.9: the setup script's `--start` and `--stop` worked on 0.5.8 setup files (macOS 15.7.7, tart VM, 2026-11-25); the installer and `--remove` were not run. |
| Every other platform | Not supported by the scripts. Use the [setup skill](../skills/mash-setup/SKILL.md): your agent works it out. May work; not tested or supported. |

## How to report a combination that fails

Open an issue at <https://github.com/bogworks/mash/issues>. Say which versions you used (`mash version`, `claude --version`, `nats-server --version`), your operating system and architecture, and what you saw.
