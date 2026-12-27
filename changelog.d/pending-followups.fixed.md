**The hints of `mashctl endpoint create` and `reissue` about a kept `.pending` file now lead to an end.** They no longer
say to remove a file or name a `create` that can only fail, `reissue` checks again that a `--public-key` key is not
revoked before it signs it, and a run whose output does not hold its key fails.
([#3191](https://github.com/bogworks/mash/issues/3191))
