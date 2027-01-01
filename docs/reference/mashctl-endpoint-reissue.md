Generated from spec/*.json by go run ./scripts/refgen. Do not edit.

# mashctl endpoint reissue

Give an endpoint new credentials and cancel the old ones. Mail it sent that is
not read yet will be refused: let the receivers read it first.

Release: 0.7.0. Group: Endpoints.

## Usage

```text
mashctl endpoint reissue <address> [options]
```

## Options

| Option | Argument | Description |
| --- | --- | --- |
| `--out` | `<path>` | Write a join file for another machine. |
| `--public-key` | `<path>` | Sign this public key. Needs --out. |
| `--dry-run` |  | Print what would change, and change nothing. |

The global options of `mashctl` also apply: see
[mashctl](mashctl.md#global-options).

## Arguments

| Argument | Required | Description |
| --- | --- | --- |
| `address` | yes | The endpoint, as owner.group.name. |

## Examples

```text
mashctl endpoint reissue acme.demo.bob --out acme.demo.bob.join
```

## Exit codes

| Code | Meaning |
| --- | --- |
| 0 | It worked. |
| 1 | It failed; one line on stderr says why. |
| 2 | The command line was wrong; nothing was attempted. |

## Output

### Reissued

Stream: stdout. Exit code: 0.

```text
Reissued credentials for acme.demo.bob
The old credentials no longer work. Run mash join acme.demo.bob.join --replace
  on the machine that uses acme.demo.bob and restart its sessions.
Mail it sent that is not read yet will be refused: send that once more.
Join file: acme.demo.bob.join
```

### Reissued, installed here

Stream: stdout. Exit code: 0.

```text
Reissued credentials for acme.demo.bob
The old credentials no longer work. Restart any session using acme.demo.bob now.
Mail it sent that is not read yet will be refused: send that once more.
```

### With --detail

Stream: stdout. Exit code: 0.

```text
Reissued credentials for acme.demo.bob
The old credentials no longer work. Run mash join acme.demo.bob.join --replace
  on the machine that uses acme.demo.bob and restart its sessions.
Mail it sent that is not read yet will be refused: send that once more.
Join file:            acme.demo.bob.join
servers acknowledged: 2
```

### With proof lines

Stream: stdout. Exit code: 0.

```text
Reissued credentials for acme.demo.bob
The old credentials no longer work. Run mash join acme.demo.bob.join --replace
  on the machine that uses acme.demo.bob and restart its sessions.
Mail it sent that is not read yet will be refused: send that once more.
Join file:                acme.demo.bob.join
servers acknowledged:     2
proved by applied record: nats-1, nats-2
proved by stored record:  nats-3
```

### No such endpoint

Stream: stderr. Exit code: 1.

```text
error: no endpoint acme.demo.dave
hint: mashctl endpoint list
```

### The .pending file cannot be removed

Stream: stderr. Exit code: 1.

```text
error: endpoint acme.demo.bob was reissued and acme.demo.bob.join was written,
       but acme.demo.bob.join.pending could not be removed: directory not empty
hint: mv -n acme.demo.bob.join.pending acme.demo.bob.join.pending.old
```

### --out, and another run is writing the same path

Stream: stderr. Exit code: 1.

```text
error: another run is writing acme.demo.bob.join; run this again later
```

### --public-key, and the .pending file is not this rotation's marker

Stream: stderr. Exit code: 1.

```text
error: another run's staged file: it was kept and nothing was changed
  acme.demo.bob.join.pending
hint: mashctl endpoint reissue acme.demo.bob --out acme.demo.bob.join
```

### A file was at the output path: it is backed up

Stream: stderr. Exit code: 0.

```text
backed up acme.demo.bob.join to acme.demo.bob.join.bak.20261224T120000Z
```

### --json

Stream: stdout. Exit code: 0.

```text
{
  "address": "acme.demo.bob",
  "join_file": "acme.demo.bob.join",
  "dry_run": false
}
```

### A server still accepts an earlier key

Stream: stdout. Exit code: 0.

```text
Reissued credentials for acme.demo.bob
The old credentials no longer work. Run mash join acme.demo.bob.join --replace
  on the machine that uses acme.demo.bob and restart its sessions.
Mail it sent that is not read yet will be refused: send that once more.
Join file: acme.demo.bob.join
Cancelled an earlier key of acme.demo.bob again: a server still accepted it
```

### A server still accepts an earlier key, with --json

Stream: stdout. Exit code: 0.

```text
{
  "address": "acme.demo.bob",
  "join_file": "acme.demo.bob.join",
  "dry_run": false,
  "cancelled_again": 1
}
```

## JSON

With `--json` the result is this shape. The values are an example.

```json
{
  "address": "acme.demo.bob",
  "join_file": "acme.demo.bob.join",
  "dry_run": false
}
```

## MCP tool

None. Administration. There are no MCP tools for mashctl.

## What it replaces

In 0.5.5, reissue already existed. In 0.5.6 it takes the same options as
create.
