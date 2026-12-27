**`mashctl endpoint create` and `reissue` no longer call a `.pending` file gone when they cannot look at it.** If the
output does not hold its key and the `.pending` file beside it cannot be examined, for example for lack of permission,
the error says why, and the hint is the same command.
([#3191](https://github.com/bogworks/mash/issues/3191))
