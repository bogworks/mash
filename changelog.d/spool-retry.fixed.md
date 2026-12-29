A session that started while the server stopped answering for a few seconds now gets its mail by hook without a
restart. Under `MASH_SPOOL_FROM_START` (the Claude plugin sets it), mash tries the spool again every 5 seconds. After a
longer outage the session can say "Mail is off for this session."; restart it and the waiting mail comes back.
