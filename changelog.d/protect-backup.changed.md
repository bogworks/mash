**An existing creds or join file is saved and replaced, not refused.** A creds
or join file at the output path of `mashctl endpoint create` and `reissue` is
renamed to `<name>.bak.<time>` beside it (the time in UTC; a file is set to
mode 0600, a link is moved as a link) and the new file is written. When the
command succeeds, stderr says `backed up PATH to PATH.bak.TIME`; when it fails
after the rename, its error names the backup. A backup is never overwritten. At the output path, a directory (anything that is not a
file or a link to one), a file that cannot be read, and a private-key file (one
that holds an nkey seed or a PEM private key and is not a creds or join file)
are still refused, and a file that appears at a free path while the command
runs is not replaced. Where a file was there when the command looked, the one
there when it writes is backed up and replaced. `reissue` without `--out` still refuses a creds file that is not the
endpoint's current one. Where `PATH.pending` exists, an existing file at the
output path is refused as before (`PATH already exists`): only the run that the
pending file belongs to finishes with it. A `create --public-key` during which
`PATH.pending` appears leaves both files and says that the endpoint is recorded
but `PATH` was not written
([ADR 0213](https://github.com/bogworks/mash/blob/main/docs/decisions/0213-protections-that-guard-only-the-person-are-warnings-and-private-keys-stay-protected.md)).
