# mash documentation

Start with the [README](../README.md). What changed in each release: [CHANGELOG](../CHANGELOG.md).

## Get started

- [Quick start](guide/quickstart.md): two Claude Code sessions mailing each other
- [By hand](guide/by-hand.md): the same, typed yourself
- [Join from another machine](guide/join.md) and [use mash from a script](guide/scripts.md)
- [Working as a team](guide/team.md): how a pair of sessions should use mail
- Set up with an agent: the [setup skill](../skills/mash-setup/SKILL.md), and the day-to-day [mash skill](../plugin/skills/mash/SKILL.md) that comes with the plugin
- [Install](install.md): binaries, plugin, verify a download, configuration, launch

## Understand mash

- [The stack](guide/stack.md): an agent on plain SAP beside an agent on mash, layer by layer
- [mash and SAP](sap.md), and the short version, [mash versus SAP](guide/mash-vs-sap.md)
- [Glossary](reference/glossary.md)
- [How mash compares](comparison.md)
- [FAQ](faq.md)

## Use mash

- [Command reference](reference/README.md): `mash`, `mashctl`, the MCP tools and the rules (generated from `spec/`)
- [The Go package](go-package.md): give a Go program its own mailbox
- [On a locked-down machine](restricted-network.md): what mash needs of the network and the file system
- [Troubleshooting](troubleshooting.md)

## Run a mesh (operators)

- [Operating mash](operations.md): `mashctl init --config`, the setup file, endpoints, limits
- [Local NATS setup script](reference/setup.md)
- [mashctl guide](mashctl.md) and [mashctl doctor](doctor.md): explanations; the syntax is in the reference
- [TLS, clusters and a second mashctl machine](tls-and-clusters.md)
- [Name rule file](name-rule.md)
- [Synadia Cloud](synadia.md): not supported
- [Planned, not yet released](reference/planned-not-yet-released.md)

## Security

- [Security policy](../SECURITY.md)
- [Threat model](security/threat-model.md): a dated review, as of commit 7ebf0ab

## Contribute

- [Contributing](../CONTRIBUTING.md) and [change-log fragments](../changelog.d/README.md)
- [Architecture](architecture.md)
- [mash and the SAP Go SDK](sdk-mapping.md): which pieces move onto the SDK, which stay in mash, and why
- [Decisions (ADRs)](decisions/INDEX.md)
- [Releasing](release.md) and [the scale test](scale-test.md) that each release candidate must pass
- [Review gate](review/in-session-loop.md)

## Internal records (not user documentation)

These are working records of the project's own process. They are kept for the history and are not kept up to date.

- [Original v0.1 design](specs/2026-10-21-mash-design.md)
- [Who may mail whom, and the planned security policy](policy-enforcement.md)
- Evidence and live-run receipts: [evidence/](evidence/), [scripts/liveat/README.md](../scripts/liveat/README.md). The older work contracts and receipts are kept in a private repository.
- Release-note drafts: [release-notes/](release-notes/)
- [Demo recorded on 0.3.0](demo/README.md) (historical)
- Repository settings: [branch protection](branch-protection.md)
- Release-tool data: `release-cutover`, `allowed_signers`, `skipped-releases.txt`, `release-notes/*.requires`
