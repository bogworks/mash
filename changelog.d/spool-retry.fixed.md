A session that started while the server stopped answering no longer goes without mail by hook until it is restarted.
Under `MASH_SPOOL_FROM_START` (the Claude plugin sets it), mash tries the spool again every 5 seconds, and the mail
held meanwhile is shown by the hooks once it works.
