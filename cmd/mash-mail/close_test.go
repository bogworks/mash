package main

import (
	"context"
	"io"
	"log"
	"testing"
	"time"
)

// Ended while its terminal is blocked, mash-mail gives the mailbox back, though Run is stuck in a log line (#2468).
func TestCloseGivesTheMailboxBackWithStderrBlocked(t *testing.T) {
	r, w := io.Pipe() // nobody reads it: a write blocks, as on a terminal held up
	defer r.Close()
	released := make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	b := &box{ctx: ctx, cancel: cancel, ran: make(chan struct{}), release: func() { close(released) }}
	go func() {
		defer close(b.ran)
		log.New(w, "", 0).Print("delivery failed, will redeliver")
	}()
	closed := make(chan struct{})
	go func() { b.Close(); close(closed) }()
	select {
	case <-closed:
	case <-time.After(closeWait + 10*time.Second):
		t.Fatal("Close still waits for Run")
	}
	select {
	case <-released:
	default:
		t.Fatal("the mailbox was not given back")
	}
}
