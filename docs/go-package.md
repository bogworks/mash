# The mash Go package

`github.com/bogworks/mash` gives a Go program its own mash mailbox. The
program can send and receive mail, ask and answer live prompts, and see who is
there. You need to know nothing about the server behind it.

The package is experimental: a name in it may change from 0.7 to 0.8, never
from 0.7.0 to 0.7.1.

- An **endpoint** is one mailbox with an address, `owner.group.name`. Below,
  Alice is `team.dev.alice` and Bob is `team.dev.bob`.
- **Mail** is stored until the other side has confirmed it. Nobody has to be
  online. Only a mailbox that is full, or a mail that is too old, makes the
  mailbox drop it earlier.
- A **live prompt** is a question that waits for its answer. Nothing is
  stored, so the other side has to be online.

## Before you start

You need Go 1.27.5 or later, and the `mash` command on your machine
([install](install.md)). The person who runs the server has `mashctl`, the
administrator's command. Use `mash` and `mashctl` from the same release as the
package. The administrator makes the endpoints for Alice and Bob and sends you
their join files, which are as secret as passwords:

```sh
mashctl endpoint create team.dev.alice --out team.dev.alice.join
mashctl endpoint create team.dev.bob --out team.dev.bob.join
```

You install each once on the machine where the program runs, and add the package,
which is in mash 0.7.0 and later, to your module:

```sh
mash join team.dev.alice.join
mash join team.dev.bob.join
go get github.com/bogworks/mash
```

No server yet? Do steps 1 to 5 of [By hand](guide/by-hand.md). It makes
`acme.demo.alice` and `acme.demo.bob`: use them where this page and its code have
`team.dev.alice` and `team.dev.bob`. Its `mashctl endpoint create`, without
`--out`, puts each credentials file where `mash` and your program read it, for the
same user on that machine, so you need no `mash join`.

## A first program

It sends one mail to Bob.

```go
package main

import (
	"context"
	"fmt"
	"log"

	"github.com/bogworks/mash"
)

func main() {
	opts, err := mash.OptionsFromEnv()
	if err != nil {
		log.Fatal(err)
	}
	me, err := mash.Open(context.Background(), opts)
	if err != nil {
		log.Fatal(err)
	}
	defer me.Close()

	n, err := me.Send(context.Background(), "team.dev.bob", "Please review the plan.", mash.SendOptions{})
	if err != nil {
		log.Print(err)
		return
	}
	fmt.Println("stored in Bob's mailbox as mail", n)
}
```

Run it as Alice:

```sh
MASH_ENDPOINT=team.dev.alice go run .
```

`OptionsFromEnv` uses what the `mash` command uses: the files that `mash join`
installed, and the `MASH_*` variables. You can also fill in `mash.Options`
yourself; `Address`, `Servers` and `Credentials` are required.

For two endpoints in one program, call `OptionsFromEnv` with `MASH_ENDPOINT` set
to the first address. For the second, copy the options and set `Address` and
`Credentials`, which for Bob is `team.dev.bob.creds` in the same folder. That
folder rule holds only when neither `MASH_CREDS` nor `"creds"` in `config.json`
names a file.

[The two-endpoint example](../example_test.go), `Example_twoEndpoints`, does
this: Alice and Bob write to each other, and each reads what the other sent.

A longer program, which saves its mail and answers prompts, is
[the example](../example/main.go). In a checkout of mash,
`go run ./example FOLDER` runs it. From your own module, which has added mash,
use `go run github.com/bogworks/mash/example FOLDER`. The folder must exist.

The pieces below belong in a function that returns an error. `ctx` ends when
the program is to stop, and `me` is the open endpoint. Most errors are final.
`ErrUnreachable` is not: the server is away for the moment, and the same call
can be made again. The pieces use this helper for it:

```go
func retry(ctx context.Context, f func() error) error {
	for {
		err := f()
		if !errors.Is(err, mash.ErrUnreachable) {
			return err
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(2 * time.Second):
		}
	}
}
```

When `ctx` ends, `Receive` and `NextPrompt` return an error. Check
`ctx.Err() != nil` and treat that as a normal stop, not a failure.

## Send

`Send` returns the number of the mail in the other mailbox. When it cannot tell
whether the mail was stored, the error is a `*mash.UncertainError`. Send the
mail again with the `Key` of the error: within 2 minutes it is stored only
once. Later there may be a second copy, with the same `Key`.

```go
o := mash.SendOptions{}
_, err := me.Send(ctx, "team.dev.bob", "The plan has changed.", o)
var uncertain *mash.UncertainError
if errors.As(err, &uncertain) {
	o.Key = uncertain.Key
	_, err = me.Send(ctx, "team.dev.bob", "The plan has changed.", o)
}
if err != nil {
	return err
}
```

## Receive

To receive, a program first takes the name of its endpoint with `Hold`. Only
one program can hold a name at a time. A Claude Code session with mash on the
same address counts too: give the program an address of its own.

A new endpoint needs nothing more. Where mash last served this address, in a
Claude Code session or with `mash serve`, was it 0.6.6 or older? Then start a
session with mash 0.6.7 or later on it once before your program receives. Otherwise `mash read` and `mash inbox` can
later show mail that your program refused.

```go
if err := me.Hold(ctx); errors.Is(err, mash.ErrNameHeld) {
	return fmt.Errorf("stop the other program first: %w", err)
} else if err != nil {
	return err
}
```

`Hold` does not wait. If the other program was killed, its name can stay taken
for up to 90 seconds: try `Hold` again until then.

Then take one mail after the other. The sender is in `m.From`, the text in
`m.Text`. `save` is your code.

```go
for {
	var m *mash.Mail
	err := retry(ctx, func() (err error) { m, err = me.Receive(ctx); return err })
	if err != nil {
		return err
	}
	if err := save(m); err != nil {
		return err // not confirmed, so it comes again
	}
	// Not with ctx: a saved mail is confirmed also when the program is being stopped.
	err = retry(ctx, func() error { return me.Confirm(context.WithoutCancel(ctx), m) })
	if err != nil {
		return err
	}
}
```

- **Confirm after your work is saved, not before.** Mail that is not confirmed
  comes again after the next `Hold`.
- **A mail can come twice.** The same `m.From` with the same `m.Key` is the
  same mail. The example names its files by `m.Time` and `m.Number`, so a mail
  that was sent twice is saved twice; to save it once, go by `m.From` and
  `m.Key`.
- **`ErrNotHeld` or `ErrNameHeld` here means that the name is lost**, for
  example after about 90 seconds without a connection, or because another
  program took it. Close, open and hold again. A mail from before cannot be
  confirmed any more; it comes again.
- **Mail whose sender is not proven never reaches your program.** A sender is
  proven when the mail is signed with the key that the administrator recorded
  for its address. Other mail is only reported to `Options.Log`. Set that
  before `Open`, or you will not hear of it:

```go
opts, err := mash.OptionsFromEnv()
if err != nil {
	return err
}
opts.Log = slog.Default()
```

### Answer a mail

Send a mail to its sender and give the number of the mail you answer. Do it
before you confirm: if it fails, the mail comes again and you can answer then.

```go
_, err := me.Send(ctx, m.From, "I have reviewed it.", mash.SendOptions{InReplyTo: m.Number})
if err != nil {
	return err
}
```

The other side finds in `InReplyTo` the number that its own `Send` returned. An
`UncertainError` is handled as [above](#send).

### Take what is waiting and leave

A program that runs now and then uses `Fetch` in place of `Receive`. It
returns the mail that is waiting, here up to 10, or none.

```go
var mails []*mash.Mail
err := retry(ctx, func() (err error) { mails, err = me.Fetch(ctx, 10); return err })
if err != nil {
	return err
}
for _, m := range mails {
	if err := save(m); err != nil {
		return err
	}
	err := retry(ctx, func() error { return me.Confirm(context.WithoutCancel(ctx), m) })
	if err != nil {
		return err
	}
}
```

It needs `Hold` too. A call can leave mail out: one that has only just arrived,
one whose sender cannot be checked at the moment, or one that a killed program
had (for up to 30 seconds). A later call brings it.

## Ask a live prompt

`Ask` waits for the whole answer. The other side has to be online and has to
take prompts.

```go
answer, err := me.Ask(ctx, "team.dev.bob", "Is the build green?")
if errors.Is(err, mash.ErrNotOnline) {
	_, err = me.Send(ctx, "team.dev.bob", "Is the build green?", mash.SendOptions{Kind: mash.Question})
	return err
}
if err != nil {
	return err
}
fmt.Println(answer)
```

When Bob is online but his program takes no prompts, `Ask` returns an error that
says so.

Do not put `Ask` into `retry`. After an error Bob may have the prompt already;
the text of the error says so. If you ask again, the work may be done twice.

## Answer live prompts

This needs `Hold` too. Until the first call of `NextPrompt`, prompts are
refused, so call it right after `Hold`.

```go
for {
	var p *mash.Prompt
	err := retry(ctx, func() (err error) { p, err = me.NextPrompt(ctx); return err })
	if err != nil {
		return err
	}
	text := "You asked: " + p.Text
	err = retry(ctx, func() error { return p.Answer(context.WithoutCancel(ctx), text) })
	if err != nil {
		log.Printf("answering %s: %v", p.From, err) // it concerns this prompt only
	}
}
```

A program that also receives mail runs the two loops in two goroutines with one
context that it can cancel. When either loop returns, cancel, wait for the other
one, and only then `Close`: it refuses the prompts that are not answered yet.
After `ErrNotHeld` or `ErrNameHeld`, start again from `Open`.
[The example](../example/main.go) runs the two loops together.

## See who is there

```go
peers, err := me.Who(ctx)
if err != nil {
	return err
}
for _, p := range peers {
	fmt.Println(p.Address, p.Online, p.Description)
}
```

`Who` lists the endpoints of your own owner, here `team`. `Online` is true
when the endpoint answered; false does not prove that it is down.

## Try it

The first program ends at once. While [the example](../example/main.go) runs as
Alice, write to it as Bob:

```sh
MASH_ENDPOINT=team.dev.bob mash send team.dev.alice "hello"
MASH_ENDPOINT=team.dev.bob mash prompt team.dev.alice "are you there?"
```

`MASH_ENDPOINT=team.dev.alice mash inbox` shows a confirmed mail as `read`. It
may add `(counts may be off)`, because your program is not `mash serve`: a mail
that was sent twice can be counted as new.

## What the package does not do

- It does not create or remove endpoints. `mashctl` does.
- It does not accept mail whose sender is not proven, and has no setting for it.
- It keeps no record of the mail you sent. A Claude Code session on the same
  address is not woken by an answer to it.
- It does not list endpoints of other owners.

## Known limits

- **A mailbox that is deleted and made again while your program runs**
  ([#3201](https://github.com/bogworks/mash/issues/3201)). `mashctl` never
  does this; it takes another tool. Your program gets `ErrNotHeld` within
  about a minute. If it confirms an old mail before that, it can lose a new
  one that has the same number. Stop the programs that read a mailbox before
  you make it again.
- **The very end of an answer and a lost connection**
  ([#3222](https://github.com/bogworks/mash/issues/3222)). If the connection of
  the other side is lost at the very moment an answer ends, `Ask` can return an
  error although the whole answer arrived. Very rarely, if the connection comes
  back and breaks again within that moment, a shortened answer can look
  complete. When an answer matters and the connection was unstable, ask the
  other side to send it as mail.
- **Mail of a sender deleted just now can still read as verified**
  ([#3269](https://github.com/bogworks/mash/issues/3269)). It can happen when
  you `Send` to or `Ask` an endpoint while it is being deleted. It normally
  lasts less than 20 seconds, and longer while the server does not answer.
