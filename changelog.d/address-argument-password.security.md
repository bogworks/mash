**A password typed as an address is no longer printed.** `mash send`, `mash who`, `mash prompt` and the send and who
tools refuse a value like `user:password@host:4222` without quoting it. They also no longer quote a refused value
longer than 40 characters or shaped like a key ([#2665](https://github.com/bogworks/mash/issues/2665)).
