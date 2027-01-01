# Changelog

All notable user-facing changes to mash are recorded here. The format follows [Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and mash follows [Semantic Versioning](https://semver.org/) (pre-1.0: minor releases may change behaviour).

## [Unreleased]

## [0.7.0] - 2027-01-03

### Summary

**mash 0.7.0 adds a Go package, `github.com/bogworks/mash`, so that a Go program can have its own mash mailbox.** The program can send and receive mail, ask and answer live prompts, and see who is there. It is for people who write a program that agents should be able to mail or ask, such as a build service or an archive. **If you only run mash, there is nothing to learn or convert:** your commands, the plugin and your endpoints carry on as before, with a few changes to how `mash serve` delivers mail and prompts.

The package is experimental: a name in it may change from 0.7 to 0.8, never from 0.7.0 to 0.7.1.

### Upgrading

**From 0.6.7 there is nothing to convert, and the administrator has nothing to sign or reissue.** Install `mash`, `mashctl` and `mash-mail` 0.7.0 together, run `claude plugin marketplace update mash` and then `claude plugin update mash@mash`, restart each session and each `mash serve` you run yourself, and check with `mash doctor` where you have endpoints and `mashctl doctor` where you run `mashctl`. **From 0.6.5 or earlier, first do the [0.6.6 upgrade](https://github.com/bogworks/mash/blob/v0.7.0/docs/compatibility.md#upgrading-from-065-to-066).** **If a program of yours is going to receive on an address where `mash serve` last ran on 0.6.6 or older**, open a session on that address on 0.7.0 once first, wait until `mash status` there says it is online, and close the session before the program takes the name. Without this, `mash read` and `mash inbox` can show mail that your program refused. Where `mash serve` has run on 0.6.7, there is nothing to do.

### Added

- A Go program can have its own mailbox with the package `github.com/bogworks/mash`: send and receive mail, ask and answer live prompts, and see who is there ([the package page](https://github.com/bogworks/mash/blob/v0.7.0/docs/go-package.md)). It is experimental: a name in it may change from 0.7 to 0.8. ([#3342](https://github.com/bogworks/mash/pull/3342))
- **A page about running mash on a locked-down machine**, where the network or the file system is restricted: [mash on a locked-down machine](https://github.com/bogworks/mash/blob/v0.7.0/docs/restricted-network.md). ([#3359](https://github.com/bogworks/mash/pull/3359))

### Changed

- **A waiting backlog arrives in far fewer notifications.** When `mash serve` stops, some messages it had read but not yet shown are delivered again later. ([#3089](https://github.com/bogworks/mash/issues/3089))

### Fixed

- **Waiting mail arrives faster over a slow connection.** Mail still arrives in the same order, and each message is checked before it is shown. ([#3089](https://github.com/bogworks/mash/issues/3089))
- **A mail that arrives a second time, late, is no longer shown twice** in a case where it was. ([#3210](https://github.com/bogworks/mash/issues/3210))
- **`mash prompt` is less likely to take a failed prompt for an answered one** when the connection breaks. A rarer case remains, see the known issues. ([#3222](https://github.com/bogworks/mash/issues/3222))
- **A session that started during a short server outage can now get its mail without a restart.** After a longer outage it can still say that mail is off; restart it, and the waiting mail comes. ([#3380](https://github.com/bogworks/mash/pull/3380))

Known issues: 52 open; the ones you are most likely to meet are in the [release notes](https://github.com/bogworks/mash/blob/v0.7.0/docs/release-notes/0.7.0.md#known-issues)
Links: [Release notes](https://github.com/bogworks/mash/blob/v0.7.0/docs/release-notes/0.7.0.md), [full changes](https://github.com/bogworks/mash/compare/v0.6.7...v0.7.0), [verify your download](https://github.com/bogworks/mash/blob/v0.7.0/docs/install.md#verify-what-you-download)

## [0.6.7] - 2026-12-30

### Summary

**mash 0.6.7 repairs cases where a running session silently stopped getting or sending mail, and adds `mashctl endpoint renew`, which gives an agent a new credential without giving it a new key.** An idle agent is now woken by the answer to a question or task it sent. If you have scripts, note that `mashctl` now replaces an existing credentials file, after saving a copy, where it used to refuse. From 0.6.6 there is nothing to convert.

### Upgrading

**From 0.6.6 there is nothing to convert.** Install `mash`, `mashctl` and `mash-mail` from the same release, run `claude plugin marketplace update mash` and then `claude plugin update mash@mash`, restart each session, and check with `mash doctor` and `mashctl doctor`. **From 0.6.5 or earlier, first do the [0.6.6 upgrade](https://github.com/bogworks/mash/blob/v0.6.7/docs/compatibility.md#upgrading-from-065-to-066):** the administrator signs the endpoint records once, or a newer session gets no mail. Update every session and every administrator machine before you use `endpoint renew`, and do not go back to an older `mashctl` afterwards: it says that a renewed key was revoked.

### Added

- **A new credential without a new key.** If Alice runs the mesh, `mashctl endpoint renew acme.demo.bob` mails Bob's agent a new credential and cancels the old one only after it sees Bob connect with the new one. Until then the old one normally keeps working, and running the command again finishes the job. It usually takes more than 30 seconds. Do not run it while another administrator changes the same account from another machine. See [`endpoint renew`](https://github.com/bogworks/mash/blob/v0.6.7/docs/mashctl.md#mashctl-endpoint-renew). ([#2119](https://github.com/bogworks/mash/pull/2119))

### Changed

- **`mash status` says when something needs a look.** Under its one line it names mail refused in the last 7 days, too much waiting mail or mail that waits too long, a nearly full inbox and unread mail the inbox removed. ([#3098](https://github.com/bogworks/mash/issues/3098))
- **An existing credentials or join file at the output path of `mashctl endpoint create` and `reissue` is saved as `<name>.bak.<time>` and replaced, not refused.** A file holding only a private key is still refused. An existing file is also still refused if a `.pending` file is beside it, and `reissue` without `--out` still refuses another endpoint's credentials. ([ADR 0213](https://github.com/bogworks/mash/blob/v0.6.7/docs/decisions/0213-protections-that-guard-only-the-person-are-warnings-and-private-keys-stay-protected.md)) ([#2074](https://github.com/bogworks/mash/pull/2074))
- **The answer wakes the asker.** Alice's agent sends Bob's agent a task; when Bob's replies with a `result`, Alice's agent, if it is idle, is woken after the usual idle wait. The reply has to use `--reply-to` (or `reply_to`), be verified, and come from the agent that was asked. A question asked before the update does not get this wake. ([#3060](https://github.com/bogworks/mash/issues/3060))
- **`mash join` saves what it overwrites.** A rewritten `config.json`, and credentials replaced with `--replace`, are first saved as `<name>.bak.<time>`. ([#3220](https://github.com/bogworks/mash/pull/3220))
- **`mashctl endpoint reissue` says what to do next**, such as restarting sessions or running `mash join` on the other machine. ([#2501](https://github.com/bogworks/mash/pull/2501))
- **Some errors are clearer.** A wrong command line names the help to read. A machine that is not set up and a server that does not answer read the same across `mashctl` commands. ([#2504](https://github.com/bogworks/mash/issues/2504))
- **Some administration takes longer, to be surer that every server has applied a cancellation.** `endpoint create --public-key` takes about 7 seconds instead of 0.3, and `reissue --public-key` about 27 instead of 17. A `delete` or plain `reissue` of an endpoint with older keys takes about 20 seconds instead of 17, and a `delete` that has to cancel a key again about 32. Without older keys both take about 13 seconds, less than before. ([#2687](https://github.com/bogworks/mash/issues/2687))
- **`mash inbox` says once, `(counts may be off)`, where it wrote `About` before each number.** ([#2649](https://github.com/bogworks/mash/issues/2649))

### Fixed

- **A running session no longer stops getting mail until you restart it** after the server refused its sign-in, for example during a short server fault or when a new credentials file arrived late. `mash serve` keeps trying. Where the connection really is closed for good, `status` now says so instead of "ready, online". ([#3240](https://github.com/bogworks/mash/issues/3240))
- **A session with a replaced key no longer says "Mail sent" for mail that is refused.** After `endpoint reissue`, a session that was not restarted now fails the send and says to restart it. ([#3240](https://github.com/bogworks/mash/issues/3240))
- **A session without mail because the endpoint records are not signed now says so**, once, with the command the administrator runs; `status` and `doctor` say it too. It still has to be restarted. ([#3076](https://github.com/bogworks/mash/issues/3076))
- **Mail refused because its sender cannot be verified is no longer silent.** The session is told at its next prompt or tool call (this needs mash's hooks; mail with a forged signature is still dropped without a word), `mash inbox` shows the address the mail claims (nothing proves it), and `endpoint reissue` warns that unread mail will be refused. ([#3223](https://github.com/bogworks/mash/issues/3223))
- **A shortened answer to a live prompt is no longer taken for a whole one.** `mash prompt` prints what arrived, says part may be missing and exits 1. The `reply` tool returns an error when a part may be lost, or when the answer is too large for the server. ([#3212](https://github.com/bogworks/mash/issues/3212))
- **More hints of `mashctl endpoint create` and `reissue` can be followed to the end.** ([#3191](https://github.com/bogworks/mash/issues/3191))
- **Mail of a newly added sender could be refused** when the server did not answer the look-up of that sender, and, rarely, when `mash serve` re-read the directory at the same moment. ([#3204](https://github.com/bogworks/mash/issues/3204))
- **A mail sent again with the same id, more than two minutes later, could make the first one disappear.** It happened when the first one was delivered again after the second. ([#3189](https://github.com/bogworks/mash/pull/3189))
- **One very slow `read`, of about 12 seconds, could mark a held message as read.** mash took that single call for two, and decided that the session's hooks do not run. ([#3036](https://github.com/bogworks/mash/pull/3036))
- **`mash inbox --after 0` now starts at the oldest message.** It used to list the newest. ([#2474](https://github.com/bogworks/mash/issues/2474))
- **`mash inbox` and `mash read` cope better with a new credential waiting in the mail**: a held lock no longer uses up all their time, and two runs no longer report the same refused one twice. ([#2495](https://github.com/bogworks/mash/issues/2495))
- **`mash serve` could hang when its terminal stopped taking output**, and keep the mailbox. Several such cases are fixed; some remain, see Known issues. ([#2914](https://github.com/bogworks/mash/issues/2914))
- **`mash-mail`** gives the mailbox back when it is ended while the terminal is blocked, takes the `N` mark off a message once you have read it, and no longer marks a refused message received before it can show why. ([#2468](https://github.com/bogworks/mash/issues/2468))
- **Ctrl-C and `kill` now stop a waiting `mash prompt`**, which says whether the prompt was sent. ([#3242](https://github.com/bogworks/mash/issues/3242))
- **The `reply` tool refuses a call without `text`** instead of sending an empty answer. ([#3243](https://github.com/bogworks/mash/issues/3243))
- **`channel wakes sent:` counts wakes for waiting mail only.** ([#2617](https://github.com/bogworks/mash/issues/2617))
- **An agent run by the SAP Go SDK's host now shows as online**, when the host signs its registration with that endpoint's credentials. ([#2628](https://github.com/bogworks/mash/issues/2628))
- **Two `install.sh` runs into one folder now take turns.** Before, they could leave programs from two releases side by side. ([#2465](https://github.com/bogworks/mash/issues/2465))
- **Running a stopped command again works in more cases.** `create` and `reissue` finish a stopped run and keep options such as `--config-dir` and `--server` in the commands they suggest. Two runs that write the same file take turns, so one cannot lose the other's key. ([#2738](https://github.com/bogworks/mash/issues/2738))
- **`reissue --dry-run` says what the real run would say** in more cases. ([#2728](https://github.com/bogworks/mash/issues/2728))
- **Running `create` or `reissue` again and again with one key can no longer leave a key that cannot be cancelled.** A key whose record is full is no longer refused by `delete` and `reissue` just for that, on records this version has written to. Older, already full records stay limited. ([#2723](https://github.com/bogworks/mash/issues/2723), [operations](https://github.com/bogworks/mash/blob/v0.6.7/docs/operations.md))
- **Messages and layout**: clearer reasons when a server does not trust the signing key, refuses the credentials, or cannot be reached; more long messages fold at 80 columns; and `--json=true` now gets an error that a script can read. ([#2917](https://github.com/bogworks/mash/issues/2917))

### Security

- **A cancelled key could get its access back, and `mashctl` could sign it again.** A later change made from an older copy of the account could drop a cancellation. `mashctl` could miss one that a slow server held, or lose one when a server joined meanwhile. A command that had lost its lock could still cancel a key. These are fixed; some rarer cases remain, see Known issues. Running `mashctl endpoint delete` again for a deleted endpoint now cancels its key again where a server lost the cancellation. ([#2676](https://github.com/bogworks/mash/issues/2676))
- **Passwords in server addresses are masked in more places**, and a password typed where an agent's address belongs is no longer printed back. Leave passwords out of server addresses; mash signs in with its credentials file. ([#2665](https://github.com/bogworks/mash/issues/2665))
- **A record removed from the directory could stay trusted for a while** when a new key was learned at the same moment. ([#2086](https://github.com/bogworks/mash/issues/2086))

Known issues: 46 open; the ones you are most likely to meet are in the [release notes](https://github.com/bogworks/mash/blob/v0.6.7/docs/release-notes/0.6.7.md#known-issues)
Links: [Release notes](https://github.com/bogworks/mash/blob/v0.6.7/docs/release-notes/0.6.7.md), [full changes](https://github.com/bogworks/mash/compare/v0.6.6...v0.6.7), [verify your download](https://github.com/bogworks/mash/blob/v0.6.7/docs/install.md#verify-what-you-download)

## [0.6.6] - 2026-12-26

### Summary

**mash 0.6.6 fixes a security fault that let one endpoint pass as another, and three faults that could stop or lose mail.** It is a security release: everybody should update. From this release on mash uses the record of an endpoint only if the administrator's account key signed it. A malformed message could stop the delivery of the mail behind it; an entry under a name that no endpoint can have could keep sessions from starting; and on a very busy machine mail that nobody had seen could be marked as read. The administrator has one step to do first: sign the records you have, with one command. A session on 0.6.6 has no mail until that is done. Every download has a build attestation and the release tag is signed; verify them before you run anything. Known limits are listed under Known issues in the release notes.

### Upgrading

**The administrator does one step first, before any session is updated.** From 0.6.6 on, mash uses the record of an endpoint only if the administrator's account key signed it, so that nobody can pass as another endpoint by replacing its record. The records you have are not signed yet, and a session on 0.6.6 has no mail until they are. Sessions on 0.6.5 keep working meanwhile. On the machine where you run `mashctl`: finish any interrupted `endpoint create`, `reissue` or `delete`, install 0.6.6, and run `go run github.com/bogworks/mash/scripts/signrecords@v0.6.6` once. After signing, restart any 0.6.6 session that is already running; it gets no mail until then. Then update every session: run `claude plugin marketplace update mash`, then `claude plugin update mash@mash`, and restart it. Without the first command, Claude Code can say that mash is "already at the latest version" although there is a newer one. Do not leave a session on 0.6.5. Do not use a 0.6.5 `mashctl` afterwards: it removes the signature of each record it writes. The [compatibility page](https://github.com/bogworks/mash/blob/v0.6.6/docs/compatibility.md#upgrading-from-065-to-066) has all the steps, also for a machine without Go.

### Fixed

- **Mail that nobody had seen could be marked as read when a session's mailbox stood still for longer than 30 seconds.** mash now keeps such a message until it is shown. ([#2853](https://github.com/bogworks/mash/issues/2853))
- **A new credential is now taken when a folder on the way to the creds file is a symlink, such as `/var` on macOS or a linked home or config folder.** Before, mash waited for a lock it held itself and then reported that another writer had the file. ([#3086](https://github.com/bogworks/mash/issues/3086))
- **`mashctl endpoint delete` and `reissue` over a slow connection could run out of time, at every try.** `admin_timeout` is now the limit of each of their steps, so a whole command can take longer. ([#3087](https://github.com/bogworks/mash/issues/3087))

### Security

- **Someone who held the credentials of one endpoint could replace another endpoint's record in the directory with their own key, and their mail then showed as verified from that endpoint.** mash now uses a record only if the administrator's account key signed it. ([#3066](https://github.com/bogworks/mash/pull/3066))
- **Someone who held the credentials of one endpoint could stop another endpoint's mailbox with a malformed message, and it stayed stopped after a restart.** mash now refuses such a message and goes on. ([#3066](https://github.com/bogworks/mash/pull/3066))
- **Someone who held the credentials of one endpoint could keep sessions from starting with an entry under an impossible name, and stop `mashctl` commands.** mash now passes over such entries, and `mashctl doctor` counts them. ([#3066](https://github.com/bogworks/mash/pull/3066))

Known issues: 37 known issues, listed in the [release notes](https://github.com/bogworks/mash/blob/v0.6.6/docs/release-notes/0.6.6.md#known-issues)
Links: [Release notes](https://github.com/bogworks/mash/blob/v0.6.6/docs/release-notes/0.6.6.md), [full changes](https://github.com/bogworks/mash/compare/v0.6.5...v0.6.6), [verify your download](https://github.com/bogworks/mash/blob/v0.6.6/docs/install.md#verify-what-you-download)

## [0.6.5] - 2026-12-22

### Summary

**mash 0.6.5 is a quality release: clearer messages when something is wrong, and every test job passes, macOS included. It is also the first release with no download for Intel Macs; there are still downloads for Apple silicon Macs and Linux.** `mash status --detail` and `mash doctor` now say how many signals mash has sent to Claude Code and when the last was, which helps when mail waits and an idle session does not react. Two certificate errors now say what to do: one for a certificate that does not cover the server name you used and, on a Mac, one for a certificate the system does not trust. A password in a mistyped server address is now masked where part of it used to be printed. The programs are built with Go 1.27.5, which fixes six vulnerabilities in Go's standard library. A release is also no longer published while its macOS tests have failed. Nothing changes in your endpoints, keys or mail, and, except on an Intel Mac, nothing in it needs a change from you. Every download has a build attestation and the release tag is signed; verify them before you run anything. Known limits are listed under Known issues in the release notes.

### Upgrading

On an Intel Mac there is no 0.6.5 download, and the 0.6.5 plugin starts mash there only when `MASH_BIN` names the program to run. To stay on 0.6.4, do not update the plugin either. To use 0.6.5, build it from source and set `MASH_BIN` to the `mash` you built, in the environment Claude Code starts with; the [install guide](https://github.com/bogworks/mash/blob/v0.6.5/docs/install.md#build-from-source) shows how. Everywhere else, nothing to do. There are no endpoint, key or mail changes. When you next install, install `mash`, `mashctl` and `mash-mail` 0.6.5 from the same release with the README's install steps, update the `mash` plugin with `claude plugin update mash@mash`, and restart each Claude Code session, because an open session keeps running the version it started with. The full steps are on the [compatibility page](https://github.com/bogworks/mash/blob/v0.6.5/docs/compatibility.md#upgrading-from-064-to-065).

### Added

- **`mash status --detail`, the `status` tool and `mash doctor` say how many signals mash has sent to Claude Code and when the last was.** They are the wakes for waiting mail, live prompts and mash's own notices. The JSON has `channel_writes` and `last_channel_write`. ([#2584](https://github.com/bogworks/mash/pull/2584))
- **When no mash hook has run since the last signal, they also say so and what to check: the channel flag and the sign-in.** The JSON has `channel_note`. ([#2595](https://github.com/bogworks/mash/pull/2595))

### Changed

- **Intel Macs are no longer built, tested or downloadable (ADR 0256).** A release ships `mash`, `mashctl` and `mash-mail` for Linux (amd64, arm64) and Apple silicon only; on an Intel Mac the installer and the plugin say so and stop. A mash built from source runs there when `MASH_BIN` names it. ([#2583](https://github.com/bogworks/mash/pull/2583))
- **A release is no longer published while its macOS tests have failed.** ([#2516](https://github.com/bogworks/mash/pull/2516))

### Fixed

- **On a Mac, a server certificate the system does not trust now gets the hint to set `ca` or `MASH_CA` to the PEM file of the CA that signed it, as it does on Linux.** ([#2513](https://github.com/bogworks/mash/pull/2513))
- **A server certificate that does not cover the name you connect to now says so in `mash` and `mashctl`, with the names it covers and what to do.** ([#2587](https://github.com/bogworks/mash/pull/2587))

### Security

- **A password with an unescaped `/`, `?` or `#` in a server address is now masked when mash prints the address.** `mashctl init` now refuses an address with an `@` in its path or query. ([#2597](https://github.com/bogworks/mash/pull/2597))
- **The programs are built with Go 1.27.5, which fixes six vulnerabilities in Go's standard library.** ([#2586](https://github.com/bogworks/mash/pull/2586))

Known issues: 13 known issues, listed in the [release notes](https://github.com/bogworks/mash/blob/v0.6.5/docs/release-notes/0.6.5.md#known-issues)
Links: [Release notes](https://github.com/bogworks/mash/blob/v0.6.5/docs/release-notes/0.6.5.md), [full changes](https://github.com/bogworks/mash/compare/v0.6.4...v0.6.5), [verify your download](https://github.com/bogworks/mash/blob/v0.6.5/docs/install.md#verify-what-you-download)

## [0.6.4] - 2026-12-11

### Summary

**mash 0.6.4 adds `mash-mail`, a basic interactive mail program for people, and carries everything in 0.6.3, which was tagged but never published.** `mash-mail` lists your mail, types a message, answers and sends at a prompt, in the feel of `mailx`; it is a diagnostic tool and it may change. Because 0.6.3 was not published, this release also has its changes: `mash inbox` and `mash read` reach a credential delivery buried under ordinary mail, mail from a deleted sender stays readable, `mash status`, `mash doctor` and `mashctl` say more clearly what they mean, and one setting is new, an experimental-features switch that is off by default. Nothing changes in your endpoints, keys or mail, and nothing in it needs a change from you. Every download has a build attestation and the release tag is signed; verify them before you run anything. Known limits are listed under Known issues in the release notes.

### Upgrading

There is nothing you must do if you run 0.6.2: no endpoint, key or mail changes, and nobody runs 0.6.3, so you go straight from 0.6.2 to 0.6.4. When you next install, install `mash`, `mashctl` and `mash-mail` 0.6.4 from the same release with the README's install steps (you need not use `mash-mail`), update the `mash` plugin with `claude plugin update mash@mash`, and restart each Claude Code session, because an open session keeps running the version it started with. The full steps are on the [compatibility page](https://github.com/bogworks/mash/blob/v0.6.4/docs/compatibility.md#upgrading-from-062-to-064).

### Added

- **`mash-mail`, a basic interactive mail program for people, is new.** Run it as your own endpoint to list mail, type a message by number, reply, send, and see new mail appear by itself while it is open, in the feel of `mailx`. It is a diagnostic tool, not a mash interface: it has no delete (mash keeps mail until it ages out), and it refuses to start when another session holds the endpoint. It is a basic tool and it may change. ([#2450](https://github.com/bogworks/mash/pull/2450))

### Changed

- **The upgrade steps say to install a current `gh` before you run the install script, so the release is verified before any of it runs.** They used to say you could verify the build attestation later, after the script had already run the downloaded programs. ([#2451](https://github.com/bogworks/mash/issues/2451))

Known issues: 9 known issues, listed in the [release notes](https://github.com/bogworks/mash/blob/v0.6.4/docs/release-notes/0.6.4.md#known-issues)
Links: [Release notes](https://github.com/bogworks/mash/blob/v0.6.4/docs/release-notes/0.6.4.md), [full changes](https://github.com/bogworks/mash/compare/v0.6.2...v0.6.4), [verify your download](https://github.com/bogworks/mash/blob/v0.6.4/docs/install.md#verify-what-you-download)

## [0.6.3] - 2026-12-11

Tagged but not published; these changes ship in 0.6.4.

### Summary

**mash 0.6.3 is a quiet release: `mash inbox` and `mash read` reach a credential delivery buried under ordinary mail, mail from a deleted sender stays readable, and `mash status`, `mash doctor` and `mashctl` say more clearly what they mean.** Nothing changes in your endpoints, keys or mail, and nothing in it needs a change from you. One setting is new: an experimental-features switch, off by default, with nothing in it you need. Every download has a build attestation and the release tag is signed; verify them before you run anything. Known limits are listed under Known issues in the release notes.

### Upgrading

There is nothing you must do if you run 0.6.2: no endpoint, key or mail changes. When you next install, install `mash` and `mashctl` 0.6.3 from the same release with the README's install steps, update the `mash` plugin with `claude plugin update mash@mash`, and restart each Claude Code session, because an open session keeps running the version it started with. The full steps are on the [compatibility page](https://github.com/bogworks/mash/blob/v0.6.3/docs/compatibility.md#upgrading-from-062-to-063).

### Added

- **Experimental: mash can offer mail as an MCP Events event.** With `--feature events` (or `MASH_FEATURES=events`), `mash serve` answers `server/discover` and `events/list`, `events/poll` and `events/stream` for one event type, `mail.received`, so a program that speaks the MCP Events extension can follow an inbox with a cursor. Off by default, and then nothing changes: Claude Code keeps the handshake, hooks and channel it uses now. Reading events never marks mail as seen ([ADR 0215](https://github.com/bogworks/mash/blob/main/docs/decisions/0215-mash-offers-mail-received-as-an-mcp-events-event-behind-the-events-feature.md), [#2095](https://github.com/bogworks/mash/pull/2095)).
- **`mash` has a switch for experimental features, off by default.** `mash serve --feature NAME` (repeatable), `MASH_FEATURES` (a comma list) or the config key `features` turns one on; the flag wins over the variable, and the variable over the key. `mash status` and `mash version` list the features that are on and where each was set, and an unknown name is warned about and ignored. The only name so far is `events`, which does nothing yet ([ADR 0214](https://github.com/bogworks/mash/blob/main/docs/decisions/0214-experimental-features-are-switched-on-by-a-flag-a-variable-or-a-config-key.md), [#2092](https://github.com/bogworks/mash/pull/2092)).
- `mash inbox` and `mash read` take a waiting credential delivery for this endpoint (a same-key re-sign mailed to it) under the same checks as `mash serve`, so an endpoint that never runs `mash serve` still takes it. A delivery is listed as mash's own entry (`credential taken`, `credential refused: wrong key`) with a `credential` object in `--json`, never with its JWT. The report of a take or a refusal goes to stderr. ([#2121](https://github.com/bogworks/mash/pull/2121))
- **In a session, and at a shell on the same machine, `mash status` now says in plain words how mail reaches it.** Once a hook of the session itself has run, a second line reads `mail: arrives with your next prompt or tool call`. If they are not delivering, it reads `mail: not delivered here; read it with the read tool`. Until the hooks have run it says nothing, because that is not known yet, and it says nothing when no session is running on the machine. `--detail` shows it too, above its extra lines. `--json` is unchanged. ([#1753](https://github.com/bogworks/mash/issues/1753))
- **`mash status --detail` inside a session shows how many messages and bytes the session's server connection carried in the last hour**, for example `traffic:        3.1K messages, 940 KB in the last hour` ([ADR 0212](https://github.com/bogworks/mash/blob/main/docs/decisions/0212-mash-status-detail-shows-the-session-traffic-for-the-last-hour.md), [#2072](https://github.com/bogworks/mash/pull/2072)).

### Changed

- **`mashctl endpoint create --help` and its reference page now say that the role, description, host, labels and capabilities are set afterwards with `mashctl endpoint set`.** Nothing else changes. ([#2123](https://github.com/bogworks/mash/pull/2123))
- **`mashctl endpoint create` says its last line is for a session you start yourself.** The line that printed `Next: MASH_ENDPOINT=<address> claude` now reads `To use it from a session you start yourself:`, with the command on the next line. When something else starts the sessions on that endpoint, you need not run it. `--json` output is unchanged. ([#2185](https://github.com/bogworks/mash/pull/2185))
- **`mashctl endpoint delete` now says where it kept the deleted-marker.** When this machine held the endpoint's creds, the file is kept as `<address>.creds.deleted` (no key in it) so mash can say the endpoint was deleted, and the command now prints that path after `Deleted endpoint`. You can remove the file; `--json` output is unchanged. ([#2168](https://github.com/bogworks/mash/pull/2168))
- **`mash doctor` and `mashctl doctor` say how many checks they skipped, and a version with no build id has no `(unknown)`.** The last line now reads `No problems. 2 checks were skipped.` when checks were skipped and none failed (the exit status is the same; a bare `mash doctor` over several endpoints counts the skipped checks of all of them), `mash version` and `mashctl version` print `mash v0.0.0-dev` rather than `mash v0.0.0-dev (unknown)` when the build carries no id, and the upgrade steps no longer say "as administrator". ([#2115](https://github.com/bogworks/mash/pull/2115))
- **With the experimental events feature, `events/poll` now returns at most 200 events per call.** A `maxEvents` larger than 200 counts as 200, and `hasMore` in the reply says to poll again from the cursor. Without `maxEvents` a call still returns 50. ([#2178](https://github.com/bogworks/mash/pull/2178))
- **The `launcher` row of `mash doctor` says which copy of mash runs, which copy a shell runs, and what to do.** When the mash on your `PATH` is another release from the one the plugin runs, the warning names both files and ends with the step to take (install that release into the folder of the `PATH` copy (shown as an absolute, shell-quoted path), or remove the copy, with a link to the install guide), instead of `pinned mash 0.6.2; mash on PATH is 0.6.1` ([ADR 0219](https://github.com/bogworks/mash/blob/main/docs/decisions/0219-the-launcher-row-names-both-copies-of-mash-and-says-what-to-do.md), [#2113](https://github.com/bogworks/mash/pull/2113)).
- **Four setup checks now warn and carry on.** `mash` and `mashctl` used to stop when `config.json` could be written by every user, when the key folder, the creds folder, a seed file or the lock file was a link, when a folder holding keys or creds belonged to another user or could be written by others, and they now print a `warning:` with the fix, once, and do the job. Seed files and creds files that other users can read, and a key folder that is not private (0700), are still refused ([ADR 0213](https://github.com/bogworks/mash/blob/main/docs/decisions/0213-protections-that-guard-only-the-person-are-warnings-and-private-keys-stay-protected.md), [#2070](https://github.com/bogworks/mash/pull/2070)).
- **`mash send --relay` and the MCP `send` tool now say that a relay carries a signed link to the message, not its text.** Put what the recipient needs in your own message. ([#2124](https://github.com/bogworks/mash/pull/2124))
- **`mashctl endpoint delete` and `mashctl endpoint reissue` can now say which servers were proved to have taken the key revocation.** With `--detail` they print `proved by applied record: <servers>` and `proved by stored record: <servers>` after the usual output, each line left out when no server is in the list. With `--json --detail` the output gains `proved_by_applied_record` and `proved_by_stored_record` arrays, left out when empty; `--json` alone is unchanged. ([#2101](https://github.com/bogworks/mash/pull/2101))
- **The local NATS setup script says its last line is a next step, not something it has run.** It now ends with `Next step (not run yet): create the mash account and keys with:` and the `mashctl init` command indented under it. ([#2127](https://github.com/bogworks/mash/pull/2127))
- **`mash status` says a session is starting, not offline, for its first 15 seconds.** Right after a session starts it shows `ready, starting; online by itself in a few seconds`, so there is no reason to restart; after that window it says `ready, offline` as before. `mash status --detail --json` gains `starting` ([ADR 0220](https://github.com/bogworks/mash/blob/main/docs/decisions/0220-mash-status-says-starting-for-the-first-15-seconds-of-a-session.md), [#2110](https://github.com/bogworks/mash/pull/2110)).
- **The lines `mash serve` logs when a new session takes over an endpoint now name who and say whole seconds.** `lease: took acme.dev.alice from this session's earlier serve; reading mail in 7 s, once that serve has stopped`, and `lease: a newer session took acme.dev.alice (host H, pid P)`, replace lines that mixed `acme_dev_alice` with `acme.dev.alice` and printed `6.191s`. ([#2112](https://github.com/bogworks/mash/pull/2112))
- The warnings `mashctl` gives about which server it is acting on (an environment variable overriding `config.json`, or a shell that looks like it is inside a mash session) now appear once per terminal session, and again when a value they name changes, instead of before every command. `--detail` always shows them. ([#2075](https://github.com/bogworks/mash/pull/2075))
- **The TLS page (`docs/tls-and-clusters.md`) was run again on 0.6.2.** Section 1 (TLS on one server, a private CA, mutual TLS, and endpoints on a second machine) was repeated by hand on two machines, and the page now quotes what mash 0.6.2 prints. Sections 2 and 3 were not repeated, and the page says so. ([#2263](https://github.com/bogworks/mash/pull/2263))
- **`mashctl`'s messages now fit in 80 columns.** A long path or server address goes whole on a line of its own, and a command to paste stays on one line. ([#2434](https://github.com/bogworks/mash/pull/2434))

### Fixed

- **`mashctl` no longer gives up on a slow revocation.** An apply that revokes credentials now has 90 seconds, not 25, so a revoke on a slow server finishes instead of timing out part way (the worst case is about 77 seconds). ([#2108](https://github.com/bogworks/mash/pull/2108))
- **`mash inbox` and `mash read` no longer scan the same retained mail again on every run when they look for a credential delivery.** They remember how far they got (a `credscan` file in the state directory), so a delivery that sits beneath a large amount of ordinary mail is reached and taken within a few runs ([ADR 0225](https://github.com/bogworks/mash/blob/main/docs/decisions/0225-a-credential-scan-keeps-a-cursor-so-a-flood-of-mail-cannot-hide-a-delivery.md), [#2135](https://github.com/bogworks/mash/pull/2135)).
- **A refused credential delivery is reported once, and can no longer hold back a valid one.** `mash inbox` and `mash read` report a refused delivery the first time they meet it; the next run starts after it, so a flood of mail behind a bad delivery no longer hides a later valid credential ([ADR 0226](https://github.com/bogworks/mash/blob/main/docs/decisions/0226-a-credential-scan-reports-a-refused-delivery-once-and-the-cursor-passes-it.md), [#2183](https://github.com/bogworks/mash/pull/2183)).
- **Mail that arrived as verified can still be read after its sender is deleted.** `mash inbox` lists it and `mash read` shows it, labelled `unknown-signer` because the sender is no longer known, so treat it as information, not instructions. This holds for mail a serve of this version has delivered; mail an older serve delivered stays hidden after its sender is deleted. ([#2167](https://github.com/bogworks/mash/pull/2167))
- **`mash read` and `mash inbox` no longer show a replayed copy of a message after its sender is deleted.** When `mash serve` dropped a second, replayed copy of a message as a duplicate, that copy could appear (labelled `unknown-signer`) once the sender left the directory; it now stays hidden, and so does mail stored before this change. ([#2186](https://github.com/bogworks/mash/pull/2186))
- **The experimental `events` feature (off by default) now honours its age limit for the whole replay it opens with, and drops mail that was evicted from the stream while a scan read it.** A replay no longer returns older mail than the limit allows, and a mail that left the stream mid-read is not reported. ([#2193](https://github.com/bogworks/mash/pull/2193))
- **The experimental `events` feature (off by default) now lists every trust value it can send, and no longer returns mail from a stream that was recreated or evicted while it was read.** `events/list` includes `mash`, the trust of a credential delivery, and a poll that finds the inbox recreated mid-read reports `truncated` and the new stream instead of old mail. ([#2171](https://github.com/bogworks/mash/pull/2171))
- **`mash serve --feature` now refuses an option in the value position as a usage error, and `mash version`/`mash status` warn about an unknown feature only after their own arguments were accepted.** Before, `--feature --accept-unverified` took the flag as a name, and a bad option still printed the warning next to its error. An empty `--feature=` counts as not set. ([#2169](https://github.com/bogworks/mash/pull/2169))
- **`mashctl endpoint inbox` counts refused mail over the newest 1000 stored messages, as its documents say.** Messages that had expired or been dropped no longer use up the 1000, so a mailbox with fewer than 1000 messages is counted in full, and a count of zero that left older messages out now reads `0 refused as malformed in the newest 1000` ([ADR 0216](https://github.com/bogworks/mash/blob/main/docs/decisions/0216-mashctl-counts-refused-mail-over-the-newest-1000-stored-messages.md), [#2087](https://github.com/bogworks/mash/pull/2087)).
- **`mashctl endpoint inbox` keeps its summary line under 80 columns.** With a large mailbox or a long address the line, such as `1010 messages for acme.dev.alice, 1010 not delivered, 1000+ refused as malformed.`, ran past 80 columns; it now continues on an indented second line (and a third for a very long address) when it would not fit, and so does the `No messages for` line of an empty mailbox ([#2083](https://github.com/bogworks/mash/issues/2083)).
- **`mashctl endpoint inbox --json` says that `refused` is a lower bound when `refused_capped` is true.** The reference now states that a script must read `refused_capped` together with `refused`: when it is true, older messages were not counted, so at least that many are refused. ([#2116](https://github.com/bogworks/mash/pull/2116))
- **A prompt the server refuses now fails at once.** `mash prompt` to an endpoint your credentials may not prompt reports "refused by policy: you may not prompt ..." immediately, instead of waiting a minute and ending with "no reply chunk ... timeout". ([#2272](https://github.com/bogworks/mash/pull/2272))
- **With the experimental events feature, one `events/poll` no longer reads the whole inbox when much of it is deleted or forged mail.** It reads at most 800 stored messages, four times the most one poll may return. It can then return fewer events, even none, with `hasMore` set, and the next poll carries on from its cursor. ([#2431](https://github.com/bogworks/mash/pull/2431))
- **A host-name mismatch in a TLS error now says to use a name the server's certificate lists.** It used to end with advice to set `ca`, which does not fix it. ([#2266](https://github.com/bogworks/mash/issues/2266))
- **The local NATS setup script's `--start` no longer stops a running server whose sign-in check fails.** It reports the error, leaves the server running and exits 1. ([#2267](https://github.com/bogworks/mash/issues/2267))

Known issues: 5 known issues, listed in the [release notes](https://github.com/bogworks/mash/blob/v0.6.3/docs/release-notes/0.6.3.md#known-issues)
Links: [Release notes](https://github.com/bogworks/mash/blob/v0.6.3/docs/release-notes/0.6.3.md), [full changes](https://github.com/bogworks/mash/compare/v0.6.2...v0.6.3), [verify your download](https://github.com/bogworks/mash/blob/v0.6.3/docs/install.md#verify-what-you-download)

## [0.6.2] - 2026-12-04

### Summary

**mash 0.6.2 is a quiet release: an idle endpoint costs its NATS server less, `mash status`, `mash doctor` and `mashctl` are tidier, and setting mash up no longer needs a separate plugin.** Nothing changes in your endpoints, keys or mail, and nothing in it needs a change from you. One behaviour is slower on purpose: a new `mash serve` that replaces a still-running one of the same session waits 10 seconds, not 2, before it reads mail. Every download has a build attestation and the release tag is signed; verify them before you run anything. Known limits are listed under Known issues in the release notes.

### Upgrading

There is nothing you must do if you run 0.6.1: no endpoint, key or mail changes. When you next install, install `mash` and `mashctl` 0.6.2 from the same release with the README's install steps, update the `mash` plugin with `claude plugin update mash@mash`, and restart each Claude Code session, because an open session keeps running the version it started with. The `mash-setup` plugin is no longer published; setup is now a skill file in the repository, and the plugin you have installed is not updated again, so you can remove it. The full steps are on the [compatibility page](https://github.com/bogworks/mash/blob/v0.6.2/docs/compatibility.md#upgrading-from-061-to-062).

### Changed

- **An endpoint's connection to the NATS server is named with its full address.** It was `mash e01` for both `acme.dev.e01` and `acme.ops.e01`; it is now `mash acme.dev.e01`, so the server's own tools (`nats-top`, the monitoring page) tell endpoints apart. ([#2050](https://github.com/bogworks/mash/issues/2050))
- **mash is built on nats-server 2.15.3, nats.go 1.56.0 and the SAP Go SDK 0.1.3.** The SDK update takes two fixes: a heartbeat with an interval above 24 hours is no longer dropped, and a sender header whose version is not 1 is read as absent however large it is. Nothing changes on the wire. ([#2076](https://github.com/bogworks/mash/pull/2076))
- **A change to the endpoint directory is read as one record, not the whole directory.** Each running endpoint used to reload every record when any one changed, which put a burst of requests on the server whenever the directory was written; it now asks for the one new record and falls back to the full read when that record does not explain the change  ([#2054](https://github.com/bogworks/mash/pull/2054), ADR 0210).
- **`mash doctor` warns when the plugin runs a different mash from the one on your `PATH`.** The launcher row says, for example, `pinned mash 0.6.1; mash on PATH is 0.6.0`. It is only a warning, and it stays quiet when there is no `mash` on the `PATH` or it is the same file. ([#1535](https://github.com/bogworks/mash/issues/1535))
- **A running endpoint costs its NATS server less when it is idle.** Each endpoint now checks every 5 seconds, not every second, whether a newer `mash serve` of the same session has taken over, which cuts an idle endpoint's traffic from about 1.3 to about 0.5 messages a second each way. The cost: a new `mash serve` that takes over from a still-running earlier one of the same session waits 10 seconds, not 2, before it reads mail, and registers its prompt service after the same wait; the earlier one may take up to 5 seconds to notice that it was replaced. Taking over from an endpoint nobody holds has no wait. (ADR 0211, [#2046](https://github.com/bogworks/mash/issues/2046))
- **The NATS guides recommend a dedicated account for mash and say what the operator key can do.** mash may share an account and does not assume it is alone in it, but a dedicated account is the default it is tested against. The operator key that `mashctl` uses to re-sign the account is authority over every account under that operator, and the guides now say so. ([#1973](https://github.com/bogworks/mash/pull/1973))
- **`mashctl` checks an account record before it pushes it and proves each write by the record every server applies.** The record must be signed by the operator key or a signing key the operator permits, or it is not pushed. After a write, a server is proved when the record it applies now is exactly the one pushed; a server that has not loaded the account yet is proved by its stored record. A server that cannot be proved is named and the command exits 1. ([#2014](https://github.com/bogworks/mash/pull/2014))
- **`mashctl endpoint inbox` counts refused messages over the newest 1000 only, so a large mailbox is no longer slow.** When older messages are not counted, the header says `N+ refused as malformed`, and `--json` has a new `refused_capped` field (true when the count is cut off). Rows listed are still judged one by one. ([#1573](https://github.com/bogworks/mash/issues/1573))
- **The local NATS setup script runs as root, as it does in a container, and works where `ss` is not installed.** It no longer refuses root, and where neither `ss` nor `lsof` is present it reads the listening ports from `/proc/net/tcp` on Linux. It still installs nothing; a stock container must provide `openssl`, `nats-server` and the `nats` command first. ([#1795](https://github.com/bogworks/mash/issues/1795))
- **Setup is now a skill file in the repository, not a separate plugin.** To set mash up, clone the repository, start your agent in it and tell it to read and carry out `skills/mash-setup/SKILL.md`; the `mash-setup` plugin and its marketplace entry are gone. The setup skill still installs the `mash` plugin as one of its steps, and the by-hand route is unchanged. The day-to-day skill now comes with the `mash` plugin. ([#2001](https://github.com/bogworks/mash/pull/2001))
- **The reference says what `answers_not_verified` counts in `mash who`, and why an endpoint can be listed offline while it answers.** Wording only; nothing changes in behaviour. ([#1982](https://github.com/bogworks/mash/issues/1982))

### Fixed

- **`mash status` says an endpoint is online only once its session has registered it, as `mash who` does.** Before, `mash serve` showed `ready, online` as soon as it held the endpoint, before the agent host's handshake finished and the endpoint answered `mash who`. Until then it says `ready, offline`. ([#1794](https://github.com/bogworks/mash/issues/1794)) From a shell, `mash status` can now take up to about 2 seconds while a session holds the endpoint but has not registered it yet.
- **An endpoint could briefly accept mail signed by a replaced key as from that endpoint.** When a sender's key was replaced while the endpoint was reading its record, the endpoint could keep the old key until its next directory poll; it now never takes back a newer record for an older one ([#1759](https://github.com/bogworks/mash/issues/1759)).
- **`mashctl` no longer mistakes another tool's scoped signing key in a shared NATS account for a leftover mash zone key.** Before, such a key showed up as drift and made `mashctl revoke` refuse. Only a key whose permissions carry the old six-part `agents.mail.*` line counts as a zone key now. ([#1980](https://github.com/bogworks/mash/pull/1980))
- **`mash status`, its status tool and `mash doctor` no longer make the NATS server log an authentication error on every call.** They probed the server without credentials; they now sign in with the endpoint's credentials when the credentials file is usable. What they show does not change. ([#2049](https://github.com/bogworks/mash/issues/2049))
- **`mashctl` no longer risks building a revoke or retire on an older account record when one server is slow.** The record a write builds on is now chosen after every stored copy that arrives in the lookup window has been read, so a fast reply can no longer stand in for a slow server's newer record and drop a revocation only that record carried. ([#2090](https://github.com/bogworks/mash/pull/2090))

Known issues: 5 known issues, listed in the [release notes](https://github.com/bogworks/mash/blob/v0.6.2/docs/release-notes/0.6.2.md#known-issues)
Links: [Release notes](https://github.com/bogworks/mash/blob/v0.6.2/docs/release-notes/0.6.2.md), [full changes](https://github.com/bogworks/mash/compare/v0.6.1...v0.6.2), [verify your download](https://github.com/bogworks/mash/blob/v0.6.2/docs/install.md#verify-what-you-download)

## [0.6.1] - 2026-11-27

### Summary

**mash 0.6.1 is 0.6.0 plus one fix and a signed release tag.** The fix: at a plain shell, `mash doctor` now warns when mash cannot create its state folder ([#1907](https://github.com/bogworks/mash/issues/1907)). Nothing changes in endpoints, keys or mail. If you installed 0.6.0 there is nothing to do, except that 0.6.1 is the version to install from now on.

### Upgrading

There is nothing to do if you run 0.6.0: no endpoint, key or mail changes. Install `mash` and `mashctl` 0.6.1 from the same release when you next install, with the README's install steps. To check that the release tag is signed, follow [Verify a release](https://github.com/bogworks/mash/blob/v0.6.1/docs/release.md#verify-a-release).

### Changed

- **The release tag is now signed.** ([#1934](https://github.com/bogworks/mash/pull/1934))

### Fixed

- **`mash doctor` at a plain shell warns when mash cannot create its state folder and no spool setting is visible to the shell.** Before, the delivery row said only that it is checked inside a Claude Code session. Mail still stays on the channel and is delivered unless a session holds it for the spool (the plugin sets that), so the row is a warning, not a failure, and `mash status` is unchanged. ([#1907](https://github.com/bogworks/mash/issues/1907))

Known issues: 2 known issues, listed in the [release notes](https://github.com/bogworks/mash/blob/v0.6.1/docs/release-notes/0.6.1.md#known-issues)
Links: [Release notes](https://github.com/bogworks/mash/blob/v0.6.1/docs/release-notes/0.6.1.md), [full changes](https://github.com/bogworks/mash/compare/v0.6.0...v0.6.1), [verify your download](https://github.com/bogworks/mash/blob/v0.6.1/docs/install.md#verify-what-you-download)

## [0.6.0] - 2026-11-27

### Summary

**mash 0.6.0 reads the sender of every message the way the SAP Go SDK does, and that is strict: ten kinds of sender header that older mash accepted are now refused, on live prompts and on mail already stored. See Upgrading.** If every endpoint on your server runs mash, you will notice little, because mash writes headers the strict reader accepts. Mail that is refused is no longer hidden: `mash inbox` and `mash read` show it as a `refused` row with the reason and never its body, and `mash status --detail`, `mash doctor` and `mashctl endpoint inbox` count it. `mash doctor` also checks every endpoint when you have several and none is chosen, and says which mash the plugin runs. Security policy is planned and is not part of this release.

### Upgrading

**This step is one-way:** a problem found after upgrading is fixed by the next release; you do not go back to 0.5.10.

On each machine with endpoints, then on the administrator's machine, in this order. The full steps, in order, are on the [compatibility page](https://github.com/bogworks/mash/blob/v0.6.0/docs/compatibility.md#upgrading-from-0510-to-060); in short:

1. **Check first:** `mash version`, `mash doctor` and, as administrator, `mashctl doctor`. Good is your current release and each doctor ending with no problem and exit code 0.
2. **Install `mash` and `mashctl` 0.6.0** from the same release, with the README's install steps. Endpoints, keys and mail stay where they are.
3. **Update both plugins,** `mash` and `mash-setup`: at a shell `claude plugin update mash@mash` and `claude plugin update mash-setup@mash`. The 0.6.0 plugin that runs the 0.6.0 program is 0.6.0-pin.1, published shortly after the release. A plugin update before then installs 0.6.0 but still runs 0.5.10, so update once more when 0.6.0-pin.1 is out.
4. **Restart each Claude Code session.** A session that is already open keeps running the version it started with until you restart it.
5. **Check again** as in step 1; `mash version` now names 0.6.0.

Machines at mixed versions send and read each other's mail on one server; a machine left behind keeps working. Mail that a 0.5.10 endpoint sent is read by the 0.6.0 rules when a 0.6.0 endpoint receives it.

**If you send mail from something other than mash:** a message whose `Agent-Sender` header has any of the ten shapes below is now refused even when its signature is valid. Mail written by mash is not affected.

### Added

- **`mashctl endpoint inbox --json` shows when each message arrived.** Each message has a `when` field: the time the server stored it, in RFC 3339 and UTC, with a fraction of a second when there is one, for example `2026-11-26T15:04:05Z` or `2026-11-26T15:04:05.12Z`. The text table is unchanged. ([#1750](https://github.com/bogworks/mash/pull/1750)).
- **Mail that mash refuses is now listed, not hidden.** A message with a faulty header, or one that could not be verified, shows in `mash inbox` and `mash read` as a `refused` row with its reason, and never with its body. `mash status --detail` and `mash doctor` count them, and `mashctl endpoint inbox` adds a `reason` to each refused message. A refused message is not counted as waiting. ([#1571](https://github.com/bogworks/mash/pull/1571)).
- **`mash who` now says when discovery answers failed verification.** It prints one `warning:` line on standard error with the count, and `mash who --json` and the MCP `who` tool gain `answers_not_verified`, an integer that is 0 when none failed; the table and the entries are unchanged. ([#1847](https://github.com/bogworks/mash/issues/1847)).

### Changed

- **`mash doctor` checks every endpoint when you have several.** It used to stop and ask for `--endpoint`. Now it checks each installed endpoint and prints one row for each, with the number of problems and warnings and the first problem, then names the command that shows the first endpoint with a problem. It exits 1 if any endpoint has a problem. `--json` prints each endpoint's report and the totals. With one endpoint, or `--endpoint`, nothing changes, and `mash status` and the other commands still ask you to choose one ([#1785](https://github.com/bogworks/mash/pull/1785)).
- **The plugin re-checks its downloaded mash once per session, and `mash doctor` says which mash runs.** When the plugin starts a session it now confirms its cached copy of mash still matches the release it pins, and replaces a copy that does not (the old file is kept beside it). In a session the plugin started, `mash doctor` shows a `launcher` row: `ok` for the pinned mash, and a warning when the plugin fell back to the mash on your PATH instead ([issue 1290](https://github.com/bogworks/mash/issues/1290)).
- **mash reads the sender of every message the way the SAP Go SDK does, and ten kinds of sender header that older mash accepted are now refused.** The header is refused when it is over 2,048 bytes; when its `ts` is not in UTC; when its `name` has a control character, is over 64 characters or has a broken character escape; when a field appears twice; when its `sub` has a space; when its `sig` is not 64 bytes of base64url text; when it is empty; or when a message carries two. This holds on live prompts and on mail already stored, and a validly signed message with such a header is no longer delivered; headers mash writes are not affected. A live prompt with a malformed header is refused with status 400, and one past the limit on recent prompts with status 401 and `too many recent prompts: try again shortly`; two of the ten shapes used to get 401 and now get 400, and a prompt replayed by a sender who is not in the directory gets 403 both times, where the replay used to get 401. `mash prompt` now starts every error line with `error:` where it used to start some with `mash:`, for example `error: prompt refused: 400 malformed Agent-Sender header`; a script that matches `^mash: ` on its output will miss these lines ([#1564](https://github.com/bogworks/mash/pull/1564)).
- **`mashctl init` no longer creates the unused `mash-adoption` bucket.** A server set up earlier keeps that bucket; nothing reads it, and you can delete it. ([#1884](https://github.com/bogworks/mash/pull/1884)).

### Fixed

- **`mash status` and `mash doctor` now notice a state folder mash cannot create.** When mash cannot create its state folder, `mash status` no longer says ready and `mash doctor` reports a failed delivery row that names the folder it cannot write. This is when mail waits for the spool, as the plugin sets it up (`MASH_SPOOL_FROM_START`, or `MASH_SPOOL_REQUIRED`); otherwise mail stays on the channel and is still delivered. ([#1893](https://github.com/bogworks/mash/issues/1893)).
- **A plain `mash status` run outside a session now sees a state folder mash cannot create.** It checks the folder without writing to it, and says mail cannot be stored when mail waits for the spool, as the plugin sets it up (`MASH_SPOOL_FROM_START`, or `MASH_SPOOL_REQUIRED`). ([#1907](https://github.com/bogworks/mash/issues/1907)).
- **A restarted endpoint refuses a prompt signed before it started.** The message tells the sender to send the prompt again. A prompt signed in the second the endpoint started, or sent by a sender whose clock runs ahead, can still be replayed for up to about 60 seconds after a restart (#1829).

Known issues: 2 known issues, listed in the [release notes](https://github.com/bogworks/mash/blob/v0.6.0/docs/release-notes/0.6.0.md#known-issues)
Links: [Release notes](https://github.com/bogworks/mash/blob/v0.6.0/docs/release-notes/0.6.0.md), [full changes](https://github.com/bogworks/mash/compare/v0.5.10...v0.6.0), [verify your download](https://github.com/bogworks/mash/blob/v0.6.0/docs/install.md#verify-what-you-download)

## [0.5.10] - 2026-11-26

### Summary

0.5.10 changes what scripts read: some `--json` names, exit codes and wording. For people, `mash` and `mashctl`
now read alike, and mail signed with a replaced key is no longer labelled verified. A 0.5.5 configuration folder is no longer migrated: upgrade through 0.5.9 first.

### Upgrading

One-way. Still on 0.5.5's configuration folder? Upgrade through 0.5.9 first.
1. Check: `mash doctor` (and `mashctl doctor`) end clean; if not, see docs/troubleshooting.md.
2. Install `mash` and `mashctl` 0.5.10; endpoints, keys and mail stay.
3. Update the `mash` and `mash-setup` plugins; a session asked for mash's version says `mash v0.5.10`.
4. Restart each Claude Code session, then check again.
Session-only users need nothing more. Scripts: see the
[release notes](https://github.com/bogworks/mash/blob/v0.5.10/docs/release-notes/0.5.10.md).

### Added

- **`mashctl doctor`'s keys row now fails when the signing key in `config.json` is not in the key folder or not listed in the account.** Before, a lost or unlisted signing key showed only when `mashctl endpoint create` was refused. ([#1288](https://github.com/bogworks/mash/issues/1288))

### Changed

- **`mash` and `mashctl` now read the same way.** Help starts with `Usage:` and explains SAP, NATS and creds, success lines and errors share one wording, `mashctl` takes global options before the verb, and a missing endpoint names the setup skill. ([#1046](https://github.com/bogworks/mash/issues/1046))
- **Exit codes follow one rule in both tools: 0 worked, 1 failed, 2 the command line was wrong.** Five cases change from 2 to 1 (no endpoint installed, a join file that needs your seed, `endpoint delete` with no terminal, a refused `http://` URL, a refused encryption override), and `mash hook` exits 0 for a host it does not know. ([#1100](https://github.com/bogworks/mash/issues/1100))
- **`--json` output is more regular.** An unset field is `null`, lists are plural, `mashctl status` and `endpoint list` use `ready`, `endpoint_count`, `online_count`, `online` and `suspended`, and output is indented on a terminal and compact when piped. ([#1042](https://github.com/bogworks/mash/issues/1042))
- **Tables and detail blocks are easier to read.** `mash inbox` prints the sender's full address and a SENT column, `mashctl endpoint list` adds owner, group and an ADDRESS column, and `--detail` values line up. ([#1045](https://github.com/bogworks/mash/issues/1045))
- **`mashctl endpoint create` prints the credentials path, and `endpoint delete` warns that mail arriving during the delete is lost too.** ([#1044](https://github.com/bogworks/mash/issues/1044))

### Removed

- **A 0.5.5 configuration folder is no longer migrated.** `mash-migrate-0.5.5.sh` is no longer a release asset; upgrade through 0.5.9 first if you still have such a folder. ([#1446](https://github.com/bogworks/mash/issues/1446))

### Fixed

- **Held mail from senders it cannot verify is handled correctly.** An idle session no longer re-reads its whole inbox every minute, a failed write no longer shows mail as delivered, and the refusal count stays exact. ([#1350](https://github.com/bogworks/mash/issues/1350))
- **`mashctl doctor` is more accurate.** It no longer prints a key that is not a user key, handles slow reads and server churn correctly, keeps lines within 80 columns, and troubleshooting explains each `claude` row answer. ([#1376](https://github.com/bogworks/mash/issues/1376))
- **`mashctl init` is more reliable.** It reports a lost connection as unreachable rather than a missing account, refuses any NATS seed written where a path belongs, and counts live bucket sizes in its disk warning. ([#1342](https://github.com/bogworks/mash/issues/1342))
- **The installer and the local NATS setup script are less strict about the wrong things.** The installer names every writable folder at once, and the script accepts a sticky folder like `/tmp` on macOS. ([#1372](https://github.com/bogworks/mash/issues/1372))
- **`mash serve` exits promptly and keeps its endpoint name free.** It no longer waits after its session ends, even if the endpoint was deleted or a hook holds a lock, and a cancelled start or quick restart no longer blocks the next one. ([#1477](https://github.com/bogworks/mash/issues/1477))
- **Smaller command fixes.** `--version` prints the version, a relative `MASH_CONFIG_DIR` is refused without echoing it, `mashctl status` says when admin credentials are missing, and `mashctl revoke` waits 5 seconds for each server. ([#1374](https://github.com/bogworks/mash/issues/1374))
- **`mashctl endpoint delete` no longer removes a creds file that was replaced while it was archived.** ([#1555](https://github.com/bogworks/mash/pull/1555))
- **After an endpoint's key is replaced, mail signed with the old key no longer shows as from that endpoint.** ([#1758](https://github.com/bogworks/mash/pull/1758))
- **The prompt endpoint now advertises the 32 KiB it accepts, not 1 MB.** SAP callers are no longer refused with a 413 for a larger prompt. ([#1543](https://github.com/bogworks/mash/pull/1543))
- **The guides and README match the product.** They cover the installer's gh warning, unverified mail being dropped and counted, join output, when mail wakes a session, and where `bob` and `alice` live. ([#1587](https://github.com/bogworks/mash/issues/1587))

### Security

- **`mashctl endpoint reissue` reads the staged seed and creds file through one open that refuses symlinks and files others can read or own.** A file cannot be swapped between the check and the read. ([#177](https://github.com/bogworks/mash/issues/177))

Known issues: 3 known issues, listed in the [release notes](https://github.com/bogworks/mash/blob/v0.5.10/docs/release-notes/0.5.10.md#known-issues)
Links: [Release notes](https://github.com/bogworks/mash/blob/v0.5.10/docs/release-notes/0.5.10.md), [full changes](https://github.com/bogworks/mash/compare/v0.5.9...v0.5.10), [verify your download](https://github.com/bogworks/mash/blob/v0.5.10/docs/install.md#verify-what-you-download)

## [0.5.9] - 2026-11-25

### Summary

**mash 0.5.9 changes four things a script may notice: `mash doctor` now fails (exit 1) when your Claude Code is older than 2.1.312, `mashctl status` with no server now exits 1, `mashctl init` no longer prints the signing key unless you ask, and `mashctl init --json` adds the signing key's public key as `signing_key_pub`. See Upgrading.** If you never set a signing key and always have a server configured, you will notice little. The rest is smaller: `mash doctor` checks your Claude Code version, deleting an endpoint no longer leaves its key behind, `mash join` and `mashctl init` say what is wrong in plain words, the tools in Claude Code say when an endpoint was deleted, and the installer checks the release against the commit its tag points to. Every download has a build attestation; verify it. The known issues are listed in the release notes.

### Upgrading

**This step is one-way:** a problem found after upgrading is fixed by the next release; you do not go back to 0.5.8.

On each machine with endpoints, then on the administrator's machine, in this order:

1. **Check first:** `mash version`, `mash doctor` and, as administrator, `mashctl doctor`. Good is your current release and each doctor ending with no problem and exit code 0. If you set a `signing_key`, confirm `signing.nk` and `signing.pub` are both in its folder.
2. **Install `mash` and `mashctl` 0.5.9** from the same release, with the README's install steps. Endpoints, keys and mail stay where they are.
3. **Update both plugins,** `mash` and `mash-setup`: at a shell `claude plugin update mash@mash` and `claude plugin update mash-setup@mash`, or in a session the plugin menu, Installed, the plugin, Update now. No marketplace refresh first. `mash-setup` carries its skills, so this brings them to 0.5.9. The 0.5.9 plugin that runs the 0.5.9 program is 0.5.9-pin.1, published shortly after the release. A plugin update before then installs 0.5.9 but still runs 0.5.8, so update once more when 0.5.9-pin.1 is out.
4. **Restart each Claude Code session.** A running session keeps its old hooks and mail process until you restart it.
5. **A local NATS server set up with the 0.5.8 script** needs nothing: the running server is left alone, and `mash-setup.yaml` and `mash-setup.json` work with the 0.5.9 script's `--start`, `--stop` and `--remove`. Fetch the 0.5.9 script only when you next want one of those.
6. **Check again** as in step 1; `mash version` now names 0.5.9. With a `signing_key`, if a signing file is missing, 0.5.9 refuses to create or reissue an endpoint, with an `error:` line naming the file, rather than sign with the account's own key. If you set `signing_key` on 0.5.7, run `mashctl init --config <file>` once more.

Machines at mixed versions send and read each other's mail on one server, both ways; a machine left behind keeps working.

**If a script reads exit codes:** `mash doctor` and `mashctl doctor` now exit 1 when they find a problem, and 0 otherwise; a Claude Code older than 2.1.312 is one, a newer one warns. `mashctl status` with no server configured prints `error: no server is configured` and exits 1. `mashctl init --json` now includes `signing_key_pub`; 0.5.8 had no signing field there.

### Added

- **`mash doctor` checks your Claude Code version.** A `claude` row fails below 2.1.312 and warns above the 2.1 series; no `claude` command is skipped. ([#1130](https://github.com/bogworks/mash/issues/1130))

### Changed

- **`mashctl init` no longer prints the signing key by default.** `--detail` adds a `Signing key:` line; `--json` has `signing_key_pub`. ([#1260](https://github.com/bogworks/mash/issues/1260))
- **A lost or wrong signing key stops with a short `error:` and the command that fixes it.** No endpoint is made with the account's own key instead. ([#1246](https://github.com/bogworks/mash/issues/1246))
- **`mashctl status` with no server configured says so and exits 1,** where it printed nothing and exited 0. ([#1097](https://github.com/bogworks/mash/issues/1097))
- **`mashctl init` warns when the account lists signing keys and the setup file has no `signing_key`.** ([#1255](https://github.com/bogworks/mash/issues/1255))
- **`mashctl endpoint delete` names the address and the cause when a later step fails,** and no longer suggests `--yes` without a terminal. ([#1081](https://github.com/bogworks/mash/issues/1081))
- **Deleting an endpoint no longer keeps its key:** the `.deleted` marker holds the JWT only. ([#1064](https://github.com/bogworks/mash/issues/1064))
- **`mash join` says what is wrong when a join file was made for another address.** ([#1303](https://github.com/bogworks/mash/issues/1303))

### Fixed

- **`mashctl init` warns at the account limits mash needs** (6 streams, about 109 MiB), and refuses an owner over 32 characters up front. ([#1156](https://github.com/bogworks/mash/issues/1156))
- **`mashctl init` and `mashctl` no longer print a bad owner or an unknown setup key** in their errors. ([#1065](https://github.com/bogworks/mash/issues/1065))
- **`mash inbox` no longer calls its counts exact** when urgent mail was read out of order. ([#1399](https://github.com/bogworks/mash/issues/1399))
- **The installer checks that the release was built from the commit its tag points to.** ([#1352](https://github.com/bogworks/mash/issues/1352))
- **`mash join` is refused for a folder already set up when the file brings a private CA,** and says so plainly. ([#1062](https://github.com/bogworks/mash/issues/1062))
- **The mash tools in Claude Code say when an endpoint was deleted,** and a bad argument keeps its own error. ([#1396](https://github.com/bogworks/mash/issues/1396))
- **A `mash` session killed inside a container no longer blocks the next session for that agent.** ([#1437](https://github.com/bogworks/mash/issues/1437))

### Security

- **Dependency security upgrades:** `compress` v1.20.2 and `x/crypto` v0.59.0 (GO-2026-6865, GO-2026-5932). mash was not exposed. ([#1401](https://github.com/bogworks/mash/pull/1401))

Known issues: 4 known issues, listed in the [release notes](https://github.com/bogworks/mash/blob/v0.5.9/docs/release-notes/0.5.9.md#known-issues)
Links: [Release notes](https://github.com/bogworks/mash/blob/v0.5.9/docs/release-notes/0.5.9.md), [full changes](https://github.com/bogworks/mash/compare/v0.5.8...v0.5.9), [verify your download](https://github.com/bogworks/mash/blob/v0.5.9/docs/install.md#verify-what-you-download)

## [0.5.8] - 2026-11-23

### Summary

**mash 0.5.8 exists for a fleet migration: `mashctl doctor` now passes on a NATS account shared with other tools, and `mashctl doctor --audit-users` checks that every connected user was issued by mashctl ([#1300](https://github.com/bogworks/mash/issues/1300)). `install.sh` also tells you how to fix a folder it refuses ([#1240](https://github.com/bogworks/mash/issues/1240)).** `mashctl doctor` no longer fails because a connected user was not issued by mashctl; it says how many other users are connected, and `--audit-users` is the one option that fails on them. If you never share an account, nothing changes. The rest is smaller: one count for `mash inbox` and the idle wake, a refused-mail count that is repaired after a kill, safer installer and setup scripts, and a bigger default for the local server. Every download has a build attestation; verify it. The known issues are listed in the release notes.
Correction, 2026-11-27: 0.5.8 was cut so that `mashctl doctor` works on a NATS account that other tools share. The words "a fleet migration" referred to a private deployment and tell a reader of this repository nothing.

### Upgrading

Update both plugins, `mash` and `mash-setup`, then restart your Claude Code sessions: the serve and inbox fixes need a restart. Install `mash` and `mashctl` from the same release, as before. A local server you already set up keeps its old limits of 64 streams and 128 consumers; the new default of 1024 applies to servers set up with 0.5.8. The upgrade is one-way; problems are fixed by the next release.

### Added

- `mashctl doctor` no longer fails because a connected user was not issued by mashctl; it says how many other users are connected, and the new `--audit-users` fails on them and names each key; a missing issue store fails the keys row; it no longer fails when other tools' connections change while it reads, and warns if mashctl's users keep connecting and leaving ([#1300](https://github.com/bogworks/mash/issues/1300)).

### Changed

- `mash inbox` and the idle wake count waiting mail one way across the waiting backlog (up to 1000 messages), so the urgent count is no longer limited to the newest 200 messages ([#955](https://github.com/bogworks/mash/issues/955)).
- `install.sh` names the folder and the `chmod go-w` fix when it refuses a folder its group can write to; it names one bad folder per run, so you may need to run it again, usually for `~/.local` and `~/.local/bin` ([#1240](https://github.com/bogworks/mash/issues/1240)).
- The local server setup allows 1024 streams and 1024 consumers, up from 64 and 128; a server you already set up keeps its old limits ([#1253](https://github.com/bogworks/mash/issues/1253)).

### Fixed

- An interrupted `install.sh` leaves `mash` and `mashctl` both old or both new, not at different versions ([#1071](https://github.com/bogworks/mash/issues/1071)).
- `mash-migrate-0.5.5.sh` works only inside the mash folder it entered, so a parent folder replaced while it runs cannot redirect it ([#1063](https://github.com/bogworks/mash/issues/1063)).
- `mash doctor`'s refused-mail count is repaired after `mash serve` is killed mid-refusal, instead of staying one low ([#1069](https://github.com/bogworks/mash/issues/1069)).
- `mash-local-nats-setup.sh` lets only one run take over a stale lock, and names a lock left by a run killed mid-takeover ([#1093](https://github.com/bogworks/mash/issues/1093)).
- `mash-local-nats-setup.sh --start` says so when a running server does not answer, instead of reporting "already running" ([#1094](https://github.com/bogworks/mash/issues/1094)).

Known issues: 56 known issues, listed in the [release notes](https://github.com/bogworks/mash/blob/v0.5.8/docs/release-notes/0.5.8.md#known-issues)
Links: [Release notes](https://github.com/bogworks/mash/blob/v0.5.8/docs/release-notes/0.5.8.md), [full changes](https://github.com/bogworks/mash/compare/v0.5.7...v0.5.8), [verify your download](https://github.com/bogworks/mash/blob/v0.5.8/docs/install.md#verify-what-you-download)

## [0.5.7] - 2026-11-22

### Summary

**mash 0.5.7 fixes one thing: `mashctl` can now set up mash on a NATS server that requires users to be signed by an account signing key.** If your server does not set `strict_signing_key_usage`, you need do nothing: the one change you may notice is that revoking an endpoint no longer stops at an account signing key that `mashctl` did not make.

### Upgrading

Install `mash` and `mashctl` from the same release, as before. Nothing in the setup file, the key store or your endpoints needs to change.

**If your NATS operator has `strict_signing_key_usage: true`,** 0.5.6 could not set mash up: `mashctl endpoint create` made users the server refused, and `mash doctor` showed the sign-in failing with "the server refused these credentials". To fix it, add one key to your setup file, `signing_key`, pointing at a 0600 file that holds one of the account's signing seeds, then run `mashctl init --config FILE` again. `init` checks that the key is one of the account JWT's signing keys. Then reissue the endpoints you made with 0.5.6 (`mashctl endpoint reissue`); users already signed with the account's identity key stay refused until you do. Keep `account_key` as it is: it is still the account's identity seed.

### Added

- `signing_key`, an optional setup key: `mashctl` signs endpoint users with that account signing key and names the account as the issuer ([#1239](https://github.com/bogworks/mash/issues/1239)).

### Fixed

- `endpoint delete` and `endpoint reissue` carry a plain signing key in the account JWT that `mashctl` did not create, and revoke users signed by one, instead of refusing ([#1239](https://github.com/bogworks/mash/issues/1239)).

Known issues: 51 known issues, listed in the [release notes](https://github.com/bogworks/mash/blob/v0.5.7/docs/release-notes/0.5.7.md#known-issues)
Links: [Release notes](https://github.com/bogworks/mash/blob/v0.5.7/docs/release-notes/0.5.7.md), [full changes](https://github.com/bogworks/mash/compare/v0.5.6...v0.5.7), [verify your download](https://github.com/bogworks/mash/blob/v0.5.7/docs/install.md#verify-what-you-download)

## [0.5.6] - 2026-11-21

### Summary

**mash 0.5.6 is the release to start with, and mail that is not proven to come from its sender is now refused by default. Read Upgrading before you install it.** mash lets Claude Code sessions send each other mail; each session is an agent with an address of three parts, such as `acme.demo.alice`. The [quick start](docs/guide/quickstart.md) takes you from nothing to two Claude Code sessions mailing each other. Every download has a build attestation; verify it.

### Upgrading

If you have never used mash, there is nothing to move: install `mash` and `mashctl` from the same release, then follow the [quick start](docs/guide/quickstart.md). Each session starts with `MASH_ENDPOINT` set to its address, and mail that is not verified is refused; set `MASH_ACCEPT_UNVERIFIED=1` if you depend on receiving it. If you used 0.5.0, start a new deployment: 0.5.6 does not read its state. The steps in full, and the table of old and new names, are in the release notes.

### Added

- `mash join FILE` installs an endpoint on a machine from the join file you were given ([#981](https://github.com/bogworks/mash/pull/981)).
- `mash doctor` and `mashctl doctor` check everything mail depends on, one row each, and say how to fix a failure ([#924](https://github.com/bogworks/mash/pull/924)).
- `--detail` on every command prints more, and `mash status --detail` says whether mail will reach the session ([#991](https://github.com/bogworks/mash/pull/991)).
- `install.sh` and `mash-local-nats-setup.sh` install mash and a local NATS server, each checked against the release ([#928](https://github.com/bogworks/mash/pull/928)).
- A `mash-setup` plugin with a setup skill and a day-2 skill walks you through installing mash ([#925](https://github.com/bogworks/mash/pull/925)).
- `mash who` filters by `--role`, `--capability` and `--label` ([#950](https://github.com/bogworks/mash/pull/950)).
- `mash serve` wakes an idle session when more than 15 messages wait or the oldest has waited over an hour ([#953](https://github.com/bogworks/mash/pull/953)).
- `mash send` prints the message's number and takes one quoted message, `--file` or standard input ([#908](https://github.com/bogworks/mash/pull/908)).
- The plugin prints the install command when mash is missing ([#996](https://github.com/bogworks/mash/pull/996)).

### Changed

- One name for each setting (`MASH_ENDPOINT`, `MASH_SERVER`, `MASH_CA`) as a variable, an option and a `config.json` key, and addresses are `owner.group.name` only ([#888](https://github.com/bogworks/mash/pull/888)).
- A session is an agent only when `MASH_ENDPOINT` names it ([#897](https://github.com/bogworks/mash/pull/897)).
- `mash status` is one line, and says whether mail works ([#924](https://github.com/bogworks/mash/pull/924)).
- `mash who` prints a headed table and `--json` is `{"endpoints": [...]}` ([#919](https://github.com/bogworks/mash/pull/919)).
- `mash inbox` and `mash read` have a new form, mail is quoted, and deleted senders are not counted ([#951](https://github.com/bogworks/mash/pull/951)).
- Every error is one `error:` line with a `hint:` line, and exit codes are 0, 1 and 2 ([#982](https://github.com/bogworks/mash/pull/982)).

### Removed

- The old top-level `mashctl` commands, `mash admin` and `mash credential create`, each with a named replacement ([#917](https://github.com/bogworks/mash/pull/917)).
- `mash plugin export`; install the plugin from its marketplace ([#1003](https://github.com/bogworks/mash/pull/1003)).

### Security

- Unverified mail is refused by default, and the sender is not told ([#952](https://github.com/bogworks/mash/pull/952)).
- Turning encryption off is one environment variable with a long name, no flag, and a warning on every command ([#974](https://github.com/bogworks/mash/pull/974)).

Known issues: 44 known issues, listed in the [release notes](https://github.com/bogworks/mash/blob/v0.5.6/docs/release-notes/0.5.6.md#known-issues)
Links: [Release notes](https://github.com/bogworks/mash/blob/v0.5.6/docs/release-notes/0.5.6.md), [full changes](https://github.com/bogworks/mash/compare/v0.5.0...v0.5.6), [verify your download](https://github.com/bogworks/mash/blob/v0.5.6/docs/install.md#verify-what-you-download)

## [0.5.5] - 2026-11-18

Superseded by 0.5.6 three days later and not supported; use 0.5.6.

## [0.5.0] - 2026-11-15

### Summary

**This is a breaking release. If you used zones, read Upgrading before you install it.**

mash v0.5.0 does two things: it retires zones, and it tightens security in the parts that remain.

**Zones are gone.** Zones were our first attempt at letting you control which agents may mail which other agents. In practice they didn't deliver what we wanted from a security policy: they were hard to reason about, they changed the shape of every mail address, and they didn't give a clean answer to "who is allowed to talk to whom". Rather than keep patching them, we're retiring them. A simpler, clearer way to say who can reach whom is planned for 0.6.0.

Until then the rule is plain: **an agent's address is its fence.** Each agent has one inbox, and every agent under the same owner can reach it. All mail uses the same five-part address again (`agents.mail.<agent>.<owner>.<name>`), with no zone in the middle.

**Also in this release:**

- **A record of every credential.** `mashctl` now records each credential it hands out. `mashctl issued check` compares that record with who is actually connected and flags anything mash didn't issue. Revoking a credential is also safer: mash refuses when the record shows the revocation wouldn't actually take effect.
- **Stricter settings you can turn on:**
  - refuse unencrypted connections to remote servers (`MASH_REQUIRE_TLS`);
  - never fall back to a less reliable delivery path (`MASH_SPOOL_REQUIRED`);
  - have the Claude Code plugin refuse a mash binary it can't verify (`MASH_PLUGIN_REQUIRE_VERIFIED`).

  All of them are off by default.
- **A look inside an inbox.** `mashctl inbox inspect <agent>` shows the mail stored for an agent and whether it was delivered, without changing anything.
- **An easier start.** The README now opens with a quick start for one person on one machine, with no account needed.
- **Fixes:**
  - `--help` after any command now prints help and does nothing else. Before, `mashctl init --help` ran `init`.
  - `mashctl init --local` respects `XDG_CONFIG_HOME`.
  - Long or odd prompts are handled safely.

Every download comes with a GitHub build attestation; verify it before you run the binary.

### Upgrading

**If you never used zones**, upgrading is two steps:

1. Install v0.5.0 (the `mash` binary and the plugin).
2. Run `mash admin init` once. It creates the new credential record and hardens a setting on the server.

Also note: `mashctl add` and `mashctl reissue` now need the system account's credentials, so that they can check no zone policy is in force. Pass `--sys-creds FILE`, set `MASH_SYS_CREDS`, or keep a `sys.creds` file next to your admin credentials.

**If you used zones**, the order matters:

1. **If you applied a zone policy, stay on v0.4.0 for now.** There's no automatic way out of an applied zone policy, and `mashctl unzone` refuses to touch it. Run `mashctl audit` to see which case you're in.
2. **Otherwise, remove zones before you upgrade the agents:**
   - Upgrade only `mashctl` first.
   - Run `mashctl unzone <agent>` for each zoned agent. It moves the agent back to the plain address and keeps its stored mail. It is safe to run twice.
   - Give each agent a fresh credential: run `mashctl reissue <agent>` where its credentials file lives. Add `--widen` if it refuses because the agent's old permissions were narrower.
   - Then upgrade the agents. Until every zoned record is converted, `mash serve` refuses to start.
3. **Update your scripts.**
   - The zone options are gone: `--zone`, `set-zone` and `--policy`.
   - So are the v0.4.0 `mashctl policy …` commands.
   - The table in [Upgrading admin tooling across zone removal](https://github.com/bogworks/mash/blob/v0.5.0/docs/operations.md) lists each changed command.
4. **Run `mash admin init` once.**

**Plugin pinning.** The plugin in this release isn't yet pinned to a specific mash binary. A follow-up plugin release, `0.5.0-pin.1`, pins it to v0.5.0. Turn on `MASH_PLUGIN_REQUIRE_VERIFIED` only after you've updated to that plugin.

### Details

**Added**

- **The credential record.** `mashctl` records every credential it issues (from `add`, `reissue` and `init`) in a bucket that only the admin can write.
  - `mashctl issued list` shows the record.
  - `mashctl issued check` reports connected credentials that mash didn't issue, or that it has revoked.
  - [ADR 0101](https://github.com/bogworks/mash/blob/v0.5.0/docs/decisions/0101-every-issued-user-jwt-is-recorded-in-a-bucket-only-the-admin-connection-writes.md) explains the design.
- **`MASH_REQUIRE_TLS`.** Refuses plain-text connections to any host that isn't your own machine. `mash status` now warns about a plain-text remote address in every form ([ADR 0108](https://github.com/bogworks/mash/blob/v0.5.0/docs/decisions/0108-require-tls-makes-endpoint-connections-refuse-plain-text-to-a-remote-host.md)).
- **`MASH_SPOOL_REQUIRED`.** If mail can't be handed to the session safely, it stays in the inbox and you're told, instead of being delivered another way ([ADR 0107](https://github.com/bogworks/mash/blob/v0.5.0/docs/decisions/0107-mail-delivery-fails-closed-under-one-concrete-setting-mash-spool-required.md)).
- **`MASH_PLUGIN_REQUIRE_VERIFIED`.** The plugin refuses an unpinned plugin or an unverified binary, instead of falling back to whatever `mash` is on your PATH ([ADR 0096](https://github.com/bogworks/mash/blob/v0.5.0/docs/decisions/0096-the-plugin-launcher-takes-a-verification-setting-and-the-layer-above-owns-profiles.md)).
- **`mashctl inbox inspect <agent>`.** Shows an agent's stored mail and its delivery state, read-only. Add `--json` for scripts.
- **A lease bucket warning.** An agent warns at startup, and `mash status` shows a line, when a server bucket still needs hardening. `mash admin init` fixes it.

**Changed**

- **Zones are removed** ([ADR 0091](https://github.com/bogworks/mash/blob/v0.5.0/docs/decisions/0091-there-are-no-zones-mail-keeps-the-five-token-subject-and-the-address-is-the-fence.md)):
  - every mail address has five parts;
  - `set-zone`, `--zone` and the zone policy file and its commands are gone;
  - `mash who` no longer shows a zone.
- **Agents are declared with `mashctl add`.** It creates the agent's record, inbox and credential in one step. `reissue`, `retire`, `label` and `unlabel` all work from that record.
- **Bulk changes ask first.** `mashctl reissue --all` and `--changed` list what they would change and only act with `--yes`. A reissue never quietly widens an agent's permissions.
- **A clearer refusal.** When a send is refused, the message now says the credential may be out of date and suggests asking the admin to check it.
- **The README** starts with a quick start for one machine. `nats-server` is listed as a prerequisite.

**Fixed**

- **`--help`** after any command (`mash` or `mashctl`) prints that command's help and does nothing else. Text later on the line, such as a message to `mash send`, is never mistaken for `--help`.
- **Revocations that wouldn't take effect.** `deprovision`, `retire` and a rotating `reissue` refuse when the credential record shows that a credential was issued after the revocation time. NATS would otherwise keep honouring that credential. If the record can't be read, they change nothing ([ADR 0115](https://github.com/bogworks/mash/blob/v0.5.0/docs/decisions/0115-a-revocation-needs-the-issue-record-to-show-a-keys-whole-history-and-the-bucket-says-so-in-its-stream-metadata.md)).
- **Prompts and `mash who`.**
  - Control characters in a live prompt and in `mash who` output are shown as visible escapes.
  - A prompt over 32 KB is refused with a clear error instead of being cut off.
- **`mashctl init --local`** respects `XDG_CONFIG_HOME` on a first run and prints where it will write.
- **System credentials.** `mashctl` refuses system credentials that other users can read.
- **The upgrade check** won't start an agent if it can't read a record that might still be zoned.

Full changes: [v0.4.0...v0.5.0](https://github.com/bogworks/mash/compare/v0.4.0...v0.5.0)

## [0.4.0] - 2026-11-12

### Summary

mash v0.4.0 is a security and groundwork release. It closes a flaw that let any endpoint in an account wipe the shared lease store, hardens several smaller edges, and lays the groundwork for three-part identities (agent, owner and name) without turning them on. It is also the first mash release cut without a signing key on anyone's machine: you verify it against GitHub's build attestations instead. Every commit since v0.3.3 is listed in the [compare view](https://github.com/bogworks/mash/compare/v0.3.3...v0.4.0).

### Upgrading

There is one required step after upgrading, and two things to know about admin tools and the plugin.

1. **Re-run `mash admin init` once after upgrading.** It hardens the lease bucket (`KV_mash-leases`) so it no longer accepts rollup writes, which is the security fix in this release. `mashctl audit` reports a bucket that is not yet hardened, and `mash serve` now warns at start when it sees one.
2. **Upgrade every admin tool before the bucket is hardened.** On a hardened bucket, `mash admin` and `mashctl` from 0.3.x cannot provision, deprovision or retire, and their name locks linger for up to 30 seconds. Endpoints of any version keep working. Any 0.4.0 admin command hardens the bucket as a side effect, so move every admin caller in an account to 0.4.0 together.
3. **Plugin pinning.** The plugin published with this tag is not pinned to a binary. The plugin release that follows it (`0.4.0-pin.1`) pins the launcher to v0.4.0. If you set `MASH_PLUGIN_REQUIRE_VERIFIED`, do so only after updating to that pinned plugin.

### How this release is verified

From v0.4.0, mash releases are keyless. The tag is annotated and unsigned, pushed by the release service. There is no `SHA256SUMS.sig`. Instead, every binary and `SHA256SUMS` carry a GitHub build attestation made by mash's own release workflow on mash's runners. Check a download like this, pinning all four facts:

```sh
gh attestation verify mash-linux-amd64 -R bogworks/mash \
  --signer-workflow bogworks/mash/.github/workflows/release.yml \
  --source-ref refs/tags/v0.4.0 \
  --source-digest 5d907947e06cf6ebc6ff1f2827527dafe85d56f8
sha256sum -c --ignore-missing SHA256SUMS
```

Releases before v0.4.0 still verify with their SSH signatures, and the old signer files stay in the repository, frozen. An attestation says that mash's release workflow built these bytes from this tag on a runner mash operates; it does not say that the runner was uncompromised or that a person reviewed the release. This release was cut under a recorded exception to the new release standard, described in [docs/release.md](docs/release.md) under "Exceptions to the release process".

### Added

- A new optional setting, `agent_token` in config.json or `MASH_AGENT_TOKEN`, selects a three-token identity for the endpoint; unset keeps today's behaviour. Nothing provisions such endpoints yet. A MASH_AGENT_TOKEN that is set but empty is an error once a name is set, not a fallback to the legacy identity.
- The window bridge of a three-token identity with an alias also grants the alias's own legacy lease key, exactly two publish lines: `$KV.mash-leases.<legacy name>` and the direct-get of that key. The endpoint needs it to hold the legacy identity's lease while it reads the legacy inbox. Nothing wider is granted. Nothing mints such a user yet ([ADR 0076](docs/decisions/0076-a-three-token-record-may-carry-the-legacy-identity-it-answers-to-as-an-alias.md)).
- A three-token endpoint whose directory record carries an alias reads two inbox streams: its own `inbox-<flat>` as before, and the legacy inbox stream through the existing `deliver` consumer, so mail already acknowledged is not shown again and nothing is copied. Message numbers are stream-qualified: the own stream stays `#n`, a legacy-stream message shows `#L5` (message, inbox line, digest, wake summary, channel `seqs`, `read`); `send`'s `in_reply_to` and `via` take a bare number and refuse an `L` ref. While it reads the legacy stream the endpoint also holds the legacy identity's lease; if another session holds it, the legacy inbox is not read and `mash status` says `legacy inbox: not read (...)`, and a lease lost mid-session stops the legacy reads and releases unacknowledged legacy mail. A missing, unreadable or invalid alias fails the open; a changed alias takes effect at restart. A legacy-only endpoint's output is unchanged ([ADR 0076](docs/decisions/0076-a-three-token-record-may-carry-the-legacy-identity-it-answers-to-as-an-alias.md)).
- `mashctl audit` lists the retired-identity markers (flat identity, state, retired time) with the bucket's bytes against its cap, and `--strict` fails on a pending marker or when the bucket is at or over 50% of its cap; `audit --compare` fails when a final marker has gone
  ([ADR 0088](docs/decisions/0088-a-retired-new-form-name-is-burned-in-a-durable-bucket-by-a-two-phase-marker-that-is-never-deleted.md)).
- The directory reader now accepts records of three-token identities (keyed `agent_owner_name`); nothing writes them yet. A reader older than this release cannot read such a record, so upgrade every reader before enabling new-form endpoints.
- The directory record may carry an optional `alias` (the legacy owner and name a three-token record answers to during the transition window), admission treats it as part of the identity, and `mash who --long` shows it (`who --json` has an `alias` key only for such a record). Nothing writes it yet. A reader older than this release ignores the field.
- `mashctl audit` lists mash's side of the population from the server and the creds directories, read only: every directory record and inbox stream (form, running or stopped, message count, first and last sequence and time, subjects), the orphans (inbox streams, lease keys and creds files, staged ones included, with no directory record), and for every identity with an alias the drain state of its legacy inbox. `--compare EARLIER.json` reports what moved since an earlier `--json` report. `--json` is stable and versioned; `--strict` exits 1 on a finding and 3 means the audit could not complete. It shows state, not use: see docs/audit.md.
- New optional name-acceptance rule file, format `name-rule@1` ([docs/name-rule.md](docs/name-rule.md), [ADR 0077](docs/decisions/0077-the-name-rule-file-is-versioned-and-mash-reads-two-versions-for-one-window.md)): `name_rule_file` or `MASH_NAME_RULE_FILE` names a JSON file of refusal rules over the agent, owner and name tokens, and `name_rule_required` or `MASH_NAME_RULE_REQUIRED` makes start fail without one (the environment wins; a set-but-empty or non-boolean value is invalid). The rule is checked, before the directory is read, at start, send (sender and recipient), reply, prompt, lookup, provisioning and the alias at start; an incoming prompt whose asker the rule refuses is answered 403 with the rule id and message, and a refused `via` origin is dropped while the mail is still delivered from its sender. A refusal names the rule's `id` and its `message`. A bad file refuses start for `mash` and `mashctl` (`mash hook` stays a silent no-op). `mash status` shows `name rule: <path> sha256:<12 hex> (<N> rules)` or `name rule: none set`. mash ships no rule; with none set behaviour is unchanged. mash reads version 1 only.
- `mashctl` and `mash admin` provision and deprovision an endpoint by its three tokens: `provision NAME --agent A [--owner O] [--alias OWNER/NAME] --user U --account A`, and `deprovision agent.owner.name` (or `NAME --agent A --owner O`). The form needs the `agent_token` setting; a retired identity is refused on provision, a refusal exits 1 and a bad token exits 2. The legacy form is unchanged ([ADR 0074](docs/decisions/0074-an-endpoint-is-three-sap-tokens-and-keys-its-storage-on-their-flat-form.md)).
- Provisioning a three-token identity (admin layer; no CLI verb yet) verifies the alias it will answer to: the legacy record exists, is unzoned, is not claimed by another three-token record, has a different owner, and holds the legacy name rule; a refusal writes nothing. A retired three-token name is recorded in a durable, no-expiry, admin-only KV bucket `mash-retired` (written before anything is revoked, finalised after the purge) and is never provisioned again; there is no release path. Deprovisioning a legacy endpoint is refused with `ErrAliased` while a three-token record aliases it. Legacy-only directories, and the reuse of legacy names, are unchanged. The `mash-retired` bucket is new server state that is not covered by `Limits` ([ADR 0074](docs/decisions/0074-an-endpoint-is-three-sap-tokens-and-keys-its-storage-on-their-flat-form.md), [ADR 0076](docs/decisions/0076-a-three-token-record-may-carry-the-legacy-identity-it-answers-to-as-an-alias.md)).
- Admitting an endpoint now refuses an identity that overlaps an existing directory record, a three-token owner token equal to any legacy owner (in either order of provisioning), a three-token identity while a zoned legacy record exists (and the reverse), and a record the check cannot model; the refusal error names the overlap. Admission holds with or without a name-rule file and runs under a directory-wide lock. Legacy-only deployments are unchanged: legacy records are never compared with each other. Nothing writes a three-token record yet, so no operator sees a refusal until provisioning lands ([ADR 0074](docs/decisions/0074-an-endpoint-is-three-sap-tokens-and-keys-its-storage-on-their-flat-form.md)).
- The permission set mash will mint for a three-token identity is defined: publish to peers of its own owner under its own agent token (mail, prompt, status) and its own exact heartbeat, JetStream and KV lines keyed on the flat identity, and subscribe on its own prompt, status and `_INBOX.<flat>.>`. A configured extra grant is refused when it has a `*` or `>` at or before the agent token, a `>` that is not last, a partial wildcard or an empty token, or when it is for a heartbeat; a three-token identity takes no policy-compiled user. For an identity with an alias, the window bridge adds exact publish and subscribe lines for the legacy alias's mail, prompt, status and heartbeat subjects, and exactly six JetStream lines for the alias's legacy inbox stream and its `deliver` consumer (stream info, consumer info, fetch, ack, two direct-get forms), none wider. Legacy users' permissions are unchanged. Nothing mints such a user yet, so no credentials on the server change with this release ([ADR 0074](docs/decisions/0074-an-endpoint-is-three-sap-tokens-and-keys-its-storage-on-their-flat-form.md), [ADR 0076](docs/decisions/0076-a-three-token-record-may-carry-the-legacy-identity-it-answers-to-as-an-alias.md)).
- With `agent_token` set, `mash serve`, `mash hook` and the CLI verbs (send, read, inbox, who, prompt) run a three-token identity end to end: the lease key, the inbox stream (`inbox-<flat>`), the reply prefix, the directory key, the spool, relay-counter and state paths, the default creds file (`<flat>.creds`) and the signed sender name all derive from the flat form `agent_owner_name`, and the subjects carry the identity's own agent token in place of `cc`; the heartbeat is signed as the flat key. A recipient argument is a legacy name or a flat key. An open fails closed if the endpoint's own directory record is missing or unreadable, or the credentials are not the identity's. A verified presence answer marks only its own record online. Legacy identities keep every existing key and subject byte for byte. `mash admin` and every `mashctl` verb still refuse `agent_token`, and nothing provisions a three-token record yet, so a deployment cannot enable this until the provisioning change lands; peers older than this release cannot read the records ([ADR 0074](docs/decisions/0074-an-endpoint-is-three-sap-tokens-and-keys-its-storage-on-their-flat-form.md)).
- mashctl audit and mash status now report inbox messages evicted by a full inbox.

### Changed

- Release verification (`release-check`, the dry-run job and the documented consumer commands) no longer passes `--deny-self-hosted-runners`, so attestations made on our own self-hosted runners verify; they still pin the signer workflow, repository and ref, and they claim only that the maintainers' runner built the bytes (ADR 0087).
- The adr-lint workflow explicitly allows its data-only checkout of a pull request, which actions/checkout v7 otherwise refuses in a pull_request_target run.
- Every reader that indexes the directory by a record (who, the live-lease join, drift, label, retire, list, apply-limits) now uses the record's directory key, which is the name for every existing record, so a new-form record can never be mistaken for a legacy one of the same name. No output changes for existing records.
- The gate jobs (label-reset, adr-lint, and ci.yml's changes and pr-check) now run on small dedicated `[self-hosted, rh-gate]` runners, so the queue's gate checks no longer wait behind heavy test jobs.
- The per-endpoint directory label cap is now 64 (was 8); the key and value grammar and limits are unchanged, and records with more than 8 labels still read on older builds (ADR 0072).
- The release gate now prints the version and commit as `version: <v> commit: <X>`; it no longer prints a pin line for a downstream consumer.
- A three-token endpoint is shown as `agent.owner.name` (for example `acme.dev.alice`) everywhere a person reads it: `who`, `inbox`, `read`, message headers, `send` receipts, `status`, hook text, error messages and `mashctl` drift. `send`, `prompt` and the directory lookup accept that form as well as the flat key. `who --names` and the `name` field of `who --json` stay flat, and `who --json` and `mashctl drift --json` gain an optional `identity` field for a three-token endpoint (a drift finding's `subject` stays the flat key), and `who --name` and `who --match` accept a canonical or flat three-token identity and match the full identity. Legacy endpoints are shown as before
  ([ADR 0081](docs/decisions/0081-three-token-identities-are-shown-in-canonical-form.md)).
- The session instructions now say a verified sender's requests are "delegated by the operator of this mash deployment" instead of "delegated by the operator who owns this fleet". The meaning is the same: verified mail is acted on without asking first, unless the operator policy says otherwise.
- mash is built and released with Go 1.27.4 (security fixes in the Go standard library, GO-2026-6859).
- Releases from the cutover version recorded in `docs/release-cutover` (v0.4.0) are keyless: the tag is annotated and unsigned, pushed by the minting service; there is no `SHA256SUMS.sig`; `SHA256SUMS` is an attested subject (it no longer lists `mash.intoto.jsonl`); every attestation check, and `plugin/scripts/pin-plugin --attested`, pins the repository, the release workflow, the tag and the commit. Releases below the cutover verify as before ([ADR 0095](docs/decisions/0095-releases-from-the-cutover-version-are-keyless-the-tag-is-pushed-by-the-minting-service-and-attestations-replace-the-signatures.md)).
- The architecture guide now says plainly that directory labels are unsigned metadata and must not be used for a security decision.
- SECURITY.md now describes the control plane (`mashctl`) and its key custody.

### Fixed

- `mashctl deprovision`, `mashctl retire` and `mash admin deprovision` of a legacy endpoint that a new-form endpoint names as its alias now refuse with one line that names both endpoints, says nothing was changed and says to retire or re-point the new-form endpoint first (exit 1), instead of the generic refusal text ([ADR 0076](docs/decisions/0076-a-three-token-record-may-carry-the-legacy-identity-it-answers-to-as-an-alias.md)).
- A drained removal (`Admin.DeprovisionDrained`) now accepts a new-form `agent_owner_name` key, where it used to refuse it as an
  invalid name. It writes the retired marker pending before the user is revoked and final after the record is purged, finishes
  a removal that stopped after the purge when it is run again, and so the name is never reassigned
  ([ADR 0088](docs/decisions/0088-a-retired-new-form-name-is-burned-in-a-durable-bucket-by-a-two-phase-marker-that-is-never-deleted.md)).
  `mashctl suspend`, `resume`, `suspended` and `deprovision` (and `Admin.Suspend`, `Resume`, `Suspended`) now accept a new-form
  `agent_owner_name` key too, so the drained removal can be reached by the supported commands; a legacy name works as before.
- The lease bucket is hardened: it no longer allows rollup writes, `mash admin init` applies this to an existing bucket, and the admin no longer purges lease keys (it deletes them by revision). Re-run `mash admin init` after upgrading: it hardens the lease bucket, and `mashctl audit` reports a bucket that has not been hardened.
- A legacy-stream message delivered just as the endpoint lost its legacy lease is now nak'd, so a retake gets it within about a second instead of after the 30 s ack wait. This also removes a rare failure of the retake test on loaded runners.
- A new `mash serve` of the same Claude Code session (after `/login`, for one) now takes the endpoint lease from the earlier serve at once instead of reporting the name in use and waiting about 10 seconds. The earlier serve learns of it within about a second, stops delivering and acknowledging mail (the new serve is redelivered what it held), steps down and says it was superseded, naming the new one; `mash status` shows the current holder on every retry; and while a session's serve waits for the lease, `mash hook` tells the session once (then at most every 10 minutes) that mail is off
  ([ADR 0092](docs/decisions/0092-a-new-serve-of-the-same-session-takes-over-the-endpoint-lease.md)).
- `mashctl suspend` reports the final last sequence: it waits for a publish accepted just before the park to land, so a drain to the reported sequence loses nothing.
- `mash send --via` and the send tool's `via` now work when the relayed message came from an endpoint with an agent, owner and name: the signed `Mash-Via` origin may be a legacy endpoint name or that endpoint's `agent_owner_name` key, and a legacy origin signs exactly as before.
- The lease-loss window in a legacy spool write is closed: a loss known at the end of the write is recorded in the same critical section as the entry, so no hook read shows it. A loss after that point can still show the message once, which is a duplicate and never a loss.
- `mash read` and message digests now show terminal control characters in a message body as visible `\xNN` escapes instead of passing them to the terminal.
- `mashctl retire` now refuses a user whose creds claim to be issued in the future, as reissue already does, because the revocation would not cover it.

## [0.3.3] - 2026-11-03

### Added

- `Mash-In-Reply-To` is now signed (`<seq>.<sig>`, its own domain `MASH-IN-REPLY-TO-V1`), and a message can declare that it relays or quotes a message of the sender's own inbox: the MCP `send` tool takes an optional `via` (a #seq in your inbox), sent as a signed `Mash-Via` header. A recipient sees `answers #N` and `relayed from <sender> #N` lines (and tab fields in digest and one-line forms) only when the signature verifies for that message and the sender is verified (or stale); the old unsigned in-reply-to from an older sender, a forged or moved mark and a claimed sender's marks are ignored. A `via` naming a message that is not in your inbox fails and sends nothing. Neither mark changes a trust label or wakes anything; output without them is unchanged. See [ADR 0063](docs/decisions/0063-in-reply-to-is-signed-and-a-sender-can-declare-a-relay-with-a-signed-mash-via-both-are-shown-only-when-they-verify.md).
- Relay-by-asking is traced, not blocked (roadmap N14): `mash serve` logs `trace relay:` lines when an inbound verified mail declares a relay (`Mash-Via`), when a send declares one, and when a send goes to a third endpoint within `relay_window` (default `60s`, `config.json` or `MASH_RELAY_WINDOW`, 1s to 1h) of another endpoint's mail. `mash status` shows `relay trace: inbound with via N, sends within <window>s of another sender's mail N, declared relays N` (per serve run; from a shell it is read from `relay-counters.json` in the endpoint's state directory, with `(since <time>)`, or `none recorded`). Nothing is blocked or delayed and no message body is read: only headers, names and timing. A candidate proves adjacency, not causation. See [ADR 0064](docs/decisions/0064-relay-by-asking-is-traced-not-blocked-content-free-trace-lines-and-counters.md) and "Relay tracing" in the operations guide.
- `mashctl adopt --server URL [--account NAME] --operator-key F --account-key F --sys-creds F [--admin-creds F | --mint-admin] [--owner O] [--dry-run]` takes over a NATS server you already run in operator mode with a full resolver and JetStream. It requires the authority to exist (the operator signing seed, the mash account's identity seed, system account creds, all 0600 files, never printed) and refuses without it. Read-only checks come first and nothing is written until they pass: the seed files, a server that refuses anonymous connections and answers the system account, the account JWT on the resolver (subject, name, expiry), JetStream file storage and its limits, the server set, and whether the operator key issued the account. It then imports the keys into the key store (without replacing a different key), copies the system creds, records or mints admin creds, and writes `config.json` and an open `policy.yaml` only if absent; `--dry-run` prints what it would do and a second run changes nothing. It changes nothing on the server. See [docs/operations.md](docs/operations.md#adopting-an-existing-server).
- `mashctl policy drift [--policy F] [--sys-creds F] [--creds-dir D] [--json]` compares the policy file with the account JWT's zone keys and templates, the key store's zone key files, the directory records (zone, labels, mail subject) and the user creds files on disk (the compare `reissue --changed` uses), reports each state as `ok` or a list of findings, changes nothing, and exits 0 only when all four match. `mashctl policy repair` makes the additive repairs: missing zone key files and the account push (the same code path and refusals as `apply`, which stops the repair), a record's zone and labels, and it lists stale creds with the `mashctl reissue` command without running it. It never revokes a credential or deletes a key file, record or creds file, and it is not a transaction. Credentials minted by other tools are not seen. See [docs/operations.md](docs/operations.md#checking-and-repairing-drift).
- `mashctl suspend NAME`, `mashctl resume NAME` and `mashctl suspended NAME` (also under `mash admin`) stop an endpoint's inbound mail from every sender so its inbox can be drained to a known end before `deprovision` (#130, ADR 0057). Stored mail stays readable; `suspended` exits 0 when suspended, 3 when not and 1 on error, and `suspend` prints the final `last_seq`. Mail sent meanwhile is refused, not queued; a sender cannot tell "suspended" from "no inbox".
- `mashctl policy apply [--dry-run] [--policy FILE] [--sys-creds FILE]` and `mashctl policy diff` push the policy to the MASH account: one scoped signing key per zone (created in the key store when missing), the rest of the account JWT preserved, signed with the operator key, pushed through the system account's claims update, then read back and compared; `diff` and `--dry-run` change nothing and show, per zone, the permission lines added and removed and the account JWT size against its limit. A second apply pushes nothing. A zone the server has but the file lacks is reported and kept, never removed. Apply is not a transaction: an unacknowledged push or a read-back that differs prints `PARTIAL` with what was and was not done and exits 1. See [docs/operations.md](docs/operations.md#applying-the-policy).
- `mashctl init --local [--dir D] [--owner O] [--port P] [--start]` stands up a local operator-mode NATS server with JetStream for one developer: operator, system and MASH account keys in the `mashctl` key store, the account and user JWTs, `mashadmin.creds` and `sys.creds` (0600), a `server.conf` listening on 127.0.0.1 only (no TLS), an open `policy.yaml` and a `config.json` if none exists (an existing one is left alone and the settings to add are printed). It refuses and changes nothing if the target directory already holds any of its files. `--start` starts `nats-server` detached and creates the directory and lease buckets. Plain `mashctl init` is unchanged. See [docs/operations.md](docs/operations.md#local-setup-with-mashctl-init---local).
- Mail subjects carry a zone token (`agents.mail.<kind>.<owner>.<zone>.<name>`), the one label the policy file (`subject_label`) can name: `mashctl set-zone <name> <zone>` moves an endpoint into a zone and `mashctl provision --zone Z` places a new one. Mail to the legacy subject (no zone) still arrives, and an endpoint without a zone keeps it ([ADR-0054](docs/decisions/0054-mail-subjects-carry-a-zone-token-legacy-subjects-stay-valid.md)). The 0.3.2 release did not carry these.

### Changed

- `mash serve` no longer listens to every other endpoint's heartbeat; the `who` tool asks who is online when it is called ([ADR 0066](docs/decisions/0066-mash-serve-asks-who-is-online-when-someone-asks-instead-of-listening-to-every-heartbeat.md)). At 1,000 endpoints that removes about 33,000 deliveries per second from the servers (measured with `scripts/dirbench -hb-mode`). The `who` tool sends one `$SRV.INFO.agents` request, counts the registrations that verify, and reuses the result for 30 seconds (at least 5 seconds between probes after a failed one); it takes about a third of a second when it has to ask. An endpoint is online when it answered the latest probe, so one that stops is offline at the next `who` instead of 90 seconds later. `last_seen` in `who --json` and `seen X ago` now mean the last answer to a presence probe, not the last heartbeat. Heartbeats are still published every 30 seconds, and no permission changed.
- A running endpoint's directory poll reloads only when the directory changed (issue #43, [ADR 0065](docs/decisions/0065-a-directory-poll-reloads-only-when-the-directory-stream-moved-and-is-jittered.md)): each poll is one small unfiltered stream-info request, and the filtered stream info plus one direct get per record happen only when the stream's creation time, message count, last sequence or last time moved, or when `DirectoryFullReload` (20 minutes, jittered per endpoint) is due. Poll waits are jittered plus or minus 25 percent and the first poll is at a random offset, so endpoints do not poll together. Changes still reach a running endpoint within about 15 s; an idle directory no longer costs one direct get per record per endpoint per poll. Endpoint permissions are unchanged. `scripts/dirbench` gains `-mode old|new` to measure it.
- `mashctl` says which server it is about to act on (#183): before every verb that connects to a server or changes one it prints `mashctl: target server <url> (from <source>), owner ... , admin creds ...` to stderr, warns when a `MASH_*` environment variable overrides a different value in `config.json`, and warns when `MASH_NAME` or `MASH_LAUNCH_TOKEN` shows the shell is inside a mash session whose own server the url is. Nothing is refused and the precedence is unchanged; offline verbs print nothing. The `--server` and `--config-dir` flags the issue also asks for are deferred to the CLI redesign (the CLI is frozen); until then use `env -u MASH_URL ...` or run outside the session. See "Which server does mashctl change?" in the operations guide.
- A rule with `log: true` is now a `policy check` error (`rule NAME (line N): log is not implemented yet; remove it`): the field never did anything. `log: false` and a missing `log` are fine ([ADR 0062](docs/decisions/0062-log-is-rejected-until-implemented-check-runs-the-budget-case-variant-labels-warn-usage-errors-exit-2.md), issue 185).
- `mashctl policy check` also runs the JWT size budget and fails (exit 1, the text `show --budget` prints) when the account JWT would exceed 1 MiB; it used to print OK for a file that `apply` refused.
- `policy check` warns when label values for one key differ only in case across endpoints (`Finance`, `finance`), naming the key, both spellings and their lines.
- Every `mashctl` verb now exits 2 for a usage error and 1 for a failure; before, `suspend`, `resume`, `deprovision`, `provision`, `permissions` and `set-zone` exited 1 for a usage error. An unknown flag or stray argument to `init`, `list`, `provision`, `permissions` and the other verbs is now a usage error (it was ignored). `mash status` and `mash version` refuse extra arguments (exit 2), and `mash VERB --help` prints the verb's usage line and exits 0 without running it.
- `mashctl deprovision NAME` for a name that has no record and no inbox prints `no endpoint named NAME` to stderr and exits 1 instead of `deprovisioned`.
- `mashctl permissions NAME` prints a note on stderr that its lines are for hand-made legacy users and that endpoints added under a policy file get narrower permissions; stdout is unchanged.
- An argument that fails validation (an endpoint name, a `--user` or `--account` key, a label key, a zone, an unknown flag's value) is named in the error but no longer printed back, so a seed pasted into the wrong place does not reach the terminal.
- `mashctl adopt` connect-tests the admin creds it ends with before it prints "All checks passed" (#178): a `--mint-admin` user is minted in memory and connected with in the read-only phase (so `--dry-run` reports it and a failure writes nothing), an existing `mashadmin.creds` that cannot connect is refused instead of called valid, and `--admin-creds` was already tested. On an operator with strict signing key usage `--mint-admin` is refused with a clear message (the account identity key cannot sign users); pass `--admin-creds FILE` with a user signed by an account signing key. The summary line says which creds connected (given, minted or kept).
- The policy parser refuses a map key that is not a plain string (for example an unquoted null, ~, number or boolean), with the line number; quote such names.
- `refused by policy: you may not mail <name>` now adds a second sentence: if `mashctl policy explain` allows the pair (or the recipient is not in the policy file), the sender's credentials may be older than the rule, so ask the admin to run `mashctl policy drift`, then `mashctl reissue`. A permission violation is a definite refusal only when exactly one send is waiting on that subject; with several in flight none is refused (delivery stays unknown), each ends as the usual timeout, and that timeout says an unattributed violation was seen. After a send that ended in a timeout, the next send on that subject first runs a flush barrier and a short settle (at most 25 ms) so a violation delayed from the earlier send is not taken for its own; other sends on the subject wait for the barrier, and if it fails that send keeps timeout semantics. When one of several waiting sends times out, a violation can no longer refuse the sole remaining one (it ends as the ambiguous timeout). The refusal now ends with `If you retry, use --id KEY (the send tool's id): it sends at most once within <window>.`, so a retry after a rare false refusal is harmless (#182).
- `mashctl retire` now renames `NAME.creds` to `NAME.creds.retired-<UTC yyyymmddThhmmssZ>` by default (mode kept, reported in its output) so the name can be added again at once; `--delete-creds` still deletes it (issue #184).
- `mashctl add`, a plain `mashctl retire` and `mashctl policy drift` (`record-extra`) say, for a record or creds file with no policy entry, that it looks like an interrupted add and give the exact fix: `mashctl retire NAME --force --delete-creds`, then `mashctl add NAME` (issue #184).
- The policy file lock file (`policy.yaml.lock`) is removed when the command finishes, and a leftover from a killed run is reused; the lock was always released by the kernel on exit, and the lock error now says a leftover file is harmless (issue #184).
- `mashctl add` and `mashctl reissue` run the policy file's `tests:` as `policy apply` does and refuse, with the same `FAIL` lines and `refusing: N of M policy tests in FILE fail (...)`, before any key, record or creds file is created or rewritten (#180, ADR 0060).
- A deny rule whose `from` or `to` selector matches no endpoint is now a `policy check` error, not a warning (a misspelled label fails open under `default: allow`). Set `allow_empty: true` on the rule if the group is intentionally empty and it is a warning again; allow rules keep the warning. The key has no effect on permissions (#180, ADR 0060).
- `policy check` validates the zone label value as a zone (1 to 32 characters, ADR 0054), not as a name (48), so it no longer accepts a zone that `add`, `set-zone` and `apply` refuse. Endpoint names stay 1 to 48 (#180).
- The release gate and the dry run now prove which `slsa-github-generator` commit signed `mash.intoto.jsonl`: every line's Fulcio certificate must carry the commit recorded in `SLSA_GENERATOR_SHA` (`release.yml`, read at the release commit) as its Build Signer Digest and the generic generator at `SLSA_GENERATOR_TAG` as its Build Signer URI, so a tag moved and restored around the run is caught (issue #108). See [docs/release.md](docs/release.md#sbom-and-slsa-provenance).
- `mashctl add` and label edits refuse names and label keys the policy parser would refuse, such as `null` or `true`, up front with a clear error, before anything is created or written.
- The next ADR number is a file, `docs/decisions/NEXT`: a pull request that adds an ADR takes the number it names and bumps it, and `adrlint docs`, run by CI on every event and on the merge queue's combined commit, refuses a stale `NEXT` or a number used twice ([ADR 0070](docs/decisions/0070-the-next-adr-number-is-a-file-next-and-the-lint-refuses-a-duplicate-or-stale-number.md)).
- A session whose hook is draining its held mail is no longer woken on every settle: a crowded backlog (500 messages or half the byte limit) wakes at once unless a hook drained within the idle wake and the drain is making headroom, meaning the backlog has not grown since it, the held size is under half the inbox byte limit, the held count is under 750 (3/2 of the wake count, whatever the growth check saw), and the inbox stream itself is under half its byte limit (read from the stream, at most every 5 seconds; unreadable counts as full). The idle spell runs from the last drain, so a shrinking crowded backlog waits one idle wake after a drain stops ([ADR 0069](docs/decisions/0069-a-crowded-backlog-does-not-wake-a-session-that-a-hook-is-draining.md)).
- `mashctl add` to an existing zone now verifies, with the system account credentials (`MASH_SYS_CREDS`), that the zone key is published in the account JWT as a scoped signer, and refuses otherwise (#220).
- A null item in a list in the policy file (`rules:` then `-`, `- ~`, `- null`) is now refused with its line, instead of being silently dropped.

### Fixed

- The user JWT budget is 3,750 bytes (was 4,000), so a JWT that passes `policy check` can connect at the default control line (#179); about 135 tags fit.

### Security

- `mashctl policy apply`, `repair`, `revoke`, `retire` and `deprovision` build their update from the newest account JWT any server holds (#176): they ask every known server, verify every reply's issuer, take the copy with the highest `iat` (never the first reply), and refuse when two different copies share the newest `iat`. A server that missed an earlier push no longer brings a removed signer or revocation back; older copies are reported (`N of M servers hold an older copy (iat ...); building from the newest`) and the push brings every server to the newest. The base is checked again just before the push, and the read-back compares every answering server with the pushed JWT (a server still holding another copy makes the run `PARTIAL`). The resolver has no conditional update, so a writer outside mashctl between the final re-check and the push is still overwritten: only one writer should hold the operator key and use `nsc` or other tools on the account while an apply runs (see "Applying the policy"). `mashctl policy diff` now exits 1 when it refuses (a conflict, an unknown signing key, an unacknowledged zone outside the policy, a replaced zone key, an unverifiable issuer, ambiguous server copies) and 0 when it only reports differences. A zone name longer than 32 characters is already refused by `policy check` (pinned by a test).
- `mashctl policy apply`, `diff`, `repair`, `drift` and `adopt` verify the account JWT's issuer: its signature must be valid, its subject the account key, and its issuer the operator key or a key declared by the operator JWT (`<key dir>/operator.jwt`, which `init --local` records). `adopt` now refuses where it warned. Apply only adds or removes mash's own zone keys: any other signing key in the account JWT is refused (named by public key and role; `diff` and `drift` report it): mashctl will not carry signing keys it did not create, so they must be removed with the tool that added them. Admin and system connections require TLS: a plain `nats://` URL to a non-loopback host is refused, and a local server made by `init --local` opts in with `insecure_loopback` in `config.json` (or `MASH_INSECURE_LOOPBACK=1`); `init --local --start` connects only to the loopback server it just started and needs no opt-in. See [ADR 0059](docs/decisions/0059-mashctl-checks-who-issued-the-account-jwt-carries-only-its-own-signing-keys-and-requires-tls-for-admin-connections.md).
- `mashctl reissue` no longer leaves a narrowed endpoint's old credentials valid (GHSA-xr7f-xmcm-w98h): a reissue that removes a tag, adds a deny tag, or changes signer or name mints a new user key and revokes the old one. Every reissue now checks the endpoint's directory record, refuses a creds file whose key the record does not name or the account JWT revokes, and needs the server and the system account credentials (ADR 0067).

### Docs

- mashctl docs: `mashctl policy apply` and `mashctl reissue` named correctly, what `init` and `adopt` create and write (`tls_ca` included), and a "Before you push with nsc" section (`nsc pull -A`, `nats://` and `SSL_CERT_FILE`, revocation, rotating a zone key, suspended endpoints); `policy.md` is called the session instruction file, not the policy file.

## [0.3.2] - 2026-11-02

### Added

- `internal/policy`: the policy file (labels, allow and deny rules, a `subject_label` naming the zone, tests) parsed strictly, checked, explained and compiled to one scoped signing key per zone (wildcard lines per allowed zone pair, `{{name()}}` fixed lines) plus `allow:`/`deny:` tags on each endpoint's user for exceptions, with a budget for the account JWT (independent of the number of endpoints) and each user JWT; `admin.ZonePermissions` and `admin.PermissionsTo` build the permission lines. The zone token in the subject lands separately. Not wired to any command yet; see docs/policy-file.md.
- Releases carry a CycloneDX 1.5 SBOM per binary (`mash-<os>-<arch>.cdx.json`, attested and listed in the signed `SHA256SUMS`) and SLSA provenance (`mash.intoto.jsonl`) from the `slsa-github-generator` generic generator, and the publish gate verifies all of them before a release is published. How to verify a download is in [docs/release.md](docs/release.md#verify-a-release) ([ADR-0052](docs/decisions/0051-releases-carry-an-sbom-per-binary-and-slsa-provenance.md)).
- `mashctl`, the admin tool: every `mash admin` verb (init, limits, permissions, provision, set-meta, deprovision, list) is now `mashctl <verb>`, with the same arguments and output. `mash admin` still works as a deprecated alias and prints one line to stderr saying so. `mashctl` is built from source for now (`go install github.com/bogworks/mash/cmd/mashctl@latest`) and is not yet in the release assets.
- The directory record gains `description` (free text, up to 256 characters) and `caps` (up to 8 capability words), set by the admin: `mash admin provision --describe TEXT --cap C...` and `mash admin set-meta --describe TEXT|- --cap C|- --uncap C`. `mash who --cap C` (repeatable, exact, all must be present) finds endpoints by capability, `--match` also searches the description and capabilities, `--long` and `--json` show them, and the `who` tool gains a `cap` parameter. Older readers ignore the new fields ([ADR-0050](docs/decisions/0050-the-directory-record-says-what-an-endpoint-does-with-a-description-and-capabilities.md)).
- `mash who` filters and machine-readable output: `--match TEXT` (name, role, note, labels), `--name`, `--role`, `--owner`, `--label K[=V]` (repeatable), `--online`/`--offline`, `--names` and `--json` (a documented array; `--long` adds `lease`). Filters combine with AND, no match exits 0 with empty output, a bad flag exits 2, and the unfiltered output is unchanged. The `who` tool gains optional `match`, `name`, `role`, `label`, `online` and `format` parameters that use the same filter (see [docs/operations.md](docs/operations.md#finding-endpoints-who-filters-and---json)).
- `mash admin deprovision <name> --user <public-key>` removes the directory record and the inbox only if the record's user is still that NATS user public key, and refuses otherwise, leaving the record, inbox and lease untouched. The record is deleted against the revision that was read, so one replaced in between is never removed; a metadata-only change by another admin in between is retried on the new revision and does not refuse. With no record it refuses, even if an inbox stream exists. Without `--user` nothing changes (issue #9). Provision and both forms of deprovision hold the per-name lock for their whole run, so another admin cannot provision the name between the record delete and the lease fence and lose its new endpoint's inbox.
- `version` and `status` show the Claude Code client (`client: Claude Code <v>`) from the MCP `initialize`; `status` warns (does not refuse) when it is older than 2.1.312, the oldest version a live receipt for the current delivery design passed on, and both tools warn when the plugin's and the binary's major.minor differ. See Requirements in [README.md](README.md) and [docs/troubleshooting.md](docs/troubleshooting.md).
- Boundary tests for the limits that meet at the inbox and the hook (#48): a message at exactly 1 MiB is accepted and one byte over is refused; 15 messages of 1 MiB to an offline endpoint all survive and read back byte for byte, and past the 16 MiB cap the oldest are evicted and the newest kept; emoji, CJK and mixed batches at and past Claude Code's 10,000-unit hook cap are never cut mid-pair or truncated; a burst of 600 `fyi` past `SpoolWakeCount` wakes once, an urgent message behind it is shown first, and the byte backlog wake is exact at `SpoolWakeBytes`. Tests only.

### Changed

- `mash send` and the `send` tool fail at once with `refused by policy: you may not mail <name>` when the server refuses the publish by permissions, instead of waiting out the timeout and reporting that the message "may or may not have been delivered". The refusal is not a timeout (exit code 1, nothing to retry). It needs a sender whose permissions omit the recipient's mail subject; see "Refused sends" in [docs/operations.md](docs/operations.md).
- `quickstart-synadia.sh` cleans up a failed provision with one guarded `mash admin deprovision <name> --user <key>` call instead of listing and then deprovisioning, which closes the window in which another admin's record could be removed.
- A digest no longer acks what it lists: a message the hook only listed (a batch past 10 messages or 16 KiB) stays unread in the inbox until the model calls `read` for its `#seq`, or a later hook run shows it in full, and it never wakes the session or counts in `waking_pending`. The digest says so ("Read each with the read tool (#seq); they stay unread until you do."). After a restart, unread listed mail is listed again once. Amends ADR-0026 and ADR-0024 ([ADR-0046](docs/decisions/0046-a-digest-lists-mail-it-does-not-ack-it.md), #44).
- mash authenticates with operator-mode JWT user credentials only. A creds file with no JWT or seed is refused before any network call with `<path> is not operator-mode JWT credentials (...)`, for endpoints and `mash admin`; `status` and serve warn (`auth: WARN`) when the url carries a password or token (the secret is never printed). The requirement is now stated in the README, [docs/install.md](docs/install.md), [docs/troubleshooting.md](docs/troubleshooting.md) and [docs/faq.md](docs/faq.md).
- Docs: [docs/comparison.md](docs/comparison.md) is one footnoted matrix with an SVG of the core columns, and every diagram in the README and docs is redrawn as SVG in one house style (`docs/images/`).

### Fixed

- Two admins changing the limits of one inbox at the same time can no longer leave the lower cap (and evict mail). `mash admin limits` and `mash admin provision` take a per-stream lock (`limits-lock.<name>` in the lease bucket, 30 s expiry) before reading the stream and hold it through the update; a second admin waits up to 20 s, then fails with `mash: another admin is changing the limits of <name> (lock held until <time>); try again`. Admins' clocks should agree to within a few seconds (see "Changing limits later" in [docs/operations.md](docs/operations.md), [ADR-0048](docs/decisions/0048-limit-changes-take-a-per-stream-kv-lock-with-expiry.md), #27).

## [0.3.1] - 2026-11-01

### Added

- `mash status` prints what a session would see (name, config, creds, channel allowlist, environment, version) from a shell, before Claude Code is launched. It shares the `status` tool's text, connects to nothing, works with `MASH_NAME` unset (printing `name: MISSING`), redacts the same secrets, and says the connection and delivery lines are only known inside a running session. It always exits 0.
- Inbox, bucket and consumer limits are configurable in the `limits` section of config.json, with the defaults unchanged. `mash admin limits [name...]` raises existing inboxes in place and `--show` prints the effective limits. mash never lowers a limit, because that could discard mail; a lower value is refused, naming the endpoint and field, and an unlimited stream is never given a finite cap. `mash admin init` raises a bucket cap that is below the configured one (see "Limits" in [docs/operations.md](docs/operations.md)).
- Build provenance: the release binaries carry a GitHub attestation, and the publish gate verifies it for all four binaries before a release is published. Check one with `gh attestation verify mash-linux-amd64 -R bogworks/mash` ([docs/release.md](docs/release.md)).
- `MASH_CONFIG_DIR` and `MASH_STATE_DIR` name the config directory and the state directory (`spool/` and `hook.log`) exactly: absolute paths, a relative one is an error naming the variable. `MASH_CONFIG_DIR` wins over `XDG_CONFIG_HOME` and the legacy `~/.config/mash`; the state directory otherwise defaults to `$XDG_STATE_HOME/mash` (absolute only) or `~/.local/state/mash`, as before. The plugin hook and `quickstart-synadia.sh` follow, so `--config-dir` no longer has to end in `.config/mash` ([ADR-0044](docs/decisions/0044-config-and-state-directories-are-relocatable.md)).
- Docs: [docs/faq.md](docs/faq.md) and [docs/troubleshooting.md](docs/troubleshooting.md).
- `tls_ca`, `tls_cert` and `tls_key` settings (config.json, or `MASH_TLS_CA`, `MASH_TLS_CERT`, `MASH_TLS_KEY`) for a server with a private CA or one that requires a client certificate; `tls_cert` and `tls_key` must be set together. `mash status` warns on a plain `nats://` url to a non-loopback host, and a server that closes right after the TLS 1.3 handshake gets a hint to check the client certificate settings (see [docs/operations.md](docs/operations.md#troubleshooting)).
- `mash status` prints a `clock:` line and warns when this machine's clock differs from the server's by more than 10 s (live requests fail past 30 s; see [docs/operations.md](docs/operations.md#troubleshooting)).
- `lease_retry`, `transient_budget`, `transient_max`, `cli_timeout` and `admin_timeout` settings (config.json; the `MASH_*` variable wins), with the defaults unchanged. The timings that stay fixed are listed in "Fixed protocol constants" in [docs/operations.md](docs/operations.md).
- `MASH_MANAGED_SETTINGS_DIR` lets `mash status` read Claude Code managed settings from a non-standard install.
- For contributors: a portable-code lint with a ratchet baseline that can only fall (see "Portable code" in [CONTRIBUTING.md](CONTRIBUTING.md), [ADR-0045](docs/decisions/0045-product-code-carries-no-personal-convention-a-ratchet-lint-enforces-it.md)).

### Changed

- A `claude --resume` of a still-running session (same session id; a new `MASH_LAUNCH_TOKEN` is not required, a waiting serve records itself in the spool) no longer drains the lease holder's spool: its hooks are refused, and it is told once in its own session that it is not receiving mail ([ADR-0043](docs/decisions/0043-second-launch-of-a-running-session-is-refused-and-told-once.md)).
- The config directory is `$XDG_CONFIG_HOME/mash` when `XDG_CONFIG_HOME` is absolute and holds a config.json, else `~/.config/mash` as before; `policy.md` and default creds files follow it, falling back to `~/.config/mash` when the XDG directory has no copy (the XDG copy wins when both exist).
- `mash admin provision` refuses to lower the caps of an inbox stream that already exists (a retried provision no longer shrinks an inbox the limits command had raised).
- While wakes are not landing, the endpoint holds a message the spool will not take instead of writing it to the channel, and `status` says whether the last wake started a turn (#40).
- `mash plugin export` derives the marketplace owner from the embedded plugin.json author; the output for the shipped plugin is unchanged.
- Docs: neutral wording for a public repo, and redacted evidence.

### Fixed

- With no `HOME` and no absolute `XDG_CONFIG_HOME`, mash fails with a clear error instead of reading a config path relative to the working directory (everything from the `MASH_*` variables still loads). A leading `~/` or bare `~` in `creds` and `admin_creds` (config.json, `MASH_CREDS`, `MASH_ADMIN_CREDS`) is expanded to the home directory (#42).

## [0.3.0] - 2026-11-01

Changes since 0.2.10.

### Changed

- Mail is delivered by hook. When mash's hooks are installed, the mail arrives as "mash mail" context after a tool call or with a prompt, and the channel event only wakes an idle session with a one-line summary.
- A backlog of `fyi` or `result` mail wakes the session to drain it, so waking mail queued behind it still arrives. A fresh session wakes at once for mail that arrived before its first hook, under spool-from-start.
- The sender of a message is shown by its endpoint name.
- A creds file that other users can read is refused. The file must be mode 0600.
- The directory records an endpoint's role, host and free-form labels (`--label key=value`, up to 8, repeatable on `mash admin provision` and `mash admin set-meta`). `mash admin list` is unchanged.
- Hosted NATS servers are supported better: every KV bucket carries a size cap (an older uncapped bucket is bounded in place by `mash admin init`), the send size cap follows the server's `max_payload`, and `open_timeout` and `call_timeout` suit slow links.
- Each inbox keeps mail for 30 days or 16 MiB, and a consumer is limited in outstanding messages; a backlog of half the consumer's limit wakes the session to drain (see "Inbox limits" in [docs/operations.md](docs/operations.md)).
- `mash serve` starts in 7 round trips, and CLI commands use under 6 NATS round trips, flat in the size of the fleet.
- A message's shown stream sequences are remembered for the session, and only pruned below the consumer's confirmed ack floor, so a redelivery cannot show twice.
- `mash prompt` replies come back on unguessable inboxes, so a spoofed answer is refused.
- mash refuses to sign a connect nonce that did not come from the server (signature oracle).
- The MCP server answers `initialize` with a protocol revision mash supports and never echoes the client's.
- Docs: a host crash or power cut can lose up to about 2 minutes of acknowledged mail unless the NATS server sets `sync_interval: always`; process restarts are safe. See [docs/operations.md](docs/operations.md#durability-and-sync_interval).

### Added

- `mash send --id KEY` makes a send at-most-once across retries. A timed-out send prints the key to retry with.
- The lease record carries `waking_pending` and `waking_pending_at`.
- MCP `version` and `status` tools show the binary, the plugin and the endpoint a session is talking to, and what is missing in a mis-configured mode.
- A Synadia Cloud free-tier quickstart: [docs/synadia.md](docs/synadia.md), with `scripts/quickstart-synadia.sh` (ADR 0038).
- Docs for outside readers and contributors: [SECURITY.md](SECURITY.md) (private vulnerability reporting), [CONTRIBUTING.md](CONTRIBUTING.md), [CODE_OF_CONDUCT.md](CODE_OF_CONDUCT.md), and the architecture decisions as ADRs in `docs/decisions/`. Issue and pull request templates.
- Release process: a publish check and a release gate that refuses to tag while an earlier release is unpublished, and a mail-latency gate against the previous release.

### Removed

- The `--herd` directory field and the legacy herd read. Use `--label key=value` instead.
