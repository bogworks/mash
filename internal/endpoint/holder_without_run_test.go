package endpoint

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestDropNameThenTakeName(t *testing.T) {
	f := newFixture(t, "a", "b")
	e := f.client(t, "a")
	ctx := context.Background()
	for range 2 {
		if err := e.TakeName(ctx); err != nil {
			t.Fatal(err)
		}
		wantHolds(t, f, e)
		if err := e.StartServiceAs(ctx, Agent{Name: "other-agent", Description: "d"}, nil); err != nil {
			t.Fatal(err)
		}
		serviceInfo(t, f)
		e.DropName()
		wantNameFree(t, f, "a")
		if !e.nc.IsConnected() || e.leaseKV != nil {
			t.Fatalf("connected %v, lease bucket %v", e.nc.IsConnected(), e.leaseKV)
		}
		if _, err := f.e.ConnAs(t, f.creds["b"], tkey("b")).Request("$SRV.INFO.agents", nil, time.Second); err == nil {
			t.Fatal("the service still answers")
		}
	}
}

func TestPromptRefusedWithoutAHandler(t *testing.T) {
	f := newFixture(t, "a", "b")
	a := f.client(t, "a")
	ctx := context.Background()
	if err := a.TakeName(ctx); err != nil {
		t.Fatal(err)
	}
	if err := a.LoadDirectory(ctx); err != nil {
		t.Fatal(err)
	}
	if err := a.StartServiceAs(ctx, Agent{Name: "other-agent", Description: "d"}, nil); err != nil {
		t.Fatal(err)
	}
	b := f.client(t, "b")
	inbox := secretInbox(b.nc)
	sub, err := b.nc.SubscribeSync(inbox)
	if err != nil {
		t.Fatal(err)
	}
	m, err := promptMsg(b.sid, b.key, mustSubj(taddr("a")).Prompt, inbox, "hello")
	if err != nil {
		t.Fatal(err)
	}
	if err := b.nc.PublishMsg(m); err != nil {
		t.Fatal(err)
	}
	// The first reply is the refusal: no ack comes before it.
	r, err := sub.NextMsg(10 * time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if code, desc := r.Header.Get("Nats-Service-Error-Code"), r.Header.Get("Nats-Service-Error"); code != "503" ||
		desc != "this program takes no prompts" || len(r.Data) != 0 {
		t.Fatalf("first reply %q %q %q", code, desc, r.Data)
	}
	if r, err = sub.NextMsg(10 * time.Second); err != nil || len(r.Data) != 0 || len(r.Header) != 0 {
		t.Fatalf("terminator: %v %v", r, err)
	}
}

func TestKeepNameEnds(t *testing.T) {
	f := newFixture(t, "a")
	e := f.client(t, "a")
	keep := func(ctx context.Context) <-chan error {
		if err := e.TakeName(context.Background()); err != nil {
			t.Fatal(err)
		}
		out := make(chan error, 1)
		go func() { out <- e.KeepName(ctx) }()
		return out
	}
	ended := func(out <-chan error) error {
		select {
		case err := <-out:
			return err
		case <-time.After(10 * time.Second):
			t.Fatal("KeepName did not end")
			return nil
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	out := keep(ctx)
	cancel()
	if err := ended(out); err != nil {
		t.Fatalf("with ctx: %v", err)
	}
	e.DropName()

	out = keep(context.Background())
	e.loseOwn(&LeaseLostError{Key: e.key})
	var lost *LeaseLostError
	if err := ended(out); !errors.As(err, &lost) {
		t.Fatalf("with a loss: %v", err)
	}
}
