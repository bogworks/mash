**More hints of `mashctl endpoint create` and `reissue` can be followed to the end.** The hint for a refused marked key
names `mash key create`, `create` no longer names itself for an endpoint that has another key or was deleted, a
reissue beside a stopped one names that reissue, and every successful run reads its output back. For a deleted address
the hint moves the `.pending` file aside, and the message of a revoked staged key says that the address was deleted. A `reissue` also says
that an endpoint
deleted while it waited does not exist, not that a server failed. The note about a kept `.pending` file has no stray `;`
in `--json`, and a long path with spaces stays on one line.
([#3191](https://github.com/bogworks/mash/issues/3191))
