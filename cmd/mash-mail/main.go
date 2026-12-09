// Command mash-mail is a basic diagnostic tool: your mash mail at a prompt, in
// the style of mailx.
package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"

	"github.com/bogworks/mash/internal/mailmode"
)

const help = `mash-mail: a basic diagnostic tool for your mash mail.

Usage: mash-mail

It opens your mash endpoint as a mailbox of its own, with a prompt, header
lines and a few commands in the style of mailx. New mail is shown as it
arrives. It is a session on the mailbox: while it is open, no other session
can have the same endpoint, and it never takes a name that is in use. The
endpoint is chosen as mash chooses it (MASH_ENDPOINT, or the one endpoint
installed here), with the same server and credentials.

Type ? at the prompt for the commands. There is no delete: mash keeps mail
until it ages out. It is a plain tool for looking at mail, not part of mash's
interface, and it may go away.
`

func main() {
	os.Exit(run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}

func run(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	warnSkipEncryption(stderr) // once per invocation, before anything else
	if len(args) > 0 {
		if args[0] == "--help" || args[0] == "-h" || args[0] == "help" {
			fmt.Fprint(stdout, help)
			return 0
		}
		fmt.Fprintf(stderr, "mash-mail takes no arguments (see mash-mail --help)\n")
		return 2
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGHUP)
	defer stop()
	// Ctrl-C is the person's, not a request to exit: it goes to the loop.
	intr := make(chan struct{}, 1)
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, syscall.SIGINT)
	defer signal.Stop(sigs)
	go func() {
		for {
			if _, ok := <-sigs; !ok {
				return
			}
			select {
			case intr <- struct{}{}:
			default:
			}
		}
	}()
	mb, code := openMailbox(ctx, stderr)
	if mb == nil {
		return code
	}
	defer mb.Close()
	over := make(chan struct{})
	defer close(over)
	go func() { // a hang-up or a terminate: give the mailbox back, then go
		select {
		case <-ctx.Done():
			mb.Close()
			os.Exit(1)
		case <-over:
		}
	}()
	return mailmode.Run(mb, stdin, stdout, intr)
}
