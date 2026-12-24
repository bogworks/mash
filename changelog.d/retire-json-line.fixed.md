**The error from `mashctl endpoint delete --json` has no line break inside it.** When a server rejects the delete after
an earlier key was cancelled, the parts of the message are now separated by `; `, like the rest of it.
([#2973](https://github.com/bogworks/mash/issues/2973))
