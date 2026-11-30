# Operating modes: self-run and hosted

mash runs in one of two modes. One question tells you which: **do you hold
the NATS operator key?**

- **Self-run (self-managed).** You run the NATS server and hold the
  operator key. `mashctl` keeps it in its key store on the machine where
  you run `mashctl`. This is the mode mash 0.5.x supports.
- **Hosted.** A provider, for example Synadia Cloud, runs the NATS server
  and holds the operator key. You never see it.

The `mash` program that a session runs works the same in both. The
difference is what `mashctl`, the administrator's tool, can do.

## Side by side

| | Self-run | Hosted |
|---|---|---|
| Who holds the operator key | You, in `mashctl`'s key store | The provider |
| Who runs the NATS server | You | The provider |
| What `mashctl` can do | Create and delete endpoints with signed keys; planned for 0.6.0: write a security policy | Not supported in 0.5.x; see [Synadia Cloud](synadia.md) |
| Revoking a deleted endpoint's credential | `mashctl` writes a revocation | `mashctl` cannot |
| Proof that a policy push landed | Planned for 0.6.0: `mashctl` asks each server | Not available: a hosted customer has no system user, so there is no proof |
| Security policy | Planned for 0.6.0 | Not decided. Recommended: no policy in hosted mode. |

## What this means today

**A deleted credential keeps working in hosted mode.** A credential
carries no expiry, and only the operator key can revoke it. Where a
provider holds that key, a deleted endpoint's credential keeps working
until the provider acts. This is true of 0.5.x today.

In 0.5.x `mashctl` does not support hosted accounts at all. The page
[Synadia Cloud](synadia.md) says what works and what to run instead.

## Security policy and 0.6.0

The security policy, and the hosted behaviour below, belong to the 0.6.0
release. They are not in the released binaries today.

Whether hosted mode gets a policy is not decided. The recommendation is
none: every policy change is signed with the operator key, so a hosted
customer could not make one. Under that recommendation, `mashctl policy
apply` would stop with a message that the policy needs the operator key
and change nothing. Creating and deleting endpoints would stay as in
0.5.x. The cost is that a hosted user would have no server-enforced limits
on who may reach whom. This has not been tried with a real provider.

## Where the operator key lives

In self-run mode the operator key is in `mashctl`'s key store on the
`mashctl` machine. Endpoint hosts never need it. Whoever
holds it can sign for every account under that operator, so keep it with
the person who runs the servers.
