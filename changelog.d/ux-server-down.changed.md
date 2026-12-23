**A server that does not answer reads the same in every `mashctl` command.** The error names the server and says to
run `mashctl doctor`. A creds file that cannot be read, or credentials the server refuses, are said the same way.
`mashctl doctor` no longer suggests `mashctl status` when the server does not answer.
