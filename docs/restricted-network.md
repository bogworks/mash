# mash on a locked-down machine

What mash needs when the network, the file system or both are restricted: one outgoing connection, one private file, two folders and one program. It needs no root and no incoming connection.

| What | Allow |
|---|---|
| Network, out | the mail server's address and port, usually TCP 4222, and name lookup for its name |
| Network, in | nothing: mash opens no port |
| Read | the config folder: `~/.config/mash` |
| Write | the state folder: `~/.local/state/mash`; the config folder too, if credentials are to renew by themselves |
| Run | the `mash` program, put there beforehand or downloaded by the plugin |

mash writes nowhere else, `/tmp` included. The download in the last row is [below](#the-plugins-mash-program).

This page is about mash alone. Claude Code has network and file needs of its own; see its documentation.

## The connection

`mash` dials the server named in its configuration (`servers` in `config.json`, or `MASH_SERVER`). If several are listed, allow them all; mash dials no others. A session holds one connection open for as long as it runs. Commands such as `mash send`, and the status and doctor tools, open a short one each.

- **TLS** is always on. The certificate must name the host that mash dials. If a private authority signed it, `ca` in `config.json` or `MASH_CA` names that authority's certificate ([TLS](tls-and-clusters.md)).
- **A quiet session** keeps its connection busy by itself. One that only waited stayed connected for nearly three minutes through a proxy that closes any connection silent for 20 seconds.
- **After a break** mash reconnects by itself. Mail sent in the meantime waits on the server and arrives then.

### Proxies

| The proxy or firewall | Result |
|---|---|
| passes the bytes through unchanged | works |
| opens the TLS to inspect it, with its own certificate | fails: `the server's certificate is not trusted` |
| waits for the client to speak first, as many TLS filters do | fails with `tls://`: `the server did not answer`. A NATS server speaks first, in plain text, and TLS starts after that. Use `wss://` |
| is an HTTP proxy named in `HTTPS_PROXY` | not used: mash dials the server directly, with `tls://` and with `wss://` |

`wss://` is the same mail over a secure websocket, for example `wss://mail.example.com` on port 443. TLS comes first there, as on any web site. The server's operator has to turn the websocket port on.

## The files

| File or folder | Holds | Access |
|---|---|---|
| `~/.config/mash/config.json` | the server's address | read |
| `~/.config/mash/<address>.creds` | the endpoint's credential, with its private key | read; mode 0600 or 0400 |
| `~/.config/mash/ca.pem` | the private authority's certificate, if there is one | read |
| `~/.local/state/mash/` | mail on its way into the session, and `hook.log` | read and write |

`mash join <file>` writes the first three. You can run it where the folder is writable and mount the result read-only.

**The credential** must be readable by the user who runs mash, and by nobody else. mash refuses a file that its group or others can read, and that includes a mounted secret with mode 0640.

**Other places.** `MASH_CONFIG_DIR` and `MASH_STATE_DIR` move the two folders. You can also do without `config.json`: set `MASH_SERVER`, `MASH_ENDPOINT`, `MASH_CREDS` (the path of the credential file) and, for a private authority, `MASH_CA`.

**If the config folder is read-only,** mail works, but a renewed credential cannot be stored. The inbox shows `credential not taken yet`, and `mashctl endpoint renew` reports that the endpoint has not been seen using the new one. The old credential keeps working. Make the folder writable and start the session again, and mash takes the new one.

**Keep the state folder** from one session to the next if you can. Emptying it between sessions lost no mail in our test: what had not been shown yet arrived again about half a minute into the next session. Mail shown just before the folder was emptied can be shown a second time.

## The Claude Code plugin

### The plugin's mash program

The plugin runs its own version of `mash`. It looks for it in this order:

1. The file that `MASH_BIN` names. It is used as it is, and nothing is downloaded.
2. The copy it keeps: `$CLAUDE_PLUGIN_DATA/bin/mash-<version>`, or `~/.cache/mash-plugin/bin/mash-<version>` when that variable is not set.
3. A download from the project's GitHub release, checked against a checksum that comes with the plugin, and kept as in 2.
4. A `mash` on the `PATH`, with a warning in the log.

The download needs `github.com` and `release-assets.githubusercontent.com` on port 443, `curl` or `wget`, and a folder that can be written and that allows programs to run. (`curl` does use `HTTPS_PROXY`.)

**Without a way to GitHub,** the simplest is to install `mash` yourself ([Install](install.md)) and set `MASH_BIN` to its full path, in the environment Claude Code starts in. Use the version the plugin names in `scripts/mash.pins`, and replace the file when you update the plugin. To keep the plugin's own download, set `MASH_RELEASE_BASE` to a mirror that serves `<base>/v<version>/<file>`; the checksum is still checked.

Relying on the `PATH` alone works, but the plugin tries the download first at each start. Where a firewall drops the packets silently, that took 17 seconds.

### How mail reaches the session

- **At a prompt or a tool call:** the plugin's hooks show the mail. They need the state folder and that Claude Code runs hooks. With `disableAllHooks` they do not run; with `allowManagedHooksOnly` they run only if an administrator has force-enabled the plugin.
- **When the session is idle:** mash wakes it through a Claude Code channel. This is optional and needs a flag or an administrator's setting ([Install, section 3](install.md#3-optional-wake-an-idle-session)). It uses no further network connection of mash's.

If hooks run in a separate process space from the plugin's server, mash may not recognise them as the same session, and mail waits. Start Claude Code with a fresh `MASH_LAUNCH_TOKEN` each time ([Hook delivery](operations.md#hook-delivery)).

The wake in a real session was recorded on ordinary machines, not on a restricted one. On Claude Code 2.1.312 an urgent message woke an idle session after 1.8 seconds ([receipt](evidence/2026-10-28-hook-delivery-live-v0.2.2/RECEIPT.md)). In a later run an ordinary message did so after 47 seconds, and one marked `fyi` did not wake it ([receipt](evidence/2026-10-29-default-kind-live-v0.2.6/RECEIPT.md)).

## Check it

In a shell with the same restrictions and the same variables as the session:

```sh
mash status
mash doctor
mash send acme.demo.alice "a note to myself"   # your own address
```

`mash status` should say `ready, offline` (offline, because no session is running), and `mash doctor` should end with `No problems.` Skipped rows are normal outside a session.

Then start the session and ask it to run mash's status tool with detail. It should say `ready, online`, `hooks: ran` and `storage: ok`. The note arrives with your first prompt. `hooks` says `not_run` until the first prompt or tool call has gone through.

### What each failure looks like

| What you see | What is wrong |
|---|---|
| `the server did not answer`, at once | the name does not resolve, or the connection is refused or has no route. For a name that does not resolve, `mash send` says so |
| `the server did not answer`, after 10 to 20 seconds | a firewall drops the packets, or a proxy accepts the connection and waits |
| `the server's certificate is not trusted` | a proxy opens the TLS, or the private authority is not configured (`ca`) |
| `the server's certificate does not cover "..."` | you dial a name or address that the certificate does not contain |
| `the server refused its credentials` | the network is fine; the credential was cancelled or replaced. Ask for a new join file |
| `the creds file can be read by other users` | `chmod 600` the file |
| `the creds file cannot be read`, or `is missing` | wrong owner, wrong place, or not mounted |
| `mail is held: its folder cannot be written`, `storage: failing` | the state folder is read-only. Mail stays in the inbox, where the inbox and read tools show it |
| `mash: spool: ... read-only file system` in the session | the same, told when the session starts |
| `credential not taken yet` in the inbox | the config folder is read-only |
| no mail tools in the session; `mash is not installed` in `hook.log` | the plugin found no program and could not download one |
| `downloaded binary failed to run` | the folder for the plugin's program does not allow programs to run (`noexec`) |
| `cannot create .../mash-plugin/bin` | that folder cannot be written |

`hook.log` is in the state folder. More: [Troubleshooting](troubleshooting.md).

## How this was tested

On 28 December 2026, on Linux, with mash built from commit d3f0229e and the plugin's launcher for 0.6.6. mash ran as an ordinary user in a container with a read-only file system, on a network from which only the mail server could be reached. The proxies were small test programs, one for each row of the table. A test program took Claude Code's place: it started the plugin's server and ran its hooks. Claude Code itself was not run there, and neither was a Mac.
