**Mail that nobody had seen could be marked as read.** When a machine was so busy that a session's mailbox stood still
for longer than 30 seconds, the server sent a waiting message a second time, and mash took the second copy for one it
had already shown. If the session then ended before it showed the message, the message was gone. mash now keeps such a
message until it is shown.
([#2853](https://github.com/bogworks/mash/issues/2853))
