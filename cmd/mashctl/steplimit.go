package main

import (
	"context"
	"fmt"
	"time"

	"github.com/bogworks/mash/internal/config"
)

// stepLimit gives the steps of one command a deadline each (admin_timeout, else 30 seconds). A key is cancelled on every
// server before the directory names the new one, and a deadline that passed between the two would leave the endpoint
// offline, so what a command read before that step must not use up the step's time.
type stepLimit struct {
	cfg  config.Config
	cur  context.Context
	stop []context.CancelFunc
}

func (l *stepLimit) timeout() time.Duration {
	if l.cfg.AdminTimeout > 0 {
		return l.cfg.AdminTimeout
	}
	return config.DefaultAdminTimeout
}

// next starts a step: the context it returns has the whole time. The earlier ones stay until close, because a lock taken
// in an earlier step may still use its context.
func (l *stepLimit) next() context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), l.timeout())
	l.cur, l.stop = ctx, append(l.stop, cancel)
	return ctx
}

func (l *stepLimit) close() {
	for _, f := range l.stop {
		f()
	}
}

// hint is again, the command that finishes the run, with a longer limit when the current step ran out of time.
func (l *stepLimit) hint(again string) (string, bool) {
	if l.cur == nil || l.cur.Err() != context.DeadlineExceeded {
		return again, false
	}
	return fmt.Sprintf("MASH_ADMIN_TIMEOUT=%s %s", 3*l.timeout(), again), true
}
