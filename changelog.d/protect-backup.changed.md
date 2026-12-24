**An existing config.json, creds or join file is saved and replaced, not
refused.** This covers a `config.json` that `mashctl init` cannot read, and a
creds or join file at the output path of `mashctl endpoint create` and
`reissue`. The old file is saved beside it as `<name>.bak.<time>` (mode 0600,
the time in UTC), stderr says `backed up <path> to <path>.bak.<time>`, and the
new file is written. A backup is never overwritten. At the output path, a
directory (anything that is not a file or a link to one), a file that cannot be
read, and a seed file (one that holds an nkey seed and is not a creds or join
file) are still refused. `reissue` without `--out` still refuses a creds file
that is not the endpoint's current one
([ADR 0213](https://github.com/bogworks/mash/blob/main/docs/decisions/0213-protections-that-guard-only-the-person-are-warnings-and-private-keys-stay-protected.md)).
