package endpoint

import (
	"context"
	"errors"
	"fmt"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/bogworks/mash/internal/sap"
)

// PartialDirectoryError is a Reload that could not read every record.
type PartialDirectoryError struct {
	Failed, Total int
	err           error
}

func (e *PartialDirectoryError) Error() string {
	return fmt.Sprintf("mash: directory: %d of %d records could not be read", e.Failed, e.Total)
}

func (e *PartialDirectoryError) Unwrap() error { return e.err }

// PresenceWaitError is a Reload whose context ended while it waited for the answers to who is online: the directory
// was read, so it does not show a server that cannot be reached.
type PresenceWaitError struct{ Err error }

func (e *PresenceWaitError) Error() string {
	return "mash: waiting for who is online: " + e.Err.Error()
}

func (e *PresenceWaitError) Unwrap() error { return e.Err }

// CheckPrompt is the name rule's refusal of a prompt to arg, from this endpoint, else nil. It asks nothing of the server.
func (e *Endpoint) CheckPrompt(arg string) error {
	if err := e.checkSelf(pointPromptSender); err != nil {
		return err
	}
	return e.checkKey(pointPromptRecipient, sap.KeyOf(arg))
}

// Reload reads the directory again and then asks who is online, as Refresh does; Who has the result. It is for a
// client that stays open and does not Run.
func (e *Endpoint) Reload(ctx context.Context) error {
	if err := e.loadDirectory(ctx); err != nil {
		var p *partialLoadError
		if errors.As(err, &p) {
			return &PartialDirectoryError{Failed: p.failed, Total: p.total, err: err}
		}
		return err
	}
	err := e.Refresh(ctx)
	if end := ctx.Err(); end != nil && errors.Is(err, end) {
		return &PresenceWaitError{err}
	}
	return err
}

// LoadDirectory reads the whole directory, without asking who is online. A holder that does not Run calls it before it
// takes live prompts, which are admitted only from a sender in the directory; KeepName then keeps it current.
// Records that could not be read are logged, not an error: KeepName loads the whole directory again at its first tick.
func (e *Endpoint) LoadDirectory(ctx context.Context) error {
	err := e.loadDirectory(ctx)
	var p *partialLoadError
	if errors.As(err, &p) {
		e.log.Print(err)
		return nil
	}
	return err
}

// ReloadRecipient reads the directory record of a recipient again, so that a client that stays open does not judge an
// answer by a record that was replaced. It returns a *NoEndpointError when the directory has none, and the record held
// is then dropped. A key that the name rule refuses is not read.
func (e *Endpoint) ReloadRecipient(ctx context.Context, arg string) error {
	key := sap.KeyOf(arg)
	if !validDirectoryKey(key) || e.checkKey(pointPromptRecipient, key) != nil {
		return nil // DiscoverRecipient says why
	}
	var r recordResult
	gone := false
	open := e.readAgain([]string{key}, func(_ []string, seen uint64) []string {
		e.mu.RLock()
		was := e.dirRev[key]
		e.mu.RUnlock()
		r = e.fetchRecord(ctx, key)
		if gone = errors.Is(r.err, jetstream.ErrKeyNotFound) || errors.Is(r.err, jetstream.ErrKeyDeleted); gone {
			e.dropRecord(key, was, r.rev)
			return nil
		}
		return e.learnAfter(map[string]recordResult{key: r}, seen)
	})
	if gone {
		return &NoEndpointError{Name: sap.Display(key)}
	}
	if len(open) > 0 {
		return changedWhileRead(key)
	}
	if r.err != nil {
		return fmt.Errorf("mash: looking up %q: %w", sap.Display(key), r.err)
	}
	e.mu.RLock()
	held := e.dirRev[key]
	e.mu.RUnlock()
	if r.rev > 0 && r.rev < held {
		return e.rereadRecipient(ctx, key, held)
	}
	return nil
}

// rereadRecipient reads again a record that learn refused, being at a lower revision than prev, the one held. That is a
// late answer, or a directory that was restored or made again; a fresh read, the stream's current value (History 1),
// tells which. As in installDirectoryAt, it is installed only while the revision held is still prev. An error means
// that no current record could be established.
func (e *Endpoint) rereadRecipient(ctx context.Context, key string, prev uint64) error {
	r := e.readFresh(ctx, key)
	if hp := rereadHook.Load(); hp != nil {
		(*hp)()
	}
	if errors.Is(r.err, jetstream.ErrKeyNotFound) || errors.Is(r.err, jetstream.ErrKeyDeleted) {
		e.dropRecord(key, prev, r.rev)
		return &NoEndpointError{Name: sap.Display(key)}
	}
	e.mu.Lock()
	defer e.unlockAndWarn()
	e.warnBad(key, r)
	if r.err != nil {
		return fmt.Errorf("mash: looking up %q: %w", sap.Display(key), r.err)
	}
	if e.dirRev[key] == prev {
		e.learnRecord(key, r)
		return nil
	}
	if _, ok := e.dir[key]; ok && e.dirRev[key] >= r.rev {
		return nil // a concurrent read installed a record at least as new: it stays
	}
	return changedWhileRead(key)
}

func changedWhileRead(key string) error {
	return fmt.Errorf("mash: looking up %q: the directory record changed while it was read; try again", sap.Display(key))
}

// dropRecord forgets the record held for a key that a read found absent or deleted, unless a concurrent read has
// installed something since the revision held was was. rev is the delete marker's revision, 0 when there is none.
func (e *Endpoint) dropRecord(key string, was, rev uint64) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.dirRev[key] != was {
		return
	}
	if old, ok := e.dir[key]; ok && e.byUser[old.User] == key {
		delete(e.byUser, old.User)
	}
	delete(e.dir, key)
	delete(e.lastSeen, key)
	if rev > 0 {
		e.setDirRev(key, rev) // a read of the old record made before the delete is refused
	} else {
		delete(e.dirRev, key)
	}
}
