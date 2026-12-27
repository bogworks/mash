**A shortened answer to a live prompt is no longer taken for a whole one.** When the connection breaks and is made
again while an answer is on its way, a part of the answer can be lost. `mash prompt` then prints what arrived, says on
standard error that part of it may be missing, and exits with code 1. If the part was lost on the answering side, the
`reply` tool returns an error too. An answer over the server's message size is now an error of the `reply` tool, and a
shorter one can follow; before, the asker got an empty answer
([issue 3212](https://github.com/bogworks/mash/issues/3212),
[issue 3167](https://github.com/bogworks/mash/issues/3167)).
