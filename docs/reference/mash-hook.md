Generated from spec/*.json by go run ./scripts/refgen. Do not edit.

# mash hook

Print mail waiting for this session, in the form the agent host expects. Run
by the host after each tool call and with each prompt.

Release: 0.6.7. Group: Integration.

Visible and documented for anyone wiring mash into an agent host other than
Claude Code.

## Usage

```text
mash hook [options]
```

The global options of `mash` also apply: see [mash](mash.md#global-options).

## Exit codes

| Code | Meaning |
| --- | --- |
| 0 | Always, so that a hook can never block a session. |

## Output

### Mail waiting

Stream: stdout. Exit code: 0.

```text
(the waiting messages, as context for the agent)
```

### Nothing waiting

Stream: stdout. Exit code: 0.

```text
(nothing)
```

### mash hook --help

Stream: stdout. Exit code: 0.

```text
Print mail waiting for this session, in the form the agent host expects. Run by
the host after each tool call and with each prompt.

Usage:
  mash hook

Options:
  --endpoint <address>  Which endpoint to act as, as owner.group.name. Always
                        needed: a session becomes an endpoint only because
                        someone chose that.
  --creds <path>        The creds file to sign in with. Default: <config
                        folder>/<address>.creds.
  --server <url>        The server address. May be given more than once.
  --ca <path>           The certificate authority's certificate, when the server
                        uses its own.
  --config-dir <path>   The configuration folder. Default: ~/.config/mash.
  -h, --help            Show help for the command.
```

## MCP tool

None. Integration. This is how an agent host runs mash; it is not something an
agent calls.

## Notes

Like mash serve, hook acts only for an endpoint that was named; with none
named it prints nothing. When mash is not installed. The plugin's launcher,
run at session start, prints one line on stdout, so the agent sees it and can
tell the person: 'mash is not installed: the mash plugin found no mash
program. Install it: curl -fsSL &lt;release base&gt;/install.sh | bash'.
&lt;release base&gt; is
https://github.com/bogworks/mash/releases/latest/download, written into the
launcher; a fork or a mirror edits that line in its own launcher. It is not
derived from the plugin's release setting, which names the versioned download
base and has no install.sh under it. In 0.5.5, nothing was said and the agent
simply had no mash tools. When this session could not take its endpoint
because the endpoint records are not signed, the prompt hook says so once per
session, in one line that names the command to run. It says nothing otherwise.

## What it replaces

In 0.5.5, hook worked the same way. It never connects to the server; it reads
what mash serve has stored on disk.
