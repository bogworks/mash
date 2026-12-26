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
	return e.Refresh(ctx)
}

// ReloadRecipient reads the directory record of a recipient again, so that a client that stays open does not judge an
// answer by a record that was replaced. It returns a *NoEndpointError when the directory has none. A key that the name
// rule refuses is not read.
func (e *Endpoint) ReloadRecipient(ctx context.Context, arg string) error {
	key := sap.KeyOf(arg)
	if !validDirectoryKey(key) || e.checkKey(pointPromptRecipient, key) != nil {
		return nil // DiscoverRecipient says why
	}
	r := e.fetchRecord(ctx, key)
	if errors.Is(r.err, jetstream.ErrKeyNotFound) || errors.Is(r.err, jetstream.ErrKeyDeleted) {
		return &NoEndpointError{Name: sap.Display(key)}
	}
	e.learn(map[string]recordResult{key: r})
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
		return &NoEndpointError{Name: sap.Display(key)}
	}
	e.mu.Lock()
	defer e.mu.Unlock()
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
	return fmt.Errorf("mash: looking up %q: the directory record changed while it was read; try again", sap.Display(key))
}
