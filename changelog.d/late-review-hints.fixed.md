**A few more failures of `mashctl endpoint create` and `reissue` now keep what you need and name a command that works.**
A run that made its own key keeps the `.pending` file until the output holds the key's seed. A `reissue --public-key`
that cannot read its output back and finds its `.pending` file gone names `endpoint create`, and no hint asks for a new
key for a deleted address.
([#3191](https://github.com/bogworks/mash/issues/3191))
