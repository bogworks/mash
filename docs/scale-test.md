# The scale test

The scale test runs a release candidate with 100 endpoints on 3 machines and one server. It sends 2,450 mails, cuts one
machine's network, stops the server, and checks that every mail arrived once and in order. The "machines" are containers
on one host, or [on two](#run-it-on-two-hosts). The endpoints are test mailboxes that run the real `mash serve`; there are
no AI sessions.

Make one run on every release candidate. From 0.7.1 the [release check](release.md) refuses a candidate without the
record of a run that passed.

## What it needs

- A Linux amd64 host with podman and network access, and the Go toolchain that builds mash.
- Room for four containers. Each is limited to 8 GB of memory and 2 processors. They are expected to use about 3 GB
  together, and less than 2 GB of disk (estimates).
- A quiet host. The run has time limits, and other heavy work, such as CI jobs, can make it miss one.
- The full commit of the candidate, the one that will be tagged.

It needs no NATS server and no mash setup: it makes its own server, keys and mailboxes, and does not read yours.

## Run it

From a clean checkout of the candidate:

    scripts/scale-test <commit>

A run is expected to take 20 to 30 minutes (an estimate), and is ended after 45. With more than 100 endpoints it is ended later, by up to 80 minutes; its first lines say the limits. Progress is shown while it runs. At the
end there is one line for each of the six checks, then the result:

| Line | What it checks |
|---|---|
| `mail` | every mail of the run arrived once, at the right mailbox, each sender's in order |
| `wake` | 10 idle sessions are woken by a task mail within 60 s, and not by an `fyi` |
| `cut` | one machine loses its network for 3 minutes: the others still exchange mail, and `mash who` shows it offline within 90 s and online within 120 s of the return |
| `stop` | the server is stopped for 3 minutes: sends fail and say so, and all endpoints are back within 120 s without a restart |
| `waiting` | 300 mails sent to an endpoint that is off all arrive when it comes on |
| `who` | `mash who` matches what was running, at four moments |

The run writes three things to the root of the checkout, with the commit shortened to 7 characters in the names: the
record `scale-<commit>.json`, the log `scale-<commit>.log`, and the directory `scale-<commit>.run` with every mail and
event of the run. It removes its containers, whatever the result, and warns if it could not ("containers not removed").
To stop it early, press Ctrl-C once and wait for the line that begins with `RESULT:`.

Another run of the same commit writes over the record and the log. Move them away first if you still need them.

## Run it on two hosts

One of the machines can run on a second host, so that its mail crosses a real network:

    scripts/scale-test --second-host bob@192.0.2.20 --publish 192.0.2.10:4222 <commit>

- `--second-host` is what you would give `ssh` to reach the second host. ssh must get in without asking for anything.
- `--publish` is an IP address of the first host, and a free port on it, that both hosts can reach. The test's server
  listens there while the run lasts. It takes TLS connections and signed-in users only. An address in `10.0.2.0/24`,
  as many virtual machines have, does not work where rootless podman uses that network for its containers
  (slirp4netns): the run then stops with `the server at tls://... did not answer`.

The second host needs:

- Linux on amd64 with podman and network access, and room for one container with the limits above.
- podman's socket, for the user that ssh signs in as: `systemctl --user enable --now podman.socket`.
- That user's services running without a login: `loginctl enable-linger`.
- A clock within one second of the first host's. The run stops at the start if it is not. Keep both on time
  synchronization: a smaller difference is in the record (`clock ahead`, and `give or take` for how exact that figure
  is) but is not taken off the times that are judged (#3453).

It needs no Go and no checkout. The run copies the programs there, and removes its container at the end.

If the ssh connection is lost, the run stops with `the connection to <host> was lost`, and cannot pass. The container on
the second host may then still be there. The file `rig-ids.json` in the run's directory names it.

## What the result means, and what to do

| Result | Exit | Meaning |
|---|---|---|
| `PASS` | 0 | all six checks were made and passed |
| `FAIL` | 1 | at least one check failed |
| `COULD NOT DECIDE` | 5 | no check failed, but at least one could not be made (`NOT RUN`) |

A run that was stopped with Ctrl-C ends with exit 3, whatever its result line says: it does not count, make a new one.
Exit 2 means that the command was typed wrong and nothing was run. `scripts/scale-test --help` explains the screen.

**After PASS:** keep the record and give it to the release check with `--scale scale-<commit>.json`. It counts for that
commit and those binaries only: if the candidate changes, run the test again.

**After FAIL:** do not tag, and do not repeat the run to get a PASS. Keep the record, the log and the directory, and open
an issue with the failed lines; the record names the endpoints and the mails.

- Mail missing, doubled, out of order or at the wrong endpoint always holds the release. Fix it, and run the test on the
  new candidate.
- A missed time limit holds the release until the maintainer decides. Say what else ran on the host at the time. The
  release check has no switch that lets it through.

**After COULD NOT DECIDE:** this says nothing about mash, and the release still waits. The `error:` line and the log say
what stopped the run, for example a container that did not start. Put that right and run the test again.
