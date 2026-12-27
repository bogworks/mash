// Command example is a small program with a mash mailbox. It saves each mail as a file in a folder, and answers a live
// prompt with how many it has saved. It runs until it is interrupted:
//
//	MASH_ENDPOINT=alice.home.archive go run ./internal/mash/example ~/mail
//
// The endpoint is made first, with mashctl endpoint create.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/bogworks/mash/internal/mash"
)

func main() {
	if len(os.Args) != 2 {
		log.Fatal("usage: example FOLDER")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1]); err != nil {
		log.Fatal(err)
	}
}

// run returns nil when ctx ends while it works. After an error the program can simply be started again: what it had not
// confirmed comes again.
func run(ctx context.Context, folder string) error {
	opts, err := mash.OptionsFromEnv()
	if err != nil {
		return err
	}
	opts.Log = slog.Default() // without it nobody learns of refused mail
	me, err := mash.Open(ctx, opts)
	if err != nil {
		return err
	}
	defer me.Close()
	if err := me.Hold(ctx); err != nil {
		return err
	}

	// Mail and prompts come side by side. When one of the two loops ends, the other does too, and only then Close runs.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	ended := make(chan error, 2)
	go func() { ended <- saveMail(ctx, me, folder) }()
	go func() { ended <- answerPrompts(ctx, me, folder) }()
	err = <-ended
	cancel()
	return errors.Join(err, <-ended)
}

// retry calls f again as long as the server cannot be reached and ctx has not ended. Any other error is returned.
// A call that took longer than mash's own limit ends with DeadlineExceeded: ctx has no deadline here.
func retry(ctx context.Context, f func() error) error {
	for {
		err := f()
		if !errors.Is(err, mash.ErrUnreachable) && !errors.Is(err, context.DeadlineExceeded) {
			return err
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(2 * time.Second):
			log.Printf("trying again: %v", err)
		}
	}
}

func saveMail(ctx context.Context, me *mash.Endpoint, folder string) error {
	for {
		var m *mash.Mail
		err := retry(ctx, func() (err error) { m, err = me.Receive(ctx); return err })
		if err != nil && ctx.Err() != nil {
			return nil // stopped
		}
		if err != nil {
			return err
		}
		if err := save(folder, m); err != nil {
			return err // not confirmed, so it comes again
		}
		// Not with ctx: a mail that is saved is confirmed also when the program is being stopped.
		err = retry(ctx, func() error { return me.Confirm(context.WithoutCancel(ctx), m) })
		if err != nil {
			return err
		}
		log.Printf("saved mail %d from %s", m.Number, m.From)
	}
}

// save returns nil once the mail is on the disk. A mail that comes again has the same time and number, so it is
// written over its first copy.
func save(folder string, m *mash.Mail) error {
	text, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	name := fmt.Sprintf("%s-%d.json", m.Time.UTC().Format("20060102T150405.000000000"), m.Number)
	f, err := os.Create(filepath.Join(folder, name))
	if err != nil {
		return err
	}
	_, err = f.Write(text)
	return errors.Join(err, f.Sync(), f.Close())
}

func answerPrompts(ctx context.Context, me *mash.Endpoint, folder string) error {
	for {
		var p *mash.Prompt
		err := retry(ctx, func() (err error) { p, err = me.NextPrompt(ctx); return err })
		if err != nil && ctx.Err() != nil {
			return nil // stopped
		}
		if err != nil {
			return err
		}
		saved, err := os.ReadDir(folder)
		if err != nil {
			return err
		}
		if err := p.Answer(context.WithoutCancel(ctx), fmt.Sprintf("%d saved", len(saved))); err != nil {
			log.Printf("the prompt of %s is not answered: %v", p.From, err) // it concerns this asker only
		}
	}
}
