# mashctl: creating, labeling and deleting endpoints

Endpoints are made by `mashctl endpoint create`, and every endpoint carries the same kind of permission set, the owner-line set for its address `owner.group.name` (it may mail the endpoints of its own owner and read what it needs to; the owner is the fence). `mashctl endpoint permissions ADDRESS` prints that set. A NATS user is signed by the account's signing key when `signing_key` is set (`signing.nk`), and by the account identity key (`account.nk`) when it is not; both are in the key directory, `<config dir>/keys` or `MASH_KEYS_DIR`, and the user carries its permission set in its JWT; there is no policy file and no tag. See [ADR 0052](decisions/0052-mashctl-mints-nats-users-and-holds-the-account-signing-key.md).

`endpoint create`, `reissue`, `delete`, `list`, `show`, `set`, `unset`, `suspend`, `resume`, `inbox` and `permissions` take an endpoint as `owner.group.name`: dotted, three parts. A bare name, the flat key `owner_group_name` and the slash form are refused (exit 2).

The syntax, output and exit codes of each command are in the [generated reference](reference/mashctl.md), which is tested against the program. This page explains how the commands fit together; `mashctl endpoint create`, `reissue`, `delete`, `list` and `show` are described [below](#mashctl-endpoint-create); `mash key create` makes the endpoint's own key, and `mash join` installs its creds file from the join file.

## Prerequisites

Minting a user needs the account's identity key (`account.nk` in the key directory). `mashctl init --config` does not create that key: it imports the account seed you already hold (`account_key` in the setup file) and makes mash's storage on the server. Creds minted with that key authenticate at once: nothing has to be pushed to the account first. `mashctl` also signs every directory record, issue record entry and retired name with it, so each command that writes one of them needs the key, `set` and `suspend` included. On an operator with `strict_signing_key_usage`, set `signing_key` to one of the account's signing seeds (`signing.nk` in the key directory) and `mashctl` signs with it instead.

## Connections and trust

`mashctl` refuses admin creds and system account creds (`system_creds` in `config.json`) that other users can read, as mash does for endpoint creds: the file must be a regular file with no group or other permission bits (`chmod 600 FILE`). A symlink is followed and the file it points to is checked; a missing file keeps its own error.

Every connection requires TLS; the rules, the private CA and the one override are on [TLS](nats-server.md#tls) (see also [Turning encryption off](install.md#turning-encryption-off)). `doctor`, `endpoint delete`, `endpoint reissue` and `init` verify the account JWT's signature, subject and issuer (the operator key, or a key declared by `<key dir>/operator.jwt`). Admin and system connections never add servers the server advertises. See [operations](operations.md#writing-the-account-jwt-revocation).

## Which server does mashctl change?

`mashctl` takes its server, owner and admin credentials from `config.json`; the endpoint's own `MASH_*` variables win over the file, and the global flags `--server`, `--ca`, `--creds` and `--endpoint` win over both. Its owner is the owner part of an explicit endpoint (`--endpoint`, `MASH_ENDPOINT` or `endpoint` in `config.json`; any group and name will do), else the `owner` key of `config.json`, which `init` writes. It never comes from an installed endpoint's creds file, so installed endpoints do not change who `mashctl` acts as. Inside a mash agent session those variables are the session's, so `mashctl` would act on the session's own server. Before any verb that connects to a server, mashctl prints no line saying which server it will act on, so check the target yourself; it warns, on stderr, when an environment variable overrides a different `config.json` value or when `MASH_LAUNCH_TOKEN` shows the shell is inside a session. The notice appears once per terminal session, and again when a value it names changes; `--detail` always shows it. It informs and never refuses; `init`, `status` and the offline verbs print no warning. To choose the target explicitly, pass `--server`, `--creds` and `--endpoint`, or use `env -u MASH_SERVER -u MASH_ENDPOINT -u MASH_ADMIN_CREDS -u MASH_CA mashctl ...`, or run outside the session. See [operations](operations.md#which-server-does-mashctl-change).

## Setting up: `mashctl init`

```sh
mashctl init --config FILE [--dry-run]
```

`init` sets mash up on a NATS server you already run that meets the [requirements](nats-server.md#requirements); [Connect mash to your server](nats-server.md#connect-mash-to-your-server) walks through it. `mashctl` does not install or start NATS. The setup file is YAML with the keys `servers`, `ca`, `owner`, `admin_creds`, `system_creds`, `operator_key`, `account_key` and, optionally, `signing_key`: paths and addresses, never secrets (see [Setting mash up](operations.md#setting-mash-up-with-mashctl-init---config) for what each one is). It needs authority you already hold (the operator signing seed, the mash account's identity seed, system account creds, admin creds), because a server address does not prove it. It checks the files, the system creds, the account on the resolver, JetStream, the operator key and the admin creds without changing anything, then keeps the keys in the key store, copies the system creds to `<config dir>/server/sys.creds`, makes the buckets, records the admin user in the issue record and writes `config.json` (`servers`, `ca`, `owner`, `admin_creds`, `system_creds` and, with `signing_key`, `signing_key_pub`, the public key only). It prints `Initialized mash on <server> for owner <owner>`, or `Already initialized on <server>; nothing changed` when there was nothing to do; `--dry-run` prints `Would initialize mash on <server> for owner <owner>` and changes nothing. It changes nothing on the server except mash's own storage and the admin user's entry in the issue record; the cutover of a live account is a separate step you run (`mashctl endpoint create` for each endpoint).

## Status and limits

```sh
mashctl status
mashctl limits show
mashctl limits apply [prefix] [--dry-run]
```

`status` prints one line per configured server: `tls://host:4222: ok, 3 endpoints, 1 online`, or `tls://host:4222: not ok: the server did not answer`. It exits 1 when any server is not ok, and then prints `hint: mashctl doctor` on stderr. `--json` prints `{"server", "ready", "endpoint_count", "online_count", "reason"}` for one server, and `{"servers": [...]}` for several. With no configuration it, like every verb that needs one except `init`, prints `error: mash is not set up here` and `hint: mashctl init --help` (a verb that changes something adds `; nothing was changed`).

`limits show` prints the inbox size and age limits in force (`inbox size:  16 MiB`, `inbox age:   30 days`; `--json`: `{"inbox_bytes", "inbox_age"}`). `limits apply` raises existing inboxes to the limits in `config.json` and never lowers one: it prints `Raised 2 inboxes` or `Nothing to raise`. Its prefix is an owner (`acme`), an owner and group (`acme.demo`), or one address; the default is every inbox. See [Changing limits later](operations.md#changing-limits-later).

## The issue record

Every user JWT `mashctl` issues is written to the issue record, the `mash-issued` bucket, under the user's public key: a user minted with the account key (a kept key adds a revision under the same key, a rotated key adds an entry for the new key and leaves the old key's), and the admin user that `mashctl init` connects with (kind `admin`; `mashctl init --config` records it). The entry is written before the creds file or the directory record, so a user that can connect is always in the record, and a record that cannot be written stops the issue. An entry holds the public key, the address (the endpoint name), the owner, the kind (`endpoint` or `admin`), the tags, the generation (always 0: mash has no policy generation yet) the issue time (RFC 3339, UTC), the purpose, the key's newest issue time so far and, once mash has revoked the key, the revocation time. The newest issue time is `max_issued_at` (RFC 3339, UTC): the greatest `issued_at` of the key over that entry and every entry before it, so an entry written after the bucket dropped older revisions still holds it; an entry written by an older `mashctl` has none. The purpose is one of `issue` (a user minted with the account key, the admin user at `init`), `rotation` (the new key of a credential that rotates the user key) and `probe` (reserved for the policy gate's probe credentials; `mashctl` does not write it); a record from before the field reads as `issue`. `revoked_at` (RFC 3339, UTC) is left out until set: `endpoint delete` and `endpoint reissue` set it after the revocation succeeds, once and never cleared, and a key mash never recorded is skipped. A failure to set it prints `warning: user key U... is revoked, but the issue record was not updated with it: ...` on stderr and never fails or undoes the revocation. Nothing is removed from the record when an endpoint is deleted or its key is revoked: revocation is the account JWT's, and the record is the history of what was issued. `mashctl init --config` creates the bucket; a deployment from before the record gets it, hardened, the first time a user is minted and written. Users issued before the record existed are not in it until a credential is reissued under the same key.

`mashctl doctor` compares the user keys connected to every server with this record (its `keys` check, see [doctor.md](doctor.md#keys)): a key recorded as revoked that is still connected is a problem, and a connected key that mash did not issue is a problem only with `--audit-users` (otherwise the row says how many other users are connected). No key is exempt, not even the admin user the command connects with: `mashctl init` records it. The check needs `system_creds` in `config.json` and the number of servers is the count under `servers`, as for `endpoint delete`. There is no command that lists the record; one endpoint's own records are `mashctl endpoint show ADDRESS`. See [operations.md](operations.md#the-issue-record-and-the-check-of-it) for what it can and cannot see.

## Setting and removing values on an endpoint

```sh
mashctl endpoint set ADDRESS key=value... [--dry-run] [--json]
mashctl endpoint unset ADDRESS key... [--dry-run] [--json]
```

These change the endpoint's directory record (what `who --wide` shows). They connect with the admin credentials and need no file and no creds: the endpoint must have a directory record. The keys are `role`, `description`, `host`, `note`, `capability` and `label.NAME`.

- `set` gives each key its value and leaves every other field as it is. `capability=a,b` takes a list with commas and sets the whole list, replacing what was there. `label.team=blue` sets the label `team`. A label name is a letter, then up to 31 of `a-z 0-9 _ . -`; keys and values are checked as the directory checks them.
- `unset` clears each key. `unset capability` removes every capability; to remove one, set the list again without it. `unset label.team` removes the label `team`; a label that is not set gives a warning and exit 0.
- Both print `Updated endpoint ADDRESS`. A command that leaves the record as it is prints `Nothing to change on endpoint ADDRESS`.
- `--dry-run` prints `Would update endpoint ADDRESS: what` and `Nothing was changed.`, and changes nothing.
- `--json` prints `{"address": ..., "set": {...}}` or `{"address": ..., "unset": [...]}`, with `"dry_run": true` for a dry run and `"dry_run": false` otherwise.
- A key that cannot be set, a missing value, a key given twice and an unknown flag exit 2 and are not echoed back, except a key that is shaped like a key name (letters, digits, `.`, `_`, `-`, at most 40): that one is named. An endpoint with no directory record exits 1.

Labels do not change a minted user: the permissions of an endpoint do not depend on them, so setting one leaves nothing to reissue.

## Suspending an endpoint's inbound mail

- `mashctl endpoint suspend ADDRESS` refuses all inbound mail to ADDRESS's inbox and prints `Suspended endpoint ADDRESS`. Suspend does not revoke: it is reversible, and the endpoint can still connect with its creds. Stored mail stays readable and is not purged.
- `mashctl endpoint resume ADDRESS` restores delivery and prints `Resumed endpoint ADDRESS`.
- `mashctl endpoint show ADDRESS` shows `state: suspended` for a suspended endpoint, and `endpoint list` shows `suspended` in its STATE column.
- Both take `--json` (`{"address": ..., "online": ..., "suspended": ...}`). An endpoint with no inbox exits 1: `error: acme.demo.bob has no inbox`, hint `mashctl doctor`.

See [operations.md](operations.md#suspend-an-endpoints-inbound-mail).

## Checking the deployment

`mashctl doctor [--strict] [--json]` checks the server, mash's storage on it and every endpoint's records, changes nothing, and says how to fix what is wrong. It always prints every check (`ok`, `warn`, `FAIL`, or `skip` for one that could not run), then the count and one `hint:` line when the first problem has a fix. It reports state, not use: it cannot see publishes, connections or endpoints with no stream. Exit codes: 0 no problem (and no warning with `--strict`), 1 a problem, 2 usage. See [doctor.md](doctor.md).

## mashctl endpoint inbox

```text
mashctl endpoint inbox ADDRESS [--after NUMBER] [--limit n] [--json]
```

Lists the messages stored in one endpoint's inbox and whether each was delivered, so a test can prove what the transport kept and delivered. It never shows a message's text. It is read only: it uses stream info, a direct get of a message by sequence and consumer info of the existing `deliver` consumer, and nothing else. It never creates, updates, binds or fetches from a consumer, never acknowledges, and writes nothing to the directory, a bucket or a file. It runs with the same admin credentials as `doctor`.

- ADDRESS is read from the directory record, one key; an address that names no record is refused (exit 1).
- The default is the last 20 messages, oldest first. `--limit n` caps the count. `--after NUMBER` shows only the messages after that message number, as `mash inbox --after` does; with it the first n messages after the number are shown. A value that is not a whole number exits 2 with `error: --after must be a whole number`.
- Exit codes: 0 success, 1 a refusal (an unknown endpoint, no inbox) or it could not complete (no server, no credentials), 2 a usage error.

The text form prints a line with the count, then a table:

```text
2 messages for acme.demo.bob, 1 not delivered.

NUMBER  FROM             SENT    TRUST     DELIVERED  KIND  SIZE
7       alice            2m ago  verified  no         task  48 B
8       acme.lab.mallet  1m ago  absent    yes        task  61 B
```

TRUST says whether the claimed sender was proven: `verified`, `unknown-signer`, `claimed`, `absent`, `stale` or `forged` (malformed mail shows as `forged`); `-` when there is no label. DELIVERED is `yes` or `no`, and means only that the endpoint took the message off the server. Whether the endpoint then showed it or refused it is decided on the endpoint's own machine and mashctl cannot see it: by default an endpoint refuses everything that is not verified, so a `yes` beside any other trust label most likely means it was refused.

FROM is the sender's name when the sender is in the endpoint's owner and group, else its whole address, and `?` when the message names none. `--json` prints one object:

| field | meaning |
| --- | --- |
| `address` | the endpoint |
| `total` | the messages in the inbox stream |
| `undelivered` | the messages the `deliver` consumer has not delivered; all of them when the consumer does not exist |
| `refused` | the messages with a header fault among the newest 1000 stored |
| `refused_capped` | `true` when more than 1000 messages are stored, so older ones were not counted |
| `messages[].number` | the stream sequence |
| `messages[].from` | the sender's address |
| `messages[].trust` | the trust label, as in the text form |
| `messages[].delivered` | `true` when the sequence is at or below the consumer's last delivered sequence |
| `messages[].kind` | the `Mash-Kind` header |
| `messages[].size` | payload size in bytes |

Delivered comes from the consumer's cursors alone. NATS does not report acknowledgements above the ack floor, so a delivered message may be unacknowledged or acknowledged out of order, and the server does not say which. A per-message delivery count and ack time are not kept by JetStream or mash.

See also [doctor.md](doctor.md) for what `mashctl doctor` says about an inbox that lost mail unread or is nearly full.

## mashctl endpoint create

```sh
mashctl endpoint create ADDRESS [--out PATH] [--public-key PATH] [--dry-run] [--json]
```

Creates an endpoint: it signs the endpoint's user key with the account signing key, writes the directory record and the inbox, and records the key in the issue record. The record, the inbox and the issue record are written before the creds file or join file, so a user that can connect is always on record.

**The address** is `owner.group.name`: three tokens joined by dots. Other forms, such as `alice/dev/design` or a name alone, are a usage error. A group cannot be changed later: delete the endpoint and create a new one. The old address is never reused. Role, host, labels and the other directory fields are set after the endpoint exists, with `mashctl endpoint set`.

**With no option** the key pair is made on this host and `<config dir>/<address>.creds` is written (mode 0600). A creds file already at that path is first renamed to `<creds file>.bak.<UTC time>` (mode 0600, same folder), then the new one is written, and stderr says `backed up PATH to PATH.bak.TIME` when the command succeeds; a directory or a private-key file there is refused (see **Errors of create and reissue**). The endpoint can be used on this machine at once. The `mashctl` host holds the key while the command runs. The key is kept in `<creds file>.pending` until the creds file is written.

**With `--out PATH`** the key pair is made, the user JWT is signed, and nothing is installed on this machine. The command writes a join file at `PATH` for another machine. Take that file to the endpoint's machine and run `mash join` there. The join file holds the seed: move it as you would a creds file.

**With `--public-key PATH`** (which needs `--out`) the command signs a public key that the endpoint made with `mash key create`. No seed is made, and the join file holds the user JWT and no seed. On the endpoint's machine, `mash join` takes the seed with `--key`. The seed never reaches the `mashctl` host.

A key is used at one address, once. A key that was issued before, or revoked, is refused.

**The join file** is JSON, mode 0600, written to a temporary file in the same folder and then renamed. A join file, or another file with no private key in it, already at the path is first renamed to `PATH.bak.<UTC time>`; a directory or a private-key file is refused; the file of a killed run that already holds the new key is left as it is (see **A killed run** below). A folder that other users can write in (or its group, unless it is sticky), or that another user owns, or that is a link, gets a warning with the fix and the file is written anyway (this holds for `--out` on every form, and for the `<PATH>.pending` file beside it). The CA file may hold certificates only: only its `CERTIFICATE` blocks are copied, and a file with a private key or any other block in it is refused with `error: FILE must hold only certificates`. It has these fields and no others:

| Field | Holds |
| --- | --- |
| `mash_join` | `1`, the version of the format |
| `address` | the endpoint, as `owner.group.name` |
| `servers` | the server addresses from the configuration |
| `ca` | the certificate authority certificates as PEM text, read from the configured CA file, or `null` when none is configured (`mash join` then trusts the system roots) |
| `creds` | the whole text of the NATS creds file, user JWT and seed (without `--public-key`) |
| `user_jwt` | the user JWT alone (with `--public-key`) |

**Other options.** `--dry-run` connects, checks everything, says what it would do and changes nothing. `--json` prints one JSON object.

**What it prints.** On success:

```text
Created endpoint alice.dev.design
```

With `--out` a second line names the file:

```text
Created endpoint alice.dev.design
Join file: alice.dev.design.join
```

With `--dry-run` it prints one line, and with `--json` the same object with `"dry_run": true` (it is `false` in a real run):

```text
Would create endpoint alice.dev.design
```

With `--json`, `{"address": "alice.dev.design", "installed_here": true, "creds": "~/.config/mash/alice.dev.design.creds", "join_file": null, "dry_run": false}`, where `creds` is the installed credentials file. With `--out`, `installed_here` is `false`, `creds` is `null` and `join_file` is the path. With `--dry-run` the same keys report the planned paths, with `"dry_run": true`. Neither the seed nor the JWT is printed.

**Errors** are one line on standard error, `error: WHAT`, and at most one line `hint: COMMAND`; with `--json` they are `{"error": ..., "hint": ...}` on standard output. Exit codes: 0 done or planned, 1 failed, 2 the command line was wrong. For example:

```text
error: alice.dev.design already exists
error: alice.dev.design was deleted and its address cannot be used again
error: --public-key needs --out, the join file to write
hint: mashctl endpoint create --help
```

**A killed run.** Run the same command again. The key waits in `<creds file>.pending` (or `<PATH>.pending` with `--out`), so the second run finishes with the same key and removes the file. A run that is refused and leaves nothing to finish removes the `.pending` file it made. A file of an earlier run goes only when a run that resumes it has written the output and read the key back from it, or when another reissue changed the key while that run ran. After an unclear failure the file is kept and named. A refusal that says `already exists` or `was deleted` and keeps `PATH.pending` has a hint with the command that finishes or clears it: `mashctl endpoint reissue`, which takes the staged key when the endpoint has another one; or `mv -n` of the file in the way to a `.old` name, then the same command; or, for a deleted address, `mv -n` of the `.pending` file. A staged key that cannot be used (revoked, issued to another address, or with an issue record that cannot take it) is moved aside the same way, and the run that follows makes a new key: the same command, or `mashctl endpoint reissue` when the endpoint exists. Creds left at the creds path of an address with no endpoint are moved aside, not reissued. No hint of a refusal that keeps `PATH.pending` removes a file or writes over one. Where the issue record is damaged or incomplete, and where the account revokes the key and the record is full past what `mashctl init` raises, there is no hint: move the file aside yourself. The exception is a `--public-key` run beside its own marker, with a record that full: its hint moves the marker aside and makes a new key with `mash key create`. A staged key that the account does not revoke, with a record that full, has a hint that moves the file aside. A hint that moves a file takes the first free name of `.old`, `.old.1`, `.old.2` and on. A run that wrote its output and then could not remove `PATH.pending` exits 1 and says so: move that file aside, as the hint says, or the next `reissue` finishes with the key in it instead of making a new one. A run whose output file, read back, does not hold its key also exits 1 and keeps `PATH.pending`: run the command its hint says, which is the same one unless `PATH.pending` is gone by then. For a key made here the file has to hold its seed: a join file with the user JWT alone does not count. When the endpoint was renewed in between, or every credential of the account was cancelled, the credential in an output file the first run wrote no longer works, and the second run replaces that file with a new one. With `--public-key` the second run signs again and writes the join file. A creds file or inbox left by a run that never completed shows in `mashctl doctor` as an inbox with no endpoint record. Where `<file>.pending` exists, a file at the output path that the run did not write is not backed up: it is refused with `PATH already exists`. So a run that was stopped before it moved an old file aside is finished by moving that file yourself and running the command again. A stopped restore is the exception: its rerun backs up an older join file of the same key and address that holds the user JWT, as a `--public-key` run writes it, and replaces it ([ADR 0307](decisions/0307-a-restore-marker-names-the-join-file-it-found.md)). An older join file that holds creds, as a run without `--public-key` writes it, is refused like any other file: move it aside and run the command again. A restore is a `--public-key` reissue of the key the directory already names, for a key with no issue record or a damaged one.

## mashctl endpoint reissue

```sh
mashctl endpoint reissue ADDRESS [--out PATH] [--public-key PATH] [--dry-run] [--json]
```

Gives an existing endpoint new credentials and cancels the old ones. It revokes the old key on every server, then makes the directory record name the new key. The inbox and its unread mail stay. A session that runs as the endpoint must restart to read the new creds. The options work as for `create`.

**Before you run it:** mail the endpoint sent that a receiver has not read yet is refused by that receiver as `not verified` and cannot be delivered afterwards. The receiver's session, `mash status` and `mash inbox` say that mail was refused and what address it claims; `reissue` says this too (only a running `mash serve` that already holds it may still show it). Let the receivers read it first, or, when the key itself may stay, use [`endpoint renew`](#mashctl-endpoint-renew) instead (0.6.7 on). After a stolen key, do not wait: reissue at once, and send again from the endpoint what was not read.

With no option the new key pair is made on this host and `<config dir>/<address>.creds` is replaced. With `--out PATH` the command writes a join file for another machine and installs nothing here; on that machine, install it with `mash join PATH --replace` and restart its sessions. With `--out PATH --public-key PATH` it signs the endpoint's new public key and the join file holds the user JWT. `--public-key` needs `--out`.

On success it prints `Reissued credentials for alice.dev.design`, then a line that says what to do next (not with `--dry-run`, not in `--json`, and not when `--public-key` names the key the endpoint already has, since nothing was cancelled, nor when the run finishes a stopped `endpoint create`): `The old credentials no longer work. Restart any session using alice.dev.design now.` or, with `--out`, `The old credentials no longer work. Run mash join PATH --replace on the machine that uses alice.dev.design and restart its sessions.` (with `--public-key` the join file has no seed, so it is `Run mash join PATH --key <your seed file> --replace ...`; a path with a space or shell metacharacter is shown in single quotes; a plain `mash join` is refused there as already installed; the line folds at 80 columns), then, when a key was cancelled, `Mail it sent that is not read yet will be refused: send that once more.`, then `Join file: PATH` with `--out`. With `--detail` it adds the line `servers acknowledged: N`, with `Join file:` padded to the same column, and the `proved by applied record:` and `proved by stored record:` rows follow it; with `--json --detail` the object gains `servers_acknowledged`, `proved_by_applied_record` and `proved_by_stored_record`, the last two left out when empty. This is the only place `--detail` changes `mashctl`: every other command prints what it prints without it, in text and in `--json`. When a server lost the cancellation of a key that an earlier reissue replaced, `reissue` cancels that key again and ends with `Cancelled an earlier key of alice.dev.design again: a server still accepted it`; with `--json`, `cancelled_again` is the number of such keys, left out when 0. With `--dry-run` it makes the checks of the real run, except those made while the change is written: whether another command is changing the endpoint or the account at that moment, and under a policy whether the policy in force covers the endpoint. It prints `Would reissue credentials for alice.dev.design`, then, when the key would change, `Mail alice.dev.design sent that is not read yet would be refused.` and `Let the receivers read it first.`, and, for such a key, `Would cancel an earlier key of alice.dev.design again: a server still accepts it`, and with `--json` the same object with `"dry_run": true`. Under a policy a dry run also works without the operator key. It cannot read the account then, so it leaves out the checks of the servers and of whether a key is revoked, and prints `warning: the servers and the keys of alice.dev.design were not checked: under a policy that needs the operator key`. If the file cannot be written after the key changed, `PATH.pending` is kept and the hint is the same command again. With `--json` it prints `{"address": "alice.dev.design", "join_file": null, "dry_run": false}`; with `--out` `join_file` is the path. There is no bulk form: reissue takes one address.

`--public-key` naming the key the endpoint already has is refused: nothing would be rotated. Make a new key with `mash key create --out NAME.seed`. The one exception is a rerun after a killed `--public-key` reissue: the command leaves `<PATH>.pending` while the key changes, and a rerun with the same key and `--out` finishes the join file and removes `<PATH>.pending`. Only a join file for that key and address is kept or replaced; any other file at `PATH` is refused.

After `endpoint renew`, the account's revocation list has an entry for the endpoint's own key, dated before its newest credential. It cancels the old credential only, so `create` and `reissue` do not treat that key as revoked. They tell this from the key's issue record: the key is live when the newest entry written by a renewal is later than every revocation. Other entries do not count, because an older `mashctl` could date one later than its credential. Without a good record they cannot tell, and refuse. With no issue record, or a full one that no longer holds the renewal's entry, `mashctl endpoint reissue ADDRESS` gives a new key. A record is damaged or incomplete when it has an unreadable time, cannot be shown complete, or is full and none of its entries carries the key's newest issue time (entries from an older mashctl do not). Then no mashctl command replaces the key, and `endpoint reissue` and `endpoint delete` refuse it too: revoke it by hand in the account JWT (see [Revocation](#revocation)) and create an endpoint with another address.

Before it revokes, `reissue` refuses when the old key's issue record shows a JWT issued in the future, because the revocation would not cover that JWT; fix the clock. With no `--out` it also checks the existing creds file first: it must name this endpoint, hold a seed and a JWT for the same key, and match the directory's key and the account that signs. Move an unrelated file aside, as the hint says, and run again.

Two `mashctl` machines must not reissue the same endpoint at the same moment. The command checks the directory key after it writes and reports that another reissue changed the key if so; it cannot stop the race, and the older key stays revoked either way. On one host, `create` and `reissue` hold two locks for the whole run: the one on the creds file's `.lock` file, which `renew` takes too, and one for the file they write. The second is a file in the `locks` folder of the config folder, one for each output path however it is spelled (spellings that differ only in letter case have two locks, as on a macOS disk), so no lock file appears beside a file you name with `--out` (with no config folder it is `PATH.lock`). The operating system releases the locks when the run ends or is killed. Nothing is written into a lock file, and a lock file is not removed. The lock works on a local filesystem, not across hosts or on a network filesystem that does not honour `flock`.

`reissue` and `create` never replace or remove a `PATH.pending` that belongs to another address or key: they refuse, name the file and change nothing. With `--public-key` both refuse, before anything is written and in a dry run too, any `PATH.pending` that is not the marker of this rotation. When the file is the marker of a stopped `reissue --public-key` whose key the directory already names, the refusal says that the reissue finishes it, and the hint is that command: put the public key file of the stopped run where it says `PATH`. A marker beside the creds file gets `--out` naming that file, which `--public-key` needs. Any other marker is moved aside; then a `create` names `mashctl endpoint reissue` when the endpoint exists with another key, and nothing more for a deleted address. This holds for `create` and `reissue`, with and without `--public-key`. Without `--public-key`, a file that cannot be used as a staged key is named too, and the hint moves it aside. When the `--public-key` key itself is refused because it was revoked or its issue record has no room, and `PATH.pending` is its marker, the hint moves the marker aside first. For a deleted address no refusal of a key, or of a full issue record, names a new key, a `create` or a `reissue`: the message says that the address was deleted and cannot be used again, and the hint only moves `PATH.pending` aside, or there is none without that file, whatever the rest of this page says about such a refusal. So too for `renew` when the address is deleted while it runs: it has no hint. When mash cannot read the directory, it cannot know that the address was deleted, and the hint is as for any other address ([ADR 0318](decisions/0318-a-refusal-for-a-deleted-address-names-no-new-key.md)). `reissue` reads whether the supplied key is revoked again once it holds the locks. A staged key names no address, so one that another run staged and never recorded is not told apart from this run's own.

**A killed run** is finished by running the same command again. The new key waits in `<creds file>.pending` (or `<PATH>.pending` with `--out`). A reissue that stopped after the new credentials were written, or could not read the directory record back to confirm them, is finished the same way: it keeps the new key, confirms it and removes the `.pending` file, and does not revoke the new key. A join file whose credential a renewal cancelled in between is replaced with a new one. This holds with `--public-key` too.

## mashctl endpoint renew

```sh
mashctl endpoint renew ADDRESS [--wait TIME] [--again] [--dry-run] [--json]
```

Gives an endpoint a new credential for the key it already has, and cancels the old credential once the endpoint is seen using the new one ([ADR 0218](decisions/0218-a-same-key-re-sign-is-a-standing-mashctl-operation-delivered-to-the-endpoints-inbox.md)). The key does not change, so the endpoint's seed and its place in the directory stay as they are; nothing is written on the endpoint's machine. It needs no policy file and takes the system account credentials, because it reads the connections.

It refuses, and changes nothing, when the endpoint does not exist, is retired or suspended, or when the key's issue record is full for renew: it keeps 64 entries of one key, renew leaves the last one free, and none of them carries `max_issued_at`, so 63 or more were written by an older `mashctl`. A history whose entries carry it has no such limit, unless the bucket has no history marker ([Complete history](operations.md#the-issue-record-and-the-check-of-it)): there the key can have 7 entries, and a renewal that would write the eighth is refused with the hint `mashctl endpoint reissue ADDRESS`, because `mashctl` could not then cancel the old credential. At 63 entries one `mashctl endpoint reissue ADDRESS` solves it; at 64 `reissue` refuses the old key too, as `endpoint delete` does ([Revocation](#revocation)). It also refuses a revoked key, with the hint `mashctl endpoint reissue ADDRESS`: a key marked revoked in the issue record, or one the account JWT of any server, stored or applied, revokes at or after the newest issue time recorded for it. That holds for a waiting credential and with `--again` too. To read the revocations it needs an answer from every server.

The steps, in order:

1. Under the endpoint's name lock (the one `reissue` takes), it reads the key from the directory and the key's issue record. If the key is not the one it read before the lock, it stops.
2. It signs a new user JWT for the same key, with the endpoint's name and permissions, under the key that signs endpoints today. Its issue time is strictly later than every issue time recorded for the key: the command waits for the clock to pass that time (at most 10 seconds; a later time is refused as a clock error), then reads the issue time back from the token. The issue record gets the entry, tagged `renew` and naming the key that signed it, before anything is sent.
3. It stores the JWT, alone as the body, in the endpoint's inbox as mail with the headers `Mash-Credential: 1` and `Mash-Kind: fyi`. mashctl has no signing identity of its own, so it publishes over the administrator connection and the message carries no sender: a receiving `mash` labels it `[absent]`, and an endpoint that refuses unverified mail (the default) drops mail with that label before it reaches the session. How a receiver takes a credential from this mail is in ADR 0218. The mail stays in the inbox of an endpoint that is offline. If sending fails, the record entry stays and the command says the credential may not have been sent; run it again. If another message in the inbox already used the id of this mail, the server drops ours as a duplicate: the command says it was not sent, exits 1 and revokes nothing; run it with `--again`. An endpoint that may send mail to this one, such as another endpoint of the same owner, can do that on purpose: the id is made of the public key, which it can read in the directory, and the issue time, which it can guess. While it keeps doing so, `--again` can fail too and the renewal does not finish. The old credential keeps working, and no wrong credential is accepted.
4. It waits up to `--wait` (a number of seconds, or a time such as `30s` or `2m`; default 60 seconds, at most 1 hour) for proof: a connection of the endpoint's key whose JWT was signed by the same issuer and issued at the new time, seen in the connection list of the account. It reads every server. The key alone is not proof, because the old credential has the same key. No read runs past `--wait`, and a connection seen after it does not count; `--wait 0` reads once.
5. Only then does it take the name lock again and, holding it, read the key from the directory, the key's issue record and the servers' revocations. It pushes nothing if the key changed or was revoked, a server already revokes it at or after the new issue time, the record holds a newer credential (ADR 0115), or another command holds the lock. Otherwise it revokes the key in the account JWT on every server, at one second before the new issue time. A JWT issued at or before that time is refused, so the old credential stops working and the new one does not. It then releases the lock, reads the revocations back, and succeeds only when every server holds the cancellation.

An endpoint that never runs `mash serve`, and only runs commands such as `mash inbox`, is connected only while a command runs. Run `mash inbox` there while `renew` waits: the first run takes the new credential, and `renew` must then see a connection that uses it. It looks about every two seconds, so it can miss a short command: repeat `mash inbox` until `renew` finishes, and give `renew` a longer `--wait`. Until it is seen, the old credential keeps working.

If the endpoint is not seen in time, this run revokes nothing, reads the directory and the revocations again, and exits 1; with `--json` it prints the facts with the reason in `error` and the next command, if there is one, in `hint`. Usually the old credential keeps working, and the command says so, with `hint: mashctl endpoint renew ADDRESS`. It says otherwise when some server already cancels the old credential (an earlier run reached only some of them), when the key changed or was revoked meanwhile, or when it cannot tell because the read failed. Running the same command again finishes it: when the newest entry of the key's record is a `renew` entry that names its signer, no revocation covers it yet, and its mail is still in the inbox, the command does not sign again. It waits for proof of the credential already sent, signed by the key the entry names (also if the signing key has changed since), and then revokes. `--again` signs a new credential in that case instead. With a finished renewal, or with an entry from a reissue or create, a run signs a new credential. If the revocation fails on some server after proof, the command says the new credential is in use and the old one is not cancelled, and running it again revokes. If the revocation was pushed and cannot then be read back from every server, the command says it is not proven, exits 1, and with `--json` prints the facts with `revoked_at` null, `error` and `hint`. If a server already revokes the key at or after the new credential, that server refuses it: the command says so, with the hint `mashctl endpoint reissue ADDRESS`.

When a server's record revokes the key at a later time than the one `renew` asks for, `renew` pushes nothing, and running it again does not help: it hints a reissue.

On success it prints `Renewed alice.dev.design; the old credential no longer works`. `--detail` adds the key, the issue time, the cancel time and `servers acknowledged`. `--dry-run` prints `Would renew the credential of alice.dev.design` (or `Would finish renewing ...` when one is waiting) and changes nothing. With `--json` it prints `address`, `key`, `iat`, `signed`, `delivered`, `proved`, `revoked_at` (null when this run did not finish the cancellation) and `dry_run`, and `error` and `hint` when the endpoint was not seen in time or the cancellation could not be read back; with `--detail` it adds `servers_acknowledged`. Any other failure prints `error` alone, with `hint` when there is a next step, as every command does.

Renew changes the account too, so do not run it while another administrator changes the same account from another machine, even for a different endpoint. A deleted endpoint, or the credential this command replaced, could then connect again although both commands reported success. [One administrator at a time](operations.md#one-administrator-at-a-time) says what can be checked and how to repair it.

## mashctl endpoint delete

```sh
mashctl endpoint delete ADDRESS [--yes] [--dry-run] [--json]
```

Deletes an endpoint, its inbox and its credentials. The address can never be used again. Without `--yes` it prints `This deletes <address> and the <N> messages in its inbox.`, then `Mail that arrives before it is gone is lost too. It cannot be undone.`, and asks you to type the address; any other text deletes nothing and exits 1. That needs a terminal: with no terminal and no `--yes` it prints `error: mashctl endpoint delete needs a terminal to type the address` and exits 1; `--yes` skips the question for a script. The question comes after the endpoint is found and its messages counted, and before anything changes. In order, it:

1. revokes the endpoint's user key in the account JWT, on every server (see [Revocation](#revocation)); a revocation that some server did not confirm stops the command with nothing removed (`error: ADDRESS was not deleted: K of N servers did not confirm its key was cancelled`, with the same command as the hint);
2. removes the directory record and the inbox, so unread mail is lost;
3. burns the address: it is never assigned again, to any key;
4. sets the creds file aside, if one is in the config directories: it writes `<address>.creds.deleted` (`.deleted.1`, `.deleted.2` and so on if that name is taken; nothing is overwritten) holding the endpoint's JWT and no key, then removes the creds file. The marker is no longer counted as an installed endpoint.

On success it prints `Deleted endpoint <address>`, then, with `--detail`, `proved by applied record: SERVERS` and `proved by stored record: SERVERS` for the servers that took the key revocation, each line left out when no server is in it (`--json --detail` adds `proved_by_applied_record` and `proved_by_stored_record`, arrays of server names, left out when empty; `--json` alone does not); `--dry-run` prints `Would delete endpoint <address> and the N messages in its inbox`, asks nothing and changes nothing. `--json` prints `{"address", "deleted", "messages_deleted", "dry_run"}`, with `"dry_run": true` for `--dry-run` and `false` otherwise; a failure prints `{"error", "hint"}`. An address that does not exist is `error: <address> does not exist`, exit 1. A killed run finishes when you run the same command again. Exit codes: 0 deleted, 1 refused, partial or error, 2 usage error. After a partial delete (the key was cancelled, a later step failed) the message is `error: <address> is partly deleted: <cause>`, the cause in plain words, with `hint: mashctl endpoint delete <address>`; the credentials already no longer work, and running the same command again is safe and finishes it. The options `--force`, `--delete-creds` and `--no-revoke` no longer exist.

## mashctl endpoint list and show

```sh
mashctl endpoint list [PREFIX] [--wide] [--json]
mashctl endpoint show ADDRESS [--json]
```

`list` prints a table of the endpoints in the directory, sorted by address. PREFIX is an owner (`acme`) or an owner and group (`acme.demo`); only endpoints under it are listed. Every row prints its owner, group and ADDRESS, so a line stands on its own. STATE is `online` (a session holds the endpoint's lease), `offline`, or `suspended`. `--wide` shows ADDRESS in place of NAME and adds CREATED (UTC), WAITING (messages not yet delivered) and LABELS (`-` when there are none). With no endpoint it prints `No endpoints.` It exits 0, also when there are none.

```text
OWNER  GROUP  NAME   ADDRESS          STATE
acme   demo   alice  acme.demo.alice  online
acme   demo   bob    acme.demo.bob    offline
acme   ops    carol  acme.ops.carol   suspended
```

`show` prints one endpoint:

```text
address:    acme.demo.bob
state:      offline
created:    2026-11-19 09:40 UTC
waiting:    1 message
labels:     team=blue
public key: UDXU4RCSV3GJRXWQ4PNDKYEL7ZBSMSGGTJYNDQGHFM4QWHBRD3ZTQ4LX
```

`role`, `host`, `description`, `capability` and `note` lines appear when the record has them. The labels are padded to the longest label in the block plus one space, so with a `description` the values start one column further right. An endpoint whose inbox is gone prints `inbox:      missing` in place of the waiting line; `mashctl doctor` names it and the fix, `mashctl endpoint delete`. It exits 1 when the endpoint does not exist. Both change nothing.

`--json` prints, for `list`, `{"endpoints": [{"address", "owner", "group", "name", "online", "suspended"}]}`, and for `show`, `address`, `online`, `suspended`, `created` (RFC 3339), `waiting`, `inbox` (`"missing"`, present only when the endpoint has no inbox), `role`, `host`, `description` and `note` (each `null` when unset, never `""` and never left out), `capabilities` (a list, `[]` when none), `labels` and `public_key`.

## mashctl version

`mashctl version` prints `mashctl vVERSION (COMMIT)`, where COMMIT is the first seven characters of the commit the binary was built from (`unknown` when the build has none). `--json` prints `{"version": "VERSION", "commit": "COMMIT", "plugin": null}` (the same three keys as `mash version --json`; `mashctl` has no plugin) with the whole commit, all 40 characters (`unknown` when the build has none).

## mash key create and mash join

These two run on the endpoint's machine and need no server and no admin credentials.

```sh
mash key create [--out FILE]
mash join FILE [--key SEED] [--replace] [--dry-run]
```

`mash key create` makes a user key pair. The seed goes to `FILE` (mode 0600; default `mash.seed` in the current folder), and the public key beside it, with `.pub` added to the whole seed path: `bob.seed` and `bob.seed.pub`. It makes a missing parent directory (mode 0700), refuses to overwrite either file (`error: bob.seed already exists; nothing was written`, exit 1), and prints `Created bob.seed and bob.seed.pub` The key itself is never printed. `--json` prints `{"seed": "bob.seed", "public_key": "bob.seed.pub"}`, the two paths.

`mash join` installs the endpoint from a join file, the one text file `mashctl endpoint create --out` writes. It copies the servers and the certificate authority's certificate into the configuration folder (`config.json` `servers`, and `ca.pem` named by `ca`) and writes `<address>.creds` there (mode 0600). A join file made for a public key you supplied holds no seed: give your seed file with `--key`. One configuration folder serves one mesh, so a join file for other servers is refused (`--config-dir` names another folder). A join file for another certificate authority (compared with the file `config.json`'s `ca` names, or `ca.pem`), or none where the folder has one, or one where the folder has none and already holds an endpoint, is refused too, with or without `--replace`; the first join into an empty folder sets it. An endpoint already installed is refused unless `--replace` is given, which replaces its creds and writes only the `config.json` or `ca.pem` an earlier, interrupted join left out. Before `join` rewrites an existing `config.json`, or replaces existing creds, it saves the old file beside it as `<name>.bak.<UTC time>` (mode 0600) and says `backed up PATH to PATH.bak.TIME` on stderr. With the creds already installed, `--replace` leaves them as they are and saves no copy of them; it still writes what an interrupted join left out (`config.json`, `ca.pem`), and backs up a `config.json` it rewrites. A join that fails leaves the files as they were and no backup. `--replace` holds the creds lock that a renewal takes (`<creds file>.lock`, and the target's for a link); when another writer holds it for 10 seconds, it says so and changes nothing. Creds that cannot be read are refused and nothing is changed: the hint moves the file aside with `mv -n` and runs the join again. A `config.json` or `ca.pem` that is a link to a missing file stops the join too. `--replace` never replaces a private key that is not in a creds or join file: where the creds file holds one, it says `PATH already exists` and changes nothing. A file with a creds file's user JWT block counts as a creds file, also when the JWT no longer decodes, and so does a file that the creds readers accept, with its markers indented or labelled otherwise. If a join was interrupted after the creds were installed and the creds are the join file's, running the same join again finishes it and says so. `--dry-run` says what it would do and writes nothing; a hint it prints that names `mash join` carries `--dry-run` too. It prints `Joined as alice.dev.design`; with `--detail` the lines `servers:` and `creds:` follow; `--json` prints `{"endpoint", "dry_run"}`, with `dry_run` `false` in a real run, and `--detail --json` adds `servers` and `creds` (the creds file's absolute path). The join file's format is described in [the specification](../spec/mash.json) under `join`: JSON with `mash_join` (1), `address`, `servers`, `ca` (PEM text or null), and `creds` (the whole creds file) or `user_jwt`.

## Errors of create and reissue

A creds or join file already at the output path (`--out`, or the creds file in the config folder) is not an error when there is no `PATH.pending`: it is renamed to `PATH.bak.<UTC time>` (`20060102T150405Z`, beside it; a number is added if that name is taken; a file is set to mode 0600, a link is moved as a link), the new file is written, and stderr prints `backed up PATH to PATH.bak.TIME`. That line comes only when the command succeeds; a command that fails after the rename names the backup in its error instead (with `--json`, nothing is on stderr then). So is any other file that holds no private key. Three things there are refused (`PATH already exists`) before anything is written: anything that is not a file or a link to one (a directory, a link to nothing), a file that cannot be read, and a private-key file (one that holds an nkey seed or a PEM private key, and is not a creds or join file; a file with a creds file's user JWT block, or one the creds readers accept, counts as a creds file). A file that appears at a free path while the command runs is not replaced: `reissue` refuses it before anything changes when it is there by the time it takes its lock, and else the error says it `appeared while the command ran` (and names the backup, if one was made). Where `PATH.pending` exists, a file at `PATH` that the run it belongs to did not write is refused as `PATH already exists`, with a hint that moves the file to `PATH.old` (or, when it holds this address's credentials from a later reissue, a plain `reissue`). The rerun of a stopped restore is the exception: it backs up the older join file that was there when the run started, if that file holds a user JWT of the same key and address, and writes the new one ([ADR 0307](decisions/0307-a-restore-marker-names-the-join-file-it-found.md)). A join file that holds creds, as a run without `--public-key` writes it, is refused. A run that is stopped between the rename and the write leaves the backup and `PATH.pending`, and the same command completes it. `reissue` without `--out` replaces only the endpoint's own current creds file, in place, and refuses any other.

Every failure is `error: WHAT` on standard error and at most one `hint: COMMAND`. A wrong command line exits 2 with the hint `mashctl endpoint create --help` (or `reissue`). Any other failure exits 1. A command that did part of its work exits 1, says what is left, and is safe to run again: the hint is the command to run.

| Error | Exit | Meaning |
| --- | --- | --- |
| `unknown flag --x` | 2 | A flag that does not exist (the hint is `mashctl endpoint create --help`). `--make-key`, `--jwt-out`, `--creds-out`, `--label`, `--owner`, `--group`, `--name` and the other metadata options are gone. |
| `not an endpoint address` | 2 | The address is not `owner.group.name`. |
| `--public-key needs --out, the join file to write` | 2 | A public key is signed for a machine that makes its own seed. |
| `ADDRESS already exists` | 1 | create: the endpoint exists. Use `endpoint reissue`. |
| `ADDRESS was deleted and its address cannot be used again` | 1 | create or reissue: the address was deleted. |
| `no endpoint ADDRESS` | 1 | reissue: no such endpoint. |
| `PATH already exists` | 1 | The output path holds a directory, a private-key file or another thing that is never replaced, or `PATH.pending` exists and the file at `PATH` is not of the run it belongs to; nothing is written. |
| `no owner is set: use --endpoint OWNER.GROUP.NAME, MASH_ENDPOINT, or "owner" in config.json` | 1 | A server is configured and no owner is: give `--endpoint`, set `MASH_ENDPOINT`, or add `"owner"` to config.json. Nothing was written. |
| `no server is configured: set MASH_SERVER, or "servers" in config.json` | 1 | A config.json exists and names no server. Nothing was written. |
| `mash is not set up here` | 1 | There is no server and no config.json: `mashctl init --help` says how to set it up. Nothing was written. |
| `cannot read the CA file` | 1 | The configured CA file cannot be read. |
| `FILE must hold only certificates` | 1 | The configured CA file holds a private key, another block or text that is not PEM. Nothing is written. |
| `the folder DIR is not usable` | 1 | The `--out` folder can be written by other users. Nothing is written. |
| `no config folder to write the credentials file in` | 1 | Set `MASH_CONFIG_DIR`, or use `--out`. |
| `no account signing key` | 1 | Run `mashctl init --config FILE` first. |
| `the public key ... was already issued to another address`, `... was revoked` | 1 | A key is used at one address, once: make a new key with `mash key create`. A supplied key is checked before it is signed. |
| `ADDRESS has no inbox` | 1 | renew: the endpoint cannot be sent a credential. Nothing was signed. Run `mashctl doctor`. |
| `the account has a revocation for ... the key has no issue record` | 1 | With no issue record, `mashctl endpoint reissue ADDRESS` gives a new key. For a staged key, move the `.pending` file aside first when the message says so. |
| `the account has a revocation for ... its issue record is damaged or incomplete` | 1 | No mashctl command replaces the key, and `endpoint reissue` and `endpoint delete` refuse it too. Revoke it by hand in the account JWT (see [Revocation](#revocation)) and create an endpoint with another address. |
| `the issue record of ... has no room for another entry` | 1 | The key is good, but one more entry would leave its history not provably complete, and then `endpoint reissue` and `endpoint delete` would refuse the key. It happens to a key that was used for many runs or renewals, in a bucket with no history marker ([Complete history](operations.md#the-issue-record-and-the-check-of-it)). Nothing was changed. When the hint is `mashctl init --help`, run `mashctl init --config FILE` with your setup file, which gives the bucket room, then run the same command again; keep the `.pending` file. With another hint, or none, `mashctl init` does not help: the key needs replacing with a new one. |
| `the public key ... may have been used or revoked before` | 1 | Entries that nobody signed fill the key's issue record, so `mashctl` cannot check the key: make a new key with `mash key create`. |
| `the public key is already this endpoint's key` | 1 | reissue: nothing would be rotated. |
| `this machine's clock is behind the revocation of the key ...` | 1 | The server would refuse a credential signed now, so none is written. Correct this machine's clock, then run the same command again. |
| `the staged key ... was revoked` | 1 | The key staged in the `.pending` file was revoked. The file is kept. The hint moves it aside and runs the same command again, or `mashctl endpoint reissue` when the endpoint exists. For a deleted address the message also says that the address was deleted and cannot be used again, and the hint only moves the file. |
| `another run is writing PATH; run this again later` | 1 | create and reissue: another run holds the lock of the output file or of the creds file. Nothing was changed. A `.lock` directory made by an earlier mash is reported with its name; if no run is going, remove it once by hand. |
| `another run's staged file: it was kept and nothing was changed` | 1 | create or reissue: `PATH.pending` is not the file of this run. The hint finishes a staged key with `reissue` without `--public-key` (first moving a file at `PATH` aside), or, for an address with no endpoint, moves the staged key aside and creates it. It moves a marker to `PATH.pending.old` and runs the same command again (a `create` of an endpoint that exists with another key: `reissue`; a deleted address: the move alone). |
| `a stopped reissue's file, that reissue finishes it; nothing was changed` | 1 | create or reissue: `PATH.pending` is the marker of another `reissue` whose key the directory already names. The hint is that reissue: put its public key file where it says `PATH`. |
| `endpoint ADDRESS was created and PATH was written, but PATH.pending could not be removed` (or `was reissued`) | 1 | The new credentials are in `PATH`. The hint moves the file left behind aside; until then the next `reissue` finishes with its key instead of making a new one. |
| `endpoint ADDRESS was created, but PATH, read back, does not hold its key, so PATH.pending was kept` (or `was reissued`) | 1 | The file at `PATH` changed or cannot be read after it was written. A run with no `.pending` file says the same without the part about it. For a key made here the file has to hold its seed. Run the command the hint says: the same one; `mashctl endpoint reissue` after a `create` that made its own key and found its `.pending` file gone; or `mashctl endpoint create` with the same address, `--out` and `--public-key` after a `reissue --public-key` that found its `.pending` file gone. |
| `the creds file ... is not this endpoint's current creds`, `... exists but ...` | 1 | reissue: the creds file here is not this endpoint's. Move it aside, as the hint says. |
| `another run changed ... or its .pending file` | 1 | create: the output or its `.pending` file changed while the run was using them, by something that takes no lock. Nothing was changed. Run the command again. |
| `another reissue changed ADDRESS's key while this one ran` | 1 | The file this run wrote was removed, and so was the `.pending` file of its key. Run the command again. |
| `... issued in the future` | 1 | reissue: the old key's JWT was issued after now. Fix the clock. Nothing was changed. |
| `only N of M servers answered` | 1 | Fewer servers answered than the count says. Nothing was revoked. |
| `... cannot tell whether the public key ... is revoked` | 1 | A server did not answer, or the endpoint's record or issue record could not be read. Nothing was changed. |
| server unreachable, directory not writable | 1 | Nothing was changed. |

`endpoint show` exits 1 when there is no such endpoint. `endpoint delete` refuses with a plain message and exit 1 when the address does not exist, too few servers answered the account lookup, the user key's issue time is in the future (fix the clock), the revocation could not be confirmed, or the record belongs to another user key. Nothing is changed in any of these cases.

## Removed commands

The commands and options 0.5.6 removed, and what replaces each, are in the table in the [0.5.6 changelog](../CHANGELOG.md#what-changed-old-to-new) and in the [generated reference](reference/mashctl.md).

Endpoints and mail made by 0.5.0 are not read by 0.5.6 and are not converted: if you are still on 0.5.0, start a fresh deployment (see [If you used 0.5.0](../CHANGELOG.md#upgrading)).

## Revocation

`endpoint delete` and `endpoint reissue` revoke the endpoint's NATS user in the same command (`mashctl endpoint suspend` does not). The revocation is an entry in the account JWT, by user public key and time: NATS refuses a user JWT for that key issued at or before the revocation time, and a connected user is closed when the server takes the account update, so credentials stop working everywhere the update reached. mashctl signs the update with the operator key, pushes it through the system account to every known server, requires every one to acknowledge it, and reads it back; if that cannot be shown it exits non-zero with `not confirmed` and running the command again is safe. The update is written from the newest account record the servers hold. It also carries every revocation that any other record a server applies or stores has for the account, each at its latest time, and no revocation is lowered or removed. From a stored record that a key mashctl does not accept has signed, only the revocations are taken. So a revocation someone removed comes back while a server still holds the record that has it. When some server holds an older record, the command warns about it.

These reads can take many seconds. So `endpoint delete`, `endpoint reissue` and `endpoint renew` check once more, right before they push, that they still hold the endpoint's name lock, which keeps two administrators from changing one endpoint at the same time. If the lock was lost, the command cancels nothing more, says so and exits 1; running the same command again finishes the work. A `delete` that stopped there stays pending until you run it again.

`endpoint delete ADDRESS` revokes the user of ADDRESS's directory record; before that, when reissues of ADDRESS replaced earlier keys, it reads the revocations on every server and revokes those keys again where one is missing, as after two administrators changed the account at the same moment. Run again for a deleted endpoint, it does this for all of the endpoint's recorded keys; in both cases `--json` then has `cancelled_again`, the number of keys. `endpoint reissue ADDRESS` does the same for the keys that earlier reissues of ADDRESS replaced, never for the current or the new one, also when it finishes a reissue that was stopped. A key that the issue record now gives to another address is left alone. Looking for those keys takes at most a third of the command's time; if the issue record cannot be read in that time, `endpoint reissue` goes on and prints a warning. `endpoint delete` still deletes the endpoint, but ends with exit code 1 and names the command to run again with a longer `MASH_ADMIN_TIMEOUT`: until that has looked at every key, an old credential may still work. If that run says `no endpoint ADDRESS`, no key was left to cancel. An entry of the issue record that cannot be read does not stop either command: it goes on with the others and prints `warning: not every earlier key of ADDRESS could be checked: CAUSE`. When the directory record itself is damaged, `endpoint delete` takes the key from the issue record, the endpoint's creds file or a connected session, cancels every key they name, and only then removes anything; if none of them names a key it refuses and changes nothing (see [signed records](operations.md#signed-records)). When the issue record cannot be listed at all, `endpoint delete` stops and changes nothing, but `endpoint reissue` goes on, so that a key can always be replaced: it prints `warning: earlier keys of ADDRESS were not checked: CAUSE` and cancels none of them. Run it again to check them. There is no option to skip the revocation. The system account credentials come from `system_creds` in `config.json`, and the number of servers a revocation must be confirmed on is the number listed under `servers`.

Before a revocation is written, `endpoint delete` and `endpoint reissue` read the issue record of each key and refuse, changing nothing, when any retained revision of it has an issue time after the revocation time: NATS honours a revocation only for credentials issued at or before it, so a credential dated in the future would stay valid. Every revision counts, not only the latest, because a credential reissued under the same key writes a new revision and, after a clock rollback, the newer revision can carry an earlier time than an older credential that is still held. The record keeps 64 revisions of a key; a key at that cap may have lost its oldest ones, so it is refused too (`the key has been re-recorded 64 times or more; its oldest issue times are no longer kept; cannot show that no earlier credential is dated in the future`) unless a retained revision carries `max_issued_at` (then the newest one holds the key's newest issue time and the check goes on with it) or is already future-dated, which gets the usual refusal. A key that the account cancels already, up to the newest time on record, is not refused: the last entry can be an earlier run's own. To proceed, fix the clock, or run again later once the clock is known to be right. Only entries signed by the account's key count. When entries that the administrator did not sign may have pushed signed ones out of a key's 64, no issue time can be ruled out: `endpoint delete` and `endpoint reissue` then cancel the key for every issue time. `endpoint renew` keeps the key, so it only warns. The account JWT shows 2126-01-01 for it, the issue record keeps the real time of the revocation. A key with no such record warns and the revocation goes on; a record that cannot be read, or has a revision whose `issued_at` is missing or malformed, refuses.

`endpoint delete` makes the same check, before the revocation and with the same clock reading, and refuses the same way with nothing changed. The check also refuses a key whose recorded history cannot be shown to be complete: the issue-record stream carries a `mash_issued_history` marker (`full` for a bucket made at 64 revisions, `raised:N:S` when `mashctl init --config` raised one from N), and a key of a bucket with no marker that has 8 or more revisions, or of a raised bucket that had N or more up to the raise, may have lost a future-dated one. The refusal says its issued history cannot be shown to be complete; revoke that key by hand in the account JWT, only after checking where it was issued ([ADR 0115](decisions/0115-a-revocation-needs-the-issue-record-to-show-a-keys-whole-history-and-the-bucket-says-so-in-its-stream-metadata.md)). A cancel is recorded in the key's record even when it has no room, so a key with no room that `reissue` or `delete` cancels can end up with a history that is not complete. Should a server later lose that cancel, both refuse the key in this way.

Because revocation is by key and time, a user JWT issued in the same second as the revocation is revoked too, and one issued later for the same key works. `endpoint renew` uses this to keep the key, so an entry in the list does not always mean that the key is revoked.

To revoke a key by hand, use the tool that manages the account (for example `nsc`): add a revocation for the user key (`public_key` in `mashctl endpoint show ADDRESS --json`), dated now, to the account JWT, and push it to every server. It stops every credential issued to the key up to that time. If a clock may have been wrong when one was issued, look at the issue time in each credential of the key and date the revocation at the latest one or later: a credential dated after the revocation still works. The endpoint then needs another address.

## Exit codes and arguments

mashctl exits with 0, 1 or 2 only: 0 it worked, 1 it failed (one line on standard error says why), 2 the command line was wrong, and nothing was attempted. Every verb exits 0 on success, 2 for a usage error (a wrong or missing argument, an unknown flag, a stray argument, an argument that fails validation) and 1 for any failure; `doctor` exits 1 for a problem, and for a warning too with `--strict` (see [doctor.md](doctor.md#exit-codes)). An argument that fails validation is named in the message but never printed back, so a secret pasted into the wrong place is not echoed. A stray word is shown only when it is short (at most 40 characters) and does not look like a seed, a JWT or a URL with a user; otherwise the message says `unknown argument` and no more. `mashctl endpoint permissions ADDRESS` prints the permission set of the endpoint's NATS user as JSON, and nothing else, on stdout; it reads no server. The keys are `pub` and `sub`, each with `allow` and `deny`; `deny` is always printed, as `[]` when it is empty. Errors are `error: WHAT` on standard error, then an optional `hint: COMMAND`; with `--json` the commands of this form print `{"error": ..., "hint": ...}` on standard output instead.

## Before you push with nsc

If you also edit the account with `nsc`, these steps keep it from undoing mashctl.

- Run `nsc pull -A` before any `nsc push`, so a push from a stale local copy does not overwrite a revocation mashctl made. `mashctl doctor` shows keys connected to a server that mash did not issue.
- `nsc push` rejects an account server URL that starts with `tls://`; give nsc a `nats://` URL. For a server with a private CA, nsc needs `SSL_CERT_FILE` set to the CA's PEM file (mashctl takes `ca` instead).
- `nsc revocations add-user` followed by an `nsc push` revokes a user; `mashctl endpoint delete` revokes the user of an endpoint itself.
- To cut off old creds and keep the endpoint, run `mashctl endpoint reissue ADDRESS` (or `--out PATH --public-key FILE`): it revokes the old key and names a new one. `mashctl endpoint delete ADDRESS` revokes the user and removes the endpoint for good.
- A suspended endpoint's stored mail stays readable.
