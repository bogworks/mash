`mashctl endpoint reissue` says what to do next, on a line after `Reissued credentials for ...`. Without `--out` it
says that any session using the endpoint must restart. With `--out` nothing is installed on this machine, so it says to
run `mash join FILE --replace` on the machine that uses the endpoint and restart its sessions. When `--public-key`
names the key the endpoint already has, nothing was cancelled and the line is not printed.
