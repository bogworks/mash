`mashctl endpoint reissue` says what to do next, on a line after `Reissued credentials for ...`. Without `--out` it
says that any session using the endpoint must restart. With `--out` nothing is installed on this machine, so it says to
run `mash join FILE --replace` on the machine that uses the endpoint (with `--key <your seed file>` when `--public-key`
was used, since the join file holds no seed) and restart its sessions. When `--public-key`
names the key the endpoint already has, nothing was cancelled and the line is not printed; the same when the
run finishes a stopped `endpoint create`.
