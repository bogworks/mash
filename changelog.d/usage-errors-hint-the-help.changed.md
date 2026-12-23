**A wrong command line now tells you where to look.** `mash` errors now end with a hint naming the help of the command
you were in, for example `hint: mash status --help`. A bad `--endpoint` or `MASH_ENDPOINT` is named by where you set it,
and neither tool prints
back a long word or one that looks like a password, token or key.
([#2504](https://github.com/bogworks/mash/issues/2504))
