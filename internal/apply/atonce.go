package apply

import (
	"context"
	"sync"
)

// AtOnce returns a Resolver for one read of an account record: its first AppliedAll or LookupAll starts both reads,
// at the same time, and every later one returns what they read. LookupAll always collects over the full window,
// whatever expect says. A caller takes a new one for each read, and asks it for one account.
func AtOnce(r Resolver) Resolver {
	return &atOnce{Resolver: r, appliedDone: make(chan struct{}), storedDone: make(chan struct{})}
}

type atOnce struct {
	Resolver
	once                    sync.Once
	appliedDone, storedDone chan struct{}

	applied    map[string]Applied
	appliedErr error
	stored     []string
	storedErr  error
}

func (a *atOnce) start(ctx context.Context, account string) {
	a.once.Do(func() {
		go func() {
			defer close(a.appliedDone)
			a.applied, a.appliedErr = a.Resolver.AppliedAll(ctx, account)
		}()
		go func() {
			defer close(a.storedDone)
			a.stored, a.storedErr = a.Resolver.LookupAll(ctx, account, LookupFullWindow)
		}()
	})
}

// AppliedAll implements Resolver. It does not wait for the stored copies.
func (a *atOnce) AppliedAll(ctx context.Context, account string) (map[string]Applied, error) {
	a.start(ctx, account)
	<-a.appliedDone
	return a.applied, a.appliedErr
}

// LookupAll implements Resolver.
func (a *atOnce) LookupAll(ctx context.Context, account string, _ int) ([]string, error) {
	a.start(ctx, account)
	<-a.storedDone
	return a.stored, a.storedErr
}
