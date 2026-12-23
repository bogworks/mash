**A password in a server address is no longer printed.** This covers a password with a comma, `://` or `/` in it,
and the line `mashctl endpoint create` prints for your own session, which now leaves out the user and password
([#2598](https://github.com/bogworks/mash/issues/2598), [#2606](https://github.com/bogworks/mash/issues/2606)).
mash signs in with its credentials file, so leave users and passwords out of the address.
