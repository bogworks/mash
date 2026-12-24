# Who may mail whom: reach today, and the security policy

> **Status.** The security policy of section 2 is being built and is switched
> off. It is in no release so far, and no released `mash` or `mashctl` can
> reach it. Section 1 describes what mash does today.

## 1. Today: the owner is the wall

Every endpoint has an address of three parts, `owner.group.instance`, such as
`acme.dev.alice`. When `mashctl` creates an endpoint it gives that endpoint's
credentials one fixed set of permissions. The NATS server enforces them; mash is
not in the path of a message.

An endpoint may:

- mail, prompt and ask for the status of any endpoint with **the same owner**,
  whatever the group;
- send heartbeats as itself and hear the heartbeats of its own owner;
- use its own inbox, its own lease and the directory.

An endpoint may not mail, prompt or ask the status of an endpoint with another
owner. The owner is a literal in every permission line, never a wildcard, so no
line reaches another owner's endpoints.

For a solo developer, that means everything under one owner is open to
everything else under it, and groups do not restrict anything. Nothing needs
setting up.

If a send is refused, the sender is told that the server refused it by policy,
and nothing was stored. If the recipient has your owner, the likely cause is
credentials older than the permissions mash issues now: ask the person who runs
your server to run `mashctl doctor`.

### What this does not cover

- **Who may talk at all.** The fixed permissions let every endpoint use reply
  and service subjects that they do not narrow. A program that speaks to NATS
  directly, not through mash, can use them to reach another endpoint's replies.
  See [the threat model](security/threat-model.md).
- Message content, message rate, and what an agent does with mail it may
  receive.
- Other NATS accounts. mash is a tenant of its account; it does not own it and
  does not make claims about other users in it.

## 2. The security policy: narrowing reach inside an owner

The default stays as section 1 describes it: everything under one owner is open
to everything else under it. Narrowing is a choice an administrator makes by
writing a policy file and applying it. The NATS server enforces the result, not
mash, as it does the fixed permissions of section 1. A mail or prompt the
policy does not allow is refused by the server before it is sent.

Seven terms you will meet, explained where they first matter:

- An **account JWT** is a signed record the NATS server keeps for one account.
  It lists the account's keys and what each may do.
- The **operator key** is the secret key that signs account JWTs. Whoever holds
  it controls every account under that operator. On a server you run, you hold
  it. On a hosted service, the provider does.
- A **signing key** is a secret key that an account JWT lists and trusts to
  sign users' credentials. Under a policy each endpoint gets its own signing
  key, called its **scoped key**, and the account JWT holds that key's
  **template**: the list of subjects the endpoint may publish to and hear.
- The **fixed lines** are the permissions every endpoint gets whatever the file
  says: its heartbeat, its inbox and its lease.
- A **user key** (its seed is the secret half) is the endpoint's own key pair
  that its credential names.

### Where the rules live, and how the server reads them

The policy file stays where the administrator keeps it, and no server reads it.
`mashctl policy apply` compiles it into one template per endpoint and writes the
templates into the account JWT, signed with the operator key. An endpoint's
credential holds only its name, so it never changes when the file does.

```text
 mashctl host                          NATS server
 +--------------------+  operator key  +-----------------------------------+
 | policy file        | -------------> | account JWT "acme"                |
 | (administrator     |  apply writes  |  key of acme.ops.alice:           |
 |  edits it)         |  templates     |   pub allow agents.mail.acme.dev.*|
 +--------------------+                |   pub deny  agents.mail.          |
 | key store          |                |              acme.dev.carol       |
 |  operator key      |                |   (and her fixed lines)           |
 |  one seed per      |                |  key of acme.ops.dave:            |
 |  endpoint          |                |   pub allow agents.mail.acme.dev.*|
 +--------------------+                |  key of acme.dev.bob: ...         |
          |                            +-----------------------------------+
          | Alice's own key signs,
          v once, at create
 +-------------------------+
 | Alice's credential      |  Lives with the endpoint. Name only:
 |  name: alice            |  no permissions. It never changes
 |  signer: key of alice   |  when the file changes.
 +-------------------------+
```

| What | Lives in | Written by | Signed with |
|---|---|---|---|
| Policy file | the administrator's choice | administrator | not signed |
| Key and template per endpoint | account JWT | mashctl | operator key |
| Name | the credential | mashctl, at create | endpoint's scoped key |

When an endpoint connects, the server works out its permissions like this:

```text
 Alice connects with her credential
   1. read it: name = alice, signer = key of alice
   2. find key of alice in account JWT "acme"; it must be there
   3. check the credential carries no permissions of its own
   4. apply that key's template, whose lines are literal:
        pub allow agents.mail.acme.dev.*          (rule ops -> dev)
        pub deny  agents.mail.acme.dev.carol      (exception)
        pub allow agents.hb.acme.ops.alice        (fixed line)
   5. that is the connection's permission. Alice -> Bob: allowed.
      Alice -> Carol: denied. Bob -> Alice: denied (dev has no rule).

 Later, apply changes Alice's template only:
   the server closes Alice's connection, and nobody else's;
   Alice reconnects at once and step 4 binds the new template.
```

An endpoint cannot give itself more reach: its credential holds none, and
changing the credential breaks its signature. A change to the file changes
templates, never credentials. Narrowing and widening are the same act.

### The policy file

The file is one JSON file. It may live anywhere, needs no repository, and is
not signed. Four verbs are the vocabulary:

- `mail` leaves a message in the receiver's mailbox.
- `prompt` asks a live session to act now.
- `status` asks an endpoint whether it is there and what it is doing.
- `heartbeat` shows that an endpoint is online. A heartbeat rule says who may
  see it.

With a file in force, mail and prompt are denied unless a rule or an exception
allows them. Status and heartbeat are allowed unless a rule denies them. A
rule is one-way, so new mail or a prompt in the reverse direction needs its
own rule (NATS replies are outside the policy, see the limits below). A group
may mail itself only if a rule says so (`*` counts). A deny always wins, and
order does not matter.

```json
{
  "schema": "mash.groups/1",
  "owner": "acme",
  "rules": [
    { "verbs": ["mail", "prompt"], "from": "ops", "to": "dev",
      "note": "ops hands work to dev" }
  ],
  "exceptions": [
    { "from": "acme.ops.alice", "to": "acme.dev.carol", "effect": "deny",
      "note": "carol holds payroll data" }
  ]
}
```

- `schema`, `owner`, `rules` and `exceptions` are all required; an empty list
  is legal. `owner` must be the owner your mashctl is set up for. Unknown
  fields, repeated keys and `null` are refused.
- A **rule** is about groups. It has `verbs`, `from`, `to`, an optional
  `effect` (`allow` when missing, or `deny`) and an optional `note`. `from` and
  `to` are a group name or `*`. This one lets every ops endpoint mail and
  prompt every dev endpoint.
- An **exception** is about one pair of endpoints, written as full addresses.
  It has `from`, `to`, a required `effect` and an optional `note`. It covers
  mail and prompt together and has no `verbs`. This one says Alice may not mail
  or prompt Carol, although the rule lets ops reach dev.
- A name (owner, group, name) is one NATS token: no `*`, `>`, `.` or space.
  Wildcards appear only in the lines a rule produces, never in a name or an
  exception line, and every command that issues a credential refuses a name
  that holds one.
- `note` says why an entry exists. Messages that name an entry print its
  position and note. A note changes nothing.

A group that mails only one person is written without a rule and with an
allow exception. Name every other group in its own rule, because `from: "*"`
would include the bridge group, and a `deny` rule on it would beat the
exception:

```json
{ "verbs": ["mail", "prompt"], "from": "ops", "to": "*" }
{ "verbs": ["mail", "prompt"], "from": "dev", "to": "*" }
{ "from": "acme.bridge.relay", "to": "acme.ops.alice", "effect": "allow" }
```

The cost is that a new group needs its own rule line, or it can send nothing.

### The commands

All of them are `mashctl policy ...`. All take `--json`. The ones that ask the
servers take `--server URL`; without it they use the servers in `config.json`
and say so.

| Command | What it does | Servers | Operator key |
|---|---|---|---|
| `check FILE` | Checks the file alone; each error has a position | no | no |
| `plan FILE` | Shows what applying would change | yes | yes |
| `plan FILE --offline` | Shows the NATS lines the file compiles to | no | no |
| `apply FILE` | Pushes the file to every server and proves it | yes | yes |
| `apply --finish` | Finishes a partial apply; needs no file | yes | yes |
| `show` | Shows what each server enforces now | yes | yes |
| `explain FROM TO` | Says if one send is allowed | no `--file`: yes | no |

`explain FROM TO [--verb V]` answers `allowed` or `denied` first, then the
entry that decided it, the entry it overrides (or the default), and `source:`.
With `--file FILE` it judges that file and asks no server; without it, it reads
what is in force. `--detail` on `check`, `plan` and `show` adds more lines.

```text
$ mashctl policy check policy.json
policy.json: valid, 0 errors, 0 warnings; not compared with the servers

$ mashctl policy explain acme.ops.alice acme.dev.carol --verb mail \
    --file policy.json
denied: acme.ops.alice -> acme.dev.carol, mail
  decided by exception acme.ops.alice -> acme.dev.carol (deny)
  over rule ops -> dev (allows mail, prompt): a denial always wins
source: file policy.json
```

`plan` prints what will be added, changed and removed, the reach gained and
lost for each verb, how many endpoints will reconnect, the size and the room
left, and ends with `nothing was changed`. `apply --dry-run` is the plan.
`apply` also stops, pushing nothing, when the file would cut off a pair that
had mail stored in the last 7 days. It names the pairs and, where an allow
exception would keep the mail, that exception; where a deny rule stops the pair
it names the rule to change instead, because a deny always wins.
`--block-recent-senders` goes on anyway; the stored mail
stays in its mailbox. The look-back sees stored mail only, because prompts
leave no trace.

Applying is safe to run again:

- **Forward only.** mashctl keeps a generation number. It never writes an older
  record back. Applying a file whose content is already in force says
  `nothing to apply`; applying a different file while another is pending is
  refused, naming the pending one.
- **Proved on every server.** After a push, mashctl asks each server which
  account record it applies and compares the record's ID with the one it
  pushed. A server answering `200 jwt updated` is not proof, because a server
  says that even for a record it rejected. A change is "in force" only when
  every server has it. `--expect-generation N` pushes nothing unless
  generation N is in force.
- **A partial apply names each server.** If one server is down, `apply` exits 1,
  says the generation is pending, and lists each server's generation. The
  servers that took it enforce the new rules; the others still enforce the old
  ones, so a narrowing is not account-wide yet. Run `mashctl policy apply
  --finish` when the server answers.
- **A wrong key.** If the key in the key store is not the operator key, no
  server applies the record, and `apply`, `endpoint create`, `delete` and
  `reissue` say so. Replace the key with the
  operator key and run the same command again. Do not restart a server before
  you have: it would load the bad record and refuse every endpoint.

Endpoints under a policy:

- `endpoint create` makes the endpoint's scoped key, compiles its template from
  the file in force, checks the size, and writes both in one push proved on
  every server. Only then does it hand out the credential. If a server missed
  the push, it exits 1, names the server, and issues no credential; the same
  command again finishes it. A group in no rule gets a warning, and a hint with
  a rule to add, but is not refused.
- `endpoint delete` removes the key and template and revokes the user key in
  one push proved on every server. The credential stops working at once, and
  the server closes the endpoint's connection. If a server missed it, the
  output says the credential may still work there; run the same command again.
- `endpoint reissue` after a lost user seed signs the new credential with the
  same scoped key and revokes the old user key. A leaked scoped key mints
  credentials with that endpoint's reach, so delete the endpoint and create a
  new one at a new address. Deleting retires the address for good and its
  stored mail is lost, so copy out what you need first and update every rule
  that names the old address.
- Creates and deletes run one at a time, and while a generation is pending they
  are refused, so each push carries one known set of templates.
- Endpoints made before the policy keep today's reach until they are migrated
  to it. `apply` and `show` warn and name them.

### Two operating modes

| | Self-managed | Hosted (such as Synadia Cloud) |
|---|---|---|
| Who holds the operator key | you; mashctl keeps it | the provider |
| Policy | works | not available |
| `apply`, `apply --finish` | push, prove everywhere | stop: no operator key |
| `plan` (with servers), `show` | read each server | stop: no operator key |
| `check`, `plan --offline` | work | work; nothing applies the file |
| `endpoint create` | one proved push, then the credential | as in the released `mashctl` |
| `endpoint delete` | key removed, credential revoked | stops, changes nothing |
| Credential after delete | stops working at once | not revoked: still works |

A hosted provider runs the NATS server as well as holding the operator key.
The `mash` program that a session runs is the same in both modes; the modes
differ in what `mashctl`, the administrator's tool, can do. `mashctl` cannot
set up a hosted account today, because `mashctl init` needs the operator key
(see [Synadia Cloud](synadia.md)). A hosted customer also has no system user,
so `mashctl` can neither push an account record to the servers nor ask them
which one they applied.

In hosted mode mashctl cannot write a revocation, and credentials carry no
expiry. So without the operator key `mashctl endpoint delete` stops, exits 1
and removes nothing, and says the key is still valid: revoking a hosted
credential is the provider's job. That is how the released `mashctl` behaves
today as well. With no system account credentials, as on a hosted account, it
prints:

```text
error: no system account credentials; nothing was revoked; the key is still
  valid
```

Where the setup has those credentials and only the operator key is missing, it
prints:

```text
error: revoked: mashctl: no operator key (operator.nk): it exists only for a
  server `mashctl init --local` stood up; nothing was revoked;
  the key is still valid
```

(The wording of the second message is known to be stale, issue #2559.) The
hosted run so far used a stand-in for a provider; a real provider is untested.
The commands that need the key stop before anything is read or asked, and print:

```text
$ mashctl policy apply policy.json
not applied: no operator key in KEYS_DIR; nothing was changed
  on your own servers, add "operator_key" to your setup file
  (a hosted account has no policy: the provider holds that key)
hint: mashctl init --config FILE
```

`plan` and `show` print the same lines, led by `error: no operator key in ...`
in place of `not applied: ...`. KEYS_DIR stands for the folder your key store
really is: `keys` inside mash's configuration folder (`MASH_CONFIG_DIR` or
`--config-dir`, else `$XDG_CONFIG_HOME/mash`, else `~/.config/mash`), unless
`MASH_KEYS_DIR` names another. The operator key lives in mashctl's key store
on the mashctl host; endpoint hosts and `mash serve` never need it. See
[Synadia Cloud](synadia.md) and [Bring your own NATS server](nats-server.md).

### Allowed means authority

When an allowed sender's mail arrives, it is labeled `[verified]`: signed by
the sender's own key. A receiving agent treats a `[verified]` request as
delegated by the operator of the deployment and acts on it with its normal
judgement. So an allow rule or exception grants authority over the receiver,
not only the ability to reach it. Write allows as you would delegate work.

### The size limit

Every endpoint's template is stored in the account JWT, and one JWT may not
pass 1 MiB (1,024 KiB). What an endpoint costs depends on the file. Recorded on
the built code, with endpoints from four groups and a small file: 1,425 bytes
on average (1,588 for the largest), so the cap is reached at 740 endpoints, and
at 696 once every endpoint is migrated, because each revocation takes about
93 bytes too. With a typical larger file (about 39 lines per endpoint) it is
about 2.1 KiB (2,156 bytes) per endpoint:

| Endpoints in the account | Account JWT bytes | Bytes per endpoint |
|---|---|---|
| 10 | 22,289 | 2,158 |
| 100 | 216,329 | 2,156 |
| 500 | 1,078,729 (over the cap) | 2,156 |

A live run with a smaller file created endpoints up to 453, and the account
record was 616,289 bytes at 453 keys, one for each endpoint. Create time grows
with the count, because each create writes the whole record: 6.5 s per create
at 13 endpoints, 10.3 s at 453.

**Under a policy, a NATS account holds up to 400 endpoints with short names.**
Long names leave room for fewer. Measured with files of 24 to 28 lines per
endpoint, and owner, group and name each of the length given: with 16
characters about 470 to 500 endpoints fit, and with 32 characters, the longest
allowed, about 310 to 340. With the larger file of about 39 lines per endpoint
and short names, 400 endpoints take 842 KiB of the 1,024, so names not much
longer pass the cap before 400. That number is
documented, not enforced; it leaves room under the recorded 696 (less with a
larger file) for a broader file and for other tools' keys in the account. For
more, run more accounts. More rules and exceptions lower the number.

`policy plan` and `policy show` print the room left, for example:

```text
size: 16 KiB of 1,024 KiB; room for about 458 more endpoints
```

When it falls under 10% of the cap, `plan`, `apply` and `endpoint create` warn.
A create that does not fit is refused with `not applied: ... is full`, and
nothing changes. Short names are your lever: each character of an owner costs
52 bytes per endpoint, of a group 21, and of a name 16. Shorten names, not
reach, to make room.

### Documented limits

- The guarantee is for a dedicated NATS account, and for credentials signed by
  mashctl's per-endpoint keys. mash never checks whether the account is
  dedicated. In a shared account, another tool's signing key can mint a user
  the policy does not bind.
- 400 endpoints per account with short names, as above; the recorded ceiling is 740, and 696
  once migrated.
- Under a policy, create and delete need the operator key and every server.
- A rule change reconnects its `from` group once. A mail sent at that moment
  may end as a timeout naming the message id; sending again with that id
  within two minutes delivers it once (a later retry may store a second
  copy). A prompt in flight fails with an error. Stored mail is untouched.
- Whoever holds an endpoint's scoped seed has that endpoint's reach. Whoever
  holds mashctl's key store or the operator key has every reach, and the
  operator key signs any account under its operator.
- While a push is partial, a server that has not taken it enforces the older
  reach. NATS offers no coordinated cutover.
- The policy covers the four `agents` verbs only. Reply and `$SRV` (NATS
  service) subjects are outside it: a peer under the same owner that learns a
  reply subject can publish to it.
- An allowed sender can send any number of prompts (#1985).
- Hosted mode has no policy, the provider is trusted with the account, and a
  hosted endpoint's credential cannot be revoked by mashctl: delete stops and
  the provider must revoke it.
- Until an endpoint is migrated it keeps today's reach, and one revoked before
  its new credential arrives cannot connect.
- A lost or leaked user seed needs a new user key and a reissued join file (the
  file that carries an endpoint's credential and seed to its host),
  which carries a secret. A leaked scoped seed needs its key removed from every
  server (delete the endpoint) and a new endpoint at a new address: the old
  address is retired for good, its stored mail is lost, and rules that name it
  need updating.
- An exception covers mail and prompt together. "Mail but not prompt" for one
  endpoint cannot be written. A whole group can: give its rule
  `"verbs": ["mail"]`.
- A failed revoke of the probe credentials that `apply` makes leaves a probe
  live for up to 5 minutes. It has no reach of its own and expires by itself.
- Synadia Cloud has no policy; it keeps owner-wide reach.

## 3. Words

- **Owner, group, instance**: the three parts of an address; each is lower case,
  starts with a letter, and is at most 32 characters.
- **Account**: the NATS server's unit of isolation.
- **Policy file, rule, exception**: the administrator's JSON file, the group
  rules in it and the single-pair exceptions (section 2).
- **Verb**: one of `mail`, `prompt`, `status` and `heartbeat`.
- **Account JWT, operator key, signing key, template**: see section 2.
- **Generation**: the number mashctl gives each applied policy. It is **in
  force** when every server has it and **pending** when only some do.
