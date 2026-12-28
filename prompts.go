package mash

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/nats-io/nats.go"

	"github.com/bogworks/mash/internal/endpoint"
	"github.com/bogworks/mash/internal/namerule"
	"github.com/bogworks/mash/internal/sap"
)

const (
	// refuseWait bounds Close's refusing of the prompts that the program did not take.
	refuseWait = time.Second
	notTaken   = "this program ended before it took the prompt"
	unanswered = "this program ended before it answered the prompt"
	mayHave    = "the asker may or may not have the answer"
)

// promptQueue holds the live prompts until they are over.
type promptQueue struct {
	taking  sync.Once     // the first NextPrompt has the core hand the prompts over
	wake    chan struct{} // of capacity 1: something may wait
	mu      sync.Mutex    // guards waiting, taken and ended
	waiting []endpoint.PromptEvent
	taken   []endpoint.PromptEvent // returned by take, for Close to refuse
	ended   bool                   // the name is lost or the Endpoint closes: nothing more is taken
}

// over is whether the prompt was answered, refused or has timed out.
func over(p endpoint.PromptEvent) bool {
	select {
	case <-p.Done:
		return true
	default:
		return false
	}
}

func (q *promptQueue) signal() {
	select {
	case q.wake <- struct{}{}:
	default:
	}
}

// add is false once the queue has ended. It never blocks.
func (q *promptQueue) add(p endpoint.PromptEvent) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.ended {
		return false
	}
	// Those that are over go here, so that the queue does not grow while the program does not ask.
	q.taken = slices.DeleteFunc(q.taken, over)
	q.waiting = append(slices.DeleteFunc(q.waiting, over), p)
	q.signal()
	return true
}

// take removes and returns the oldest prompt that is not over, and wakes the next caller when more wait.
func (q *promptQueue) take(ctx context.Context) (endpoint.PromptEvent, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if ctx.Err() != nil { // it can end during the wait for the lock, and a call that has ended takes nothing
		return endpoint.PromptEvent{}, false
	}
	q.waiting = slices.DeleteFunc(q.waiting, over)
	if len(q.waiting) == 0 {
		return endpoint.PromptEvent{}, false
	}
	p := q.waiting[0]
	q.waiting = slices.Delete(q.waiting, 0, 1)
	q.taken = append(slices.DeleteFunc(q.taken, over), p)
	if len(q.waiting) > 0 {
		q.signal()
	}
	return p, true
}

// passOn wakes another caller when something waits: for one that leaves and may have taken the wake with it.
func (q *promptQueue) passOn() {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.waiting) > 0 {
		q.signal()
	}
}

// end stops the taking and returns what waited, for the caller to refuse.
func (q *promptQueue) end() []endpoint.PromptEvent {
	q.mu.Lock()
	defer q.mu.Unlock()
	left := q.waiting
	q.waiting, q.ended = nil, true
	return left
}

// unansweredTaken is what take has returned and is not over.
func (q *promptQueue) unansweredTaken() []endpoint.PromptEvent {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.taken = slices.DeleteFunc(q.taken, over)
	return slices.Clone(q.taken)
}

// queuePrompt gets each prompt from the core, on the subscription's goroutine.
func (e *Endpoint) queuePrompt(p endpoint.PromptEvent) {
	if !e.prompts.add(p) {
		e.ep.RefusePrompt(p.RequestID, notTaken)
	}
}

func (e *Endpoint) refusePrompts(prompts []endpoint.PromptEvent, why string) {
	for _, p := range prompts {
		e.ep.RefusePrompt(p.RequestID, why)
	}
}

func (e *Endpoint) nextPrompt(ctx context.Context) (*Prompt, error) {
	if err := e.holding(); err != nil { // says closed first
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("mash: the context had ended before NextPrompt started: %w", err)
	}
	e.holdMu.Lock()
	kept := e.kept
	e.holdMu.Unlock()
	q := &e.prompts
	q.taking.Do(func() { e.ep.TakePrompts(e.queuePrompt) })
	for {
		if err := e.holding(); err != nil {
			return nil, err
		}
		if ctx.Err() != nil {
			q.passOn()
			return nil, e.receiveError(ctx, ctx, nil, "NextPrompt waited for a prompt")
		}
		if p, ok := q.take(ctx); ok {
			return &Prompt{From: sap.Display(p.From), Trust: Trust(p.Trust), Text: p.Text, ep: e, id: p.RequestID,
				done: p.Done}, nil
		}
		select {
		case <-q.wake:
		case <-ctx.Done():
		case <-e.life.Done():
		case <-kept:
		}
	}
}

func (p *Prompt) answer(ctx context.Context, text string) error {
	if p == nil || p.ep == nil {
		return errors.New("mash: this Prompt is not one that NextPrompt returned")
	}
	e := p.ep
	if e.closed.Load() {
		return errClosed
	}
	if !utf8.ValidString(text) { // JSON would change it without saying so
		return errors.New("mash: the answer is not valid UTF-8 text, so nothing was sent and Answer can be called again")
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("mash: the context had ended before Answer started, so nothing was sent and Answer can be "+
			"called again: %w", err)
	}
	// A prompt that is over gets the final error, also while the connection is down.
	select {
	case <-p.done:
		return e.answerError(ctx, ctx, &endpoint.NoOpenPromptError{RequestID: p.id})
	default:
	}
	// While the connection is down nothing can be sent. The core is not asked: it could wait for the NATS client.
	if e.ep.Down() {
		return e.answerError(ctx, ctx, endpoint.ErrAnswerNotSent)
	}
	caller := ctx
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, e.callTimeout)
		defer cancel()
	}
	// Close ends it too.
	act, cancel := context.WithCancel(ctx)
	defer cancel()
	defer context.AfterFunc(e.life, cancel)()
	// The call and this wait for it each try to take it first: then the other knows that it was.
	var taken atomic.Bool
	err, ok := beside(act, func() error {
		if e.beforeAnswer != nil {
			e.beforeAnswer()
		}
		err := e.ep.AnswerPromptUnless(act, p.id, text, &taken)
		if e.afterAnswer != nil {
			e.afterAnswer()
		}
		return err
	})
	switch {
	case ok && err == nil:
		return nil
	case !ok && taken.CompareAndSwap(false, true): // it can no longer publish
		err = fmt.Errorf("%w: %w", endpoint.ErrAnswerNotSent, act.Err())
	}
	return e.answerError(caller, ctx, err)
}

// answerError words why Answer failed; err is nil when the wait was given up. caller is the context as it was given,
// ctx the one with the call's time limit. From that limit only an error that says that nothing was sent gets
// ErrUnreachable.
func (e *Endpoint) answerError(caller, ctx context.Context, err error) error {
	var large *endpoint.AnswerTooLargeError
	var gone *endpoint.NoOpenPromptError
	var refused *namerule.Refusal
	switch {
	case errors.As(err, &large):
		return &apiError{text: fmt.Sprintf("mash: the answer is too long: it is %d bytes as it is sent and the server "+
			"takes at most %d; send a shorter one", large.Size, large.Limit), kind: ErrTooLarge, cause: err}
	case errors.As(err, &gone) && e.closed.Load(): // Close refused it first
		return errClosed
	case errors.As(err, &gone):
		return &apiError{text: "mash: this prompt was answered already, or nobody answered it within 10 minutes",
			cause: err}
	case errors.As(err, &refused):
		return apiErr(err)
	case errors.Is(err, nats.ErrPermissionViolation):
		return &apiError{text: "mash: the server does not allow this endpoint to publish to the asker, so the asker does " +
			"not have the answer; ask the administrator what the endpoint may do", kind: ErrNotAllowed, cause: err}
	case e.closed.Load() && errors.Is(err, endpoint.ErrAnswerNotSent):
		return errClosed
	case e.closed.Load():
		return fmt.Errorf("%w; %s", errClosed, mayHave)
	case errors.Is(err, endpoint.ErrAnswerNotSent):
		if end := ctx.Err(); end != nil && errors.Is(err, end) {
			out := &apiError{text: "mash: the context ended before the answer was sent, so nothing was sent and Answer " +
				"can be called again: " + end.Error(), cause: err}
			if e.ep.Down() {
				down := downError(e.ep.Disconnected())
				out.text, out.kind = out.text+"; the connection is down: "+said(down), downKind(caller, down)
			}
			return ownLimit(caller, ctx, out)
		}
		down := downError(e.ep.Disconnected())
		cause := err
		if end := ctx.Err(); end != nil {
			cause = errors.Join(err, end)
		}
		return ownLimit(caller, ctx, &apiError{text: "mash: nothing was sent and Answer can be called again; " +
			"the connection is down: " + said(down), kind: downKind(caller, down), cause: cause})
	case errors.Is(err, endpoint.ErrAnswerUnknown):
		return &apiError{text: "mash: the answer was sent, but it is not known whether the server let it through; " +
			mayHave, cause: err}
	}
	var down error
	if e.ep.Down() {
		down = downError(e.ep.Disconnected())
	}
	if end := ctx.Err(); end != nil {
		out := &apiError{text: "mash: the context ended while Answer sent the answer; " + mayHave + ": " + end.Error(),
			cause: end}
		if down != nil {
			out.text += "; the connection is down: " + said(down)
			if !errors.Is(down, ErrUnreachable) { // the answer may have arrived: only a remedy is kept
				out.kind = down
			}
		}
		return out
	}
	if down != nil {
		return &apiError{text: "mash: the connection is down; " + mayHave + ": " + said(down), kind: down, cause: err}
	}
	return &apiError{text: "mash: " + cannotReach + ": the connection was lost while Answer sent the answer; " + mayHave,
		kind: ErrUnreachable, cause: err}
}
