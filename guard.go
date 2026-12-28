package mash

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"
)

// ownWords is how long a call has, after its context ended, to return with what it knows itself.
const ownWords = 250 * time.Millisecond

// beside runs call and waits for it until ctx ends, and ownWords longer; ok is false when it gave up. The NATS client
// holds its lock while it dials and shakes hands again, and a call that needs the lock does not see that ctx ended.
//
// An abandoned call goes on in its goroutine and its result is dropped, so it must touch nothing that its caller owns
// or that the Endpoint needs back before the call ends. It does not stay: one attempt to connect holds the lock for at
// most the client's connect timeout, and after that the call finds its context ended, or the client refuses what it
// writes. It can then wait once more for each further time that it takes the lock.
func beside[T any](ctx context.Context, call func() T) (result T, ok bool) {
	done := make(chan T, 1)
	go func() { done <- call() }()
	select {
	case r := <-done:
		return r, true
	case <-ctx.Done():
	}
	select {
	case r := <-done:
		return r, true
	case <-time.After(ownWords):
		return result, false
	}
}

// partial is the answer to an Ask as far as it has come. It takes no more once it was read, as an abandoned prompt can
// still get some.
type partial struct {
	mu    sync.Mutex
	text  strings.Builder
	taken bool
}

func (p *partial) Write(b []byte) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.taken {
		return 0, errors.New("mash: Ask has returned")
	}
	return p.text.Write(b)
}

func (p *partial) take() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.taken = true
	return p.text.String()
}
