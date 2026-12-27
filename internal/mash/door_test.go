package mash

import (
	"context"
	"testing"
	"time"

	"github.com/bogworks/mash/internal/mashdoor"
	"github.com/bogworks/mash/internal/testenv"
)

// A handle opened through the door is held and received from through the core only (ADR 0308), with and without the
// name taken.
func TestHandleOfTheDoorDoesNotHoldOrReceive(t *testing.T) {
	d := start(t, testenv.Options{})
	o, _ := d.add(t, alice)
	cfg, err := o.config()
	if err != nil {
		t.Fatal(err)
	}
	cfg.StateDir = t.TempDir()
	for name, takeName := range map[string]bool{"the name taken": true, "no name": false} {
		t.Run(name, func(t *testing.T) {
			ctx := within(t, 20*time.Second)
			h, err := mashdoor.Open(ctx, mashdoor.Spec{Config: cfg, TakeName: takeName})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = h.Close() }()
			e := h.(*Endpoint)
			for call, f := range map[string]func(context.Context) error{
				"Hold":       e.Hold,
				"Receive":    func(ctx context.Context) error { _, err := e.Receive(ctx); return err },
				"Fetch":      func(ctx context.Context) error { _, err := e.Fetch(ctx, 1); return err },
				"NextPrompt": func(ctx context.Context) error { _, err := e.NextPrompt(ctx); return err },
				"Confirm":    func(ctx context.Context) error { return e.Confirm(ctx, nil) },
			} {
				if err := f(ctx); err != errThroughDoor {
					t.Errorf("%s: %v, want %v", call, err, errThroughDoor)
				}
			}
			if _, held := mashdoor.Of(h).OwnLease(ctx); held != takeName {
				t.Errorf("the lease is held: %t, want %t", held, takeName)
			}
		})
	}
}

// A failed open returns no handle: not an interface that holds a nil *Endpoint.
func TestDoorOpenThatFailsReturnsNoHandle(t *testing.T) {
	o := Options{Address: alice, Servers: []string{"tls://127.0.0.1:1"}, Credentials: "/nonexistent"}
	cfg, err := o.config()
	if err != nil {
		t.Fatal(err)
	}
	h, err := mashdoor.Open(within(t, 10*time.Second), mashdoor.Spec{Config: cfg})
	if err == nil || h != nil {
		t.Fatalf("handle %v, error %v; want no handle and an error", h, err)
	}
}
