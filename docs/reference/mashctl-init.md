Generated from spec/*.json by go run ./scripts/refgen. Do not edit.

# mashctl init

Set mash up on a NATS server you already have, from a file.

Release: 0.6.7. Group: Mesh.

## Usage

```text
mashctl init [options]
```

## Options

| Option | Argument | Description |
| --- | --- | --- |
| `--config` | `<path>` | The setup file. See Notes for its fields. |
| `--dry-run` |  | Print what would change, and change nothing. |

The global options of `mashctl` also apply: see
[mashctl](mashctl.md#global-options).

## Examples

```text
mashctl init --config ~/mash-nats/mash-setup.yaml
```

## Exit codes

| Code | Meaning |
| --- | --- |
| 0 | It worked. |
| 1 | It failed; one line on stderr says why. |
| 2 | The command line was wrong; nothing was attempted. |

## Output

### Set up

Stream: stdout. Exit code: 0.

```text
Initialized mash on tls://localhost:4222 for owner acme
```

### Already set up

Stream: stdout. Exit code: 0.

```text
Already initialized on tls://localhost:4222; nothing changed
```

### This folder was set up for a different server

Stream: stderr. Exit code: 1.

```text
error: ~/.config/mash was set up with a different operator key;
       nothing was changed
hint: mashctl init --config <file> --config-dir <a new folder>
```

### Cannot reach the server

Stream: stderr. Exit code: 1.

```text
error: the server at tls://localhost:4222 did not answer
hint: mashctl doctor
```

### The account's limits are below what one endpoint needs

Stream: stderr. Exit code: 0.

```text
(two warning lines before the result, for an account that allows 4 streams and 100 MiB of disk: "warning: the account allows 4 streams; one endpoint needs 5, one more each" and "warning: the account has 100MiB of disk; one endpoint needs 108MiB"; an account that allows 5 streams and 108 MiB gets neither)
```

### A strict operator and no signing_key

Stream: stderr. Exit code: 0.

```text
warning: no signing_key in mash-setup.yaml; this server may require one
```

### A strict operator with a signing_key

Stream: stderr. Exit code: 0.

```text
(no warning line; the result line is as in "A signing key is set")
```

### A signing key is set, with --json

Stream: stdout. Exit code: 0.

```text
{
  "servers": [
    "tls://localhost:4222"
  ],
  "owner": "acme",
  "changed": true,
  "dry_run": false,
  "would_change": null,
  "signing_key_pub": "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
}
```

### No signing key is set, with --json

Stream: stdout. Exit code: 0.

```text
{
  "servers": [
    "tls://localhost:4222"
  ],
  "owner": "acme",
  "changed": true,
  "dry_run": false,
  "would_change": null,
  "signing_key_pub": null
}
```

### With --dry-run, with --json

Stream: stdout. Exit code: 0.

```text
{
  "servers": [
    "tls://localhost:4222"
  ],
  "owner": "acme",
  "changed": false,
  "dry_run": true,
  "would_change": true,
  "signing_key_pub": null
}
```

## JSON

With `--json` the result is this shape. The values are an example.

```json
{
  "servers": [
    "tls://localhost:4222"
  ],
  "owner": "acme",
  "changed": true,
  "dry_run": false,
  "would_change": null,
  "signing_key_pub": null
}
```

## MCP tool

None. Administration. There are no MCP tools for mashctl.

## Notes

Safe to run again with the same settings. It never replaces what a folder
already holds: if the folder was set up with a different operator key, account
key, server, system creds, admin creds, signing key or owner, it refuses and
changes nothing, in one line of the same form naming which ('... was set up
with a different owner; nothing was changed'), and the way on is a new
configuration folder (--config-dir) or moving the old folder aside yourself.
The one exception is a config.json that cannot be read (it is not JSON, or a
setting has the wrong type): init saves it as config.json.bak.&lt;time&gt; in
the same folder, says so on standard error ('backed up PATH to PATH.bak.TIME')
and writes a new one. A file that is not JSON is replaced only when the setup
file or the key folder has a signing key, since it may be the only record of
one; a signing_key_pub that is not an account public key is refused. Someone
who removes a script-made server and sets one up again meets this every time;
it is a known issue for 0.5.6 with that workaround. THE SETUP FILE is YAML,
and holds paths, never secrets: 'servers' (a list of addresses), 'ca' (the
certificate authority's certificate, if the server uses its own), 'owner' (the
first owner), 'admin_creds' (the administrator's creds file), 'system_creds'
(the system account's creds file), 'operator_key' (the operator key that signs
the account: its identity key when the server was set up with the nats
command, or a signing key if your operator uses one), 'account_key' (the
account's identity key) and, optionally, 'signing_key' (one of the account's
signing seeds, a 0600 file: when set, endpoint users are signed with it, which
a strict operator needs; init refuses a key that is not listed in the account
JWT, is the identity key or is scoped; the default result does not show the
key: --detail adds a line, 'Signing key: ' and its public key (69 columns),
and --json has it as signing_key_pub; init also records its public key, never
the seed, in config.json as signing_key_pub, so that when both signing.nk and
signing.pub are later lost mashctl refuses to create endpoints and names
mashctl init instead of signing with the identity key). If the folder was set
up with a different signing key, init refuses the same way. The operator and
account keys are what cancelling a deleted endpoint's key needs. Know what
this means: with a server set up by the script, mashctl's folder holds the
operator's identity key, the strongest key there is, with which the operator
itself can be re-issued. It is protected only as your own files are. A hosted
NATS where you do not hold the operator key, such as Synadia Cloud, is not
supported by mashctl in 0.5.6; mash itself works against any conforming
server.

## What it replaces

In 0.5.5, this job was done by mashctl adopt, mashctl init and mashctl init
--local. mashctl does not install or start NATS; the NATS quick-start script
writes this file as its last step.
