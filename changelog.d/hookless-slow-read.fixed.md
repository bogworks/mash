**A single slow tool call no longer marks held mail as read.** If the answer to one `read` call took long to be
taken, about 12 seconds, mash could decide that the session had no working hooks, and mark that message as read
although no second call had been made.
