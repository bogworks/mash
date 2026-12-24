Generated from spec/*.json by go run ./scripts/refgen. Do not edit.

# mashctl endpoint suspend

Refuse new mail to an endpoint. Its stored mail and its credentials are
untouched.

Release: 0.6.7. Group: Endpoints.

## Usage

```text
mashctl endpoint suspend <address> [options]
```

The global options of `mashctl` also apply: see
[mashctl](mashctl.md#global-options).

## Arguments

| Argument | Required | Description |
| --- | --- | --- |
| `address` | yes | The endpoint, as owner.group.name. |

## Examples

```text
mashctl endpoint suspend acme.demo.bob
```

## Exit codes

| Code | Meaning |
| --- | --- |
| 0 | It worked. |
| 1 | It failed; one line on stderr says why. |
| 2 | The command line was wrong; nothing was attempted. |

## Output

### Suspended

Stream: stdout. Exit code: 0.

```text
Suspended endpoint acme.demo.bob
```

### --json

Stream: stdout. Exit code: 0.

```text
{
  "address": "acme.demo.bob",
  "online": false,
  "suspended": true
}
```

### Mash is not set up here

Stream: stderr. Exit code: 1.

```text
error: mash is not set up here; nothing was changed
hint: mashctl init --help
```

## JSON

With `--json` the result is this shape. The values are an example.

```json
{
  "address": "acme.demo.bob",
  "online": false,
  "suspended": true
}
```

## MCP tool

None. Administration. There are no MCP tools for mashctl.

## What it replaces

In 0.5.5, this was a top-level command, mashctl suspend.
