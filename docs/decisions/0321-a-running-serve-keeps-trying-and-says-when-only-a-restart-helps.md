---
status: accepted
date: 2026-12-27
decision-makers: the mash maintainers
---

# A running serve keeps trying, and says when only a restart helps

## Context and Problem Statement

`mash serve` runs as long as the session does. The NATS client closes a connection for good once a server has refused
the same sign-in twice, so a short fault at the server left serve running and dead. And serve signs its mail with the
key it read at start: after a reissue it connects with the new key, says "Mail sent", and the recipient refuses the
message as not verified (#3240). What should serve do in each case?

## Decision Drivers

* A fault that passes is mended with nothing for a person to do.
* Mash never says that mail was sent when its recipient will refuse it.
* A small change: no new flag, setting or way of reconnecting.

## Considered Options

* A. Keep trying; where only a restart helps, say so and stay up.
* B. Exit when the connection closes or the key is replaced.
* C. Build the endpoint anew inside the running serve.

## Decision Outcome

Chosen option: A.

* serve's connection sets `nats.IgnoreAuthErrorAbort`. It does not take the other settings that the Go package's
  connection has: it still signs in with whatever the credentials file holds, and keeps what it publishes while it is
  down. A refusal is logged once, then at most once a minute, with one line when it is over.
* When the credentials file holds another user key than the one serve signs with, the `send` tool fails and `status`
  says not ready, both with "this endpoint has new credentials; restart this session to send". Incoming mail goes on.
  A renewed credential for the same key changes nothing. The `reply` tool is unchanged: an answer to a live prompt is
  not signed.
* When the NATS client closes the connection for good, serve logs a line and `status` says not ready: "the connection to
  the server is closed; restart this session". serve neither exits nor connects again.

### Consequences

* Good, because a server that refuses everybody for a while costs no restart.
* Bad, because a revoked endpoint's serve now tries for as long as the session lasts.
* Bad, because the `doctor` tool names neither the replaced key nor the closed connection, so `status` gives no hint
  in these two cases.
* Bad, because serve's registration and heartbeat are still signed with the old key until the restart, so others see
  the endpoint as offline.

### Confirmation

`cmd/mash/serve_signin_test.go`.

## Pros and Cons of the Options

### B. Exit

* Good, because nothing stays up that does not work.
* Bad, because a passing fault would end the session's mail until a person reconnects it, and a replaced key would stop
  incoming mail, which works.

### C. Build the endpoint anew

* Good, because no restart is needed.
* Bad, because the service, the hooks' mail folder, the lease and the wakes would all have to be wired again.

## More Information

Issue #3240. ADR 0097 relies on a client that reconnects without limit, which this keeps true for a refused sign-in.
An error from the server that the NATS client does not know still closes the connection.
