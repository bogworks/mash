package mash_test

// These examples need a server, so none has an "Output:" comment: go test compiles them and does not run them.
// Each is shown on its own in the documentation, so each is complete and uses no helper of this file.

import (
	"context"
	"errors"
	"fmt"
	"log"
	"log/slog"
	"path/filepath"
	"time"

	"github.com/bogworks/mash"
)

// Open an endpoint and list who is there. Run it with MASH_ENDPOINT=team.dev.alice.
func ExampleOpen() {
	ctx := context.Background()
	opts, err := mash.OptionsFromEnv()
	if err != nil {
		log.Fatal(err)
	}
	opts.Log = slog.Default() // without it nobody learns of refused mail
	me, err := mash.Open(ctx, opts)
	if err != nil {
		log.Fatal(err)
	}
	defer me.Close()

	peers, err := me.Who(ctx)
	if err != nil {
		log.Print(err) // not log.Fatal, which would skip Close
		return
	}
	for _, p := range peers {
		fmt.Println(p.Address, p.Online)
	}
}

// Send a mail to Bob, who does not have to be online.
func ExampleEndpoint_Send() {
	ctx := context.Background()
	opts, err := mash.OptionsFromEnv() // MASH_ENDPOINT=team.dev.alice
	if err != nil {
		log.Fatal(err)
	}
	me, err := mash.Open(ctx, opts)
	if err != nil {
		log.Fatal(err)
	}
	defer me.Close()

	var o mash.SendOptions
	n, err := me.Send(ctx, "team.dev.bob", "Please review the plan.", o)
	var uncertain *mash.UncertainError
	if errors.As(err, &uncertain) {
		// The mail may be stored. With the same Key, within 2 minutes, it is stored only once.
		o.Key = uncertain.Key
		n, err = me.Send(ctx, "team.dev.bob", "Please review the plan.", o)
	}
	if err != nil {
		log.Print(err)
		return
	}
	fmt.Println("stored in Bob's mailbox as mail", n)
}

// Take the next mail, and confirm it once the work on it is done.
func ExampleEndpoint_Receive() {
	ctx := context.Background()
	opts, err := mash.OptionsFromEnv() // MASH_ENDPOINT=team.dev.alice
	if err != nil {
		log.Fatal(err)
	}
	opts.Log = slog.Default() // mail whose sender is not proven is only reported here
	me, err := mash.Open(ctx, opts)
	if err != nil {
		log.Fatal(err)
	}
	defer me.Close()
	// Receive needs Hold. One program at a time holds a name.
	if err := me.Hold(ctx); err != nil {
		log.Print(err)
		return
	}

	m, err := me.Receive(ctx) // waits until there is mail
	if err != nil {
		log.Print(err) // on mash.ErrUnreachable it can be called again
		return
	}
	fmt.Printf("from %s: %s\n", m.From, m.Text) // your work goes here; save it before you confirm

	// A mail that is not confirmed comes again after the next Hold.
	if err := me.Confirm(context.WithoutCancel(ctx), m); err != nil {
		log.Print(err)
	}
}

// Alice and Bob in one program: each writes to the other and reads what the other sent.
func Example_twoEndpoints() {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	alice, err := mash.OptionsFromEnv() // MASH_ENDPOINT=team.dev.alice
	if err != nil {
		log.Fatal(err)
	}
	alice.Log = slog.Default()
	bob := alice
	bob.Address = "team.dev.bob"
	// Right when neither MASH_CREDS nor config.json names a credentials file.
	bob.Credentials = filepath.Join(filepath.Dir(alice.Credentials), "team.dev.bob.creds")

	var both []*mash.Endpoint
	for _, o := range []mash.Options{alice, bob} {
		e, err := mash.Open(ctx, o)
		if err != nil {
			log.Print(err)
			return
		}
		defer e.Close()
		if err := e.Hold(ctx); err != nil {
			log.Print(err)
			return
		}
		both = append(both, e)
	}

	for i, to := range []string{bob.Address, alice.Address} {
		if _, err := both[i].Send(ctx, to, "Hello, "+to, mash.SendOptions{}); err != nil {
			log.Print(err)
			return
		}
	}
	for _, e := range both {
		m, err := e.Receive(ctx) // the next waiting mail: in an empty mailbox, the one just sent
		if err != nil {
			log.Print(err)
			return
		}
		fmt.Printf("from %s: %s\n", m.From, m.Text)
		if err := e.Confirm(context.WithoutCancel(ctx), m); err != nil {
			log.Print(err)
			return
		}
	}
}
