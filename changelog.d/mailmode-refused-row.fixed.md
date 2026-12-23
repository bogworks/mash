**mash-mail no longer marks a message received before it has recorded why it was refused.** If a message was refused
between the moment mash-mail saw it arrive and the moment it went to show it (for example, its sender was deleted in
between), mash-mail used to skip it and mark it received without you seeing it. It now leaves the message unreceived
until mash has recorded why it was refused; the message then appears in the list as a refused row, the same row
`mash inbox` shows ([issue 2493](https://github.com/bogworks/mash/issues/2493)).
