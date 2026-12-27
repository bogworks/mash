package mash

import (
	"context"
	"errors"
	"io/fs"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/bogworks/mash/internal/endpoint"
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
			of := mashdoor.Of(h)
			if _, ok := any(of).(*endpoint.Endpoint); ok {
				t.Error("Of returns the core's own type")
			}
			if got, want := methodNames(reflect.TypeOf(of)), methodNames(reflect.TypeFor[mashdoor.Core]()); !slices.Equal(got, want) {
				t.Errorf("the methods of what Of returns: %q, want %q", got, want)
			}
			if _, held := of.OwnLease(ctx); held != takeName {
				t.Errorf("the lease is held: %t, want %t", held, takeName)
			}
		})
	}
}

func methodNames(t reflect.Type) []string {
	var names []string
	for i := range t.NumMethod() {
		names = append(names, t.Method(i).Name)
	}
	return names
}

// A failed open returns no handle: not an interface that holds a nil *Endpoint.
func TestDoorOpenThatFailsReturnsNoHandle(t *testing.T) {
	// The open reads the credentials file before it dials, so no server is needed.
	o := Options{Address: alice, Servers: []string{"tls://127.0.0.1:1"}, Credentials: filepath.Join(t.TempDir(), "creds")}
	cfg, err := o.config()
	if err != nil {
		t.Fatal(err)
	}
	h, err := mashdoor.Open(within(t, 10*time.Second), mashdoor.Spec{Config: cfg})
	if err == nil || h != nil {
		t.Fatalf("handle %v, error %v; want no handle and an error", h, err)
	}
	if !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("error %v; want that of the missing file", err)
	}
}
