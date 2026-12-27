**`mash join` saves what it overwrites.** A `config.json` it rewrites, and
the creds that `--replace` replaces, are first saved beside the file as
`<name>.bak.<time>` (mode 0600, the time in UTC), and stderr says
`backed up PATH to PATH.bak.TIME`. With the creds already installed,
`--replace` leaves them as they are, writes only what an interrupted join left
out, and takes the lock a renewal takes. Creds that cannot be read, and a
`config.json` or `ca.pem` that links to a missing file, stop the join before
anything is changed. It never replaces a private key that is not in a creds or
join file: it says the file already exists. A file with a creds file's user
JWT block, also when the JWT no longer decodes, or one that the creds readers
accept, counts as a creds file, for `mash join` and `mashctl endpoint` alike.
A join that fails leaves the files as they were and no backup, and the creds
path holds a file throughout. A hint of a `--dry-run` that names the join is
itself a `--dry-run`.
