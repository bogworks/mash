---
status: accepted
date: 2026-12-04
decision-makers: mash lead, per the ruling on #1753
---

# mash status in a session adds a second default line saying how mail reaches it

Amends: ADR-0212

## Context and Problem Statement

[ADR 0212](0212-mash-status-detail-shows-the-session-traffic-for-the-last-hour.md) kept the default answer of `mash status`
to one line and put what is extra under `--detail`. A person inside a session still cannot tell, from that line, whether
mail will reach them: the answer lives in the hooks row of `--detail`, in words (`ran`, `suspected`) that mean something
only to someone who knows how the agent host's hooks deliver mail. Issue #1753 asks that a session say it in plain words.

## Decision Drivers

* A person never needs to know what a hook is to know whether mail reaches them.
* The first line stays what it was; nothing a program reads changes.
* Silence beats a wrong claim: say nothing when it is not known yet.
* `spec/rules.json`: `--detail` is the usual answer plus extra lines.

## Considered Options

* A. A second default line in a session, from the hook state.
* B. Leave it in the hooks row of `--detail`.
* C. Put it in `mash doctor` only.

## Decision Outcome

Chosen: A. Inside a ready session, and at a shell on the session's machine (which reads the session from what serve
recorded and from the spool), `mash status` and the MCP `status` tool add a second line:

* `mail: arrives with your next prompt or tool call`, once a hook of the main session itself has run. A hook of a subagent
  alone does not count: it proves hooks work somewhere in the session, not that the main session's next prompt gets mail.
* `mail: not delivered here; read it with the read tool`, when the hooks are suspected, degraded or refused.
* Nothing, while it is not known yet (no hook has run), at a shell with no session on this machine, and when the session is not ready.

`--detail` keeps the line, above its extra rows. `--json` is unchanged: the line is text only, and the hook state keeps its
words in `session.hooks`. The line is shorter than 80 columns.

What is not claimed: that an idle session wakes. Mash cannot see whether the agent host takes channel events, so the line
says when mail arrives (at the next prompt or tool call), never that the session is woken for it.

### Confirmation

`internal/cmdcore/cmds/health_test.go` (`TestStatusMailLine`: each hook state, a subagent-only hook says nothing, `--detail`
keeps the line, `--json` has none, no line in a session that is not ready),
`cmd/mash/status_hooks_test.go` (`TestStatusShellMailLineFollowsTheMainHook`: a shell shows the line once the main hook has run),
`internal/cmdcore/cmds/traffic_test.go` (the line with the traffic row) and `internal/endpoint/hookstate_test.go`
(`TestMainHookRanIgnoresSubagents`, `TestSessionOnDisk`).

### Consequences

* Good, because a person reads in plain words whether mail reaches them.
* Good, because a subagent's hook cannot make the line promise more than is known.
* Neutral, because `mash status` has two lines in a session where ADR 0212 kept one; at a shell with no session it keeps one.
* Bad, because a session whose hooks have not run says nothing, and a person may read silence as a problem; it ends at the
  first prompt or tool call.

## Pros and Cons of the Options

### B. Leave it in `--detail`

* Good, because the default stays one line.
* Bad, because the person who needs the answer does not know to ask for `--detail`, and its words are the hook's.

### C. `mash doctor` only

* Good, because doctor already checks delivery.
* Bad, because a person asks `mash status` first.

## More Information

* Issue #1753; ADR 0212, which this amends.
