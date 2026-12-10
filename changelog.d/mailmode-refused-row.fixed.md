**mash-mail no longer hides a message it could not show.** If a message was refused between the moment mash-mail
saw it arrive and the moment it went to show it (for example, its sender was deleted in between), mash-mail used to
skip it and mark it received without you seeing it. It now shows a refused row, the same row `mash inbox` shows, and
marks the message received only after that row is on screen
([issue 2493](https://github.com/bogworks/mash/issues/2493)).
