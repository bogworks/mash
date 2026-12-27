**`mash prompt` no longer takes a prompt that failed for an answered one when the connection breaks at that moment.**
`mash serve` now ends such a prompt only once the server has the error. Before, the end could arrive without the
error, and `mash prompt` printed nothing and exited with 0.
([#3222](https://github.com/bogworks/mash/issues/3222))
