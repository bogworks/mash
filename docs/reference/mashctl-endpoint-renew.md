Generated from spec/*.json by go run ./scripts/refgen. Do not edit.

# mashctl endpoint renew

Give an endpoint a new credential for the key it has, and cancel the old one
once it is in use.

Release: 0.6.1. Group: Endpoints.

## Usage

```text
mashctl endpoint renew <address> [options]
```

## Options

| Option | Argument | Description |
| --- | --- | --- |
| `--wait` | `<time>` | How long to wait for the endpoint to use it. Default 60s. |
| `--again` |  | Sign a new credential even when one was sent and is not yet in use. |
| `--dry-run` |  | Print what would change, and change nothing. |

The global options of `mashctl` also apply: see
[mashctl](mashctl.md#global-options).

## Arguments

| Argument | Required | Description |
| --- | --- | --- |
| `address` | yes | The endpoint, as owner.group.name. |

## Examples

```text
mashctl endpoint renew acme.demo.bob
```

## Exit codes

| Code | Meaning |
| --- | --- |
| 0 | It worked. |
| 1 | It failed; one line on stderr says why. |
| 2 | The command line was wrong; nothing was attempted. |

## Output

### Renewed

Stream: stdout. Exit code: 0.

```text
Renewed acme.demo.bob; the old credential no longer works
```

### Not in use in time

Stream: stderr. Exit code: 1.

```text
error: acme.demo.bob has not been seen using the new credential in time: nothing
       was cancelled and the old credential still works;
       if the endpoint is offline it takes the new one when it next connects;
       if it cannot connect with the new one, mashctl endpoint reissue and a
       join file recover it
hint: mashctl endpoint renew acme.demo.bob
```

### No such endpoint

Stream: stderr. Exit code: 1.

```text
error: no endpoint acme.demo.dave
hint: mashctl endpoint list
```

### --json

Stream: stdout. Exit code: 0.

```text
{
  "address": "acme.demo.bob",
  "key": "UDXU4RCSJNZOIQHZNWXHXORDPRTGNJAHAHFRGZNEEJCPQTT2M7NLCNF4",
  "iat": 1790000000,
  "signed": true,
  "delivered": true,
  "proved": true,
  "revoked_at": "2026-12-02T10:00:00Z",
  "dry_run": false
}
```

### --json, not in use in time

Stream: stdout. Exit code: 1.

```text
{
  "address": "acme.demo.bob",
  "key": "UDXU4RCSJNZOIQHZNWXHXORDPRTGNJAHAHFRGZNEEJCPQTT2M7NLCNF4",
  "iat": 1790000000,
  "signed": true,
  "delivered": true,
  "proved": false,
  "revoked_at": null,
  "dry_run": false,
  "error": "acme.demo.bob has not been seen using the new credential in time: nothing was cancelled and the old credential still works; if the endpoint is offline it takes the new one when it next connects; if it cannot connect with the new one, mashctl endpoint reissue and a join file recover it",
  "hint": "mashctl endpoint renew acme.demo.bob"
}
```

## JSON

With `--json` the result is this shape. The values are an example.

```json
{
  "address": "acme.demo.bob",
  "key": "UDXU4RCSJNZOIQHZNWXHXORDPRTGNJAHAHFRGZNEEJCPQTT2M7NLCNF4",
  "iat": 1790000000,
  "signed": true,
  "delivered": true,
  "proved": true,
  "revoked_at": "2026-12-02T10:00:00Z",
  "dry_run": false
}
```

## MCP tool

None. Administration. There are no MCP tools for mashctl.

## What it replaces

A new command; nothing like it existed before.
