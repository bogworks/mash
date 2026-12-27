package main

import (
	"context"
	"testing"
	"time"

	"github.com/bogworks/mash/internal/config"
	"github.com/bogworks/mash/internal/endpoint"
)

// notesAt is what status would note for endpoint as at the time now.
func notesAt(t *testing.T, w *world, as string, now time.Time) endpoint.Notes {
	t.Helper()
	env := envFrom(w.env[as])
	cfg, err := config.Load(config.LookupFromFunc(env), env("HOME"))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), testWait)
	defer cancel()
	ep, err := endpoint.OpenClientWith(ctx, cfg, endpoint.ClientOptions{Lease: true})
	if err != nil {
		t.Fatal(err)
	}
	defer ep.Close()
	return ep.StatusNotes(ctx, now)
}
