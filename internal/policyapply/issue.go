package policyapply

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/bogworks/mash/internal/store"
)

// Purpose says why a credential was issued.
type Purpose string

// The purposes of an issue record entry.
const (
	PurposeIssue Purpose = "issue"
	PurposeProbe Purpose = "probe"
)

// IssueEntry is one credential in the issue record. Its shape follows ADR 0101 (REQ-018) so that record can be
// swapped in for MemIssueRecord.
type IssueEntry struct {
	Address   string
	PublicKey string
	Purpose   Purpose
	// Generation is the generation of the list set the credential was issued for.
	Generation uint64
	IssuedAt   time.Time
	Expires    time.Time
	RevokedAt  *time.Time
}

// IssueRecord is where every credential mash issues is written down.
type IssueRecord interface {
	// Add records an entry. A credential is recorded before it is handed out.
	Add(ctx context.Context, e IssueEntry) error
	// MarkRevoked notes that the credential with public key pub was revoked at at.
	MarkRevoked(ctx context.Context, pub string, at time.Time) error
	// ByAddress returns every entry for address, in the order they were added.
	ByAddress(ctx context.Context, address string) ([]IssueEntry, error)
}

// ErrUnknownKey is returned by MemIssueRecord.MarkRevoked for a key that was never added.
var ErrUnknownKey = errors.New("no issue record entry for that key")

// ErrRevokedKey is returned by Add for a public key that was already revoked: a later issue request for a revoked key
// is refused (AT-013).
var ErrRevokedKey = errors.New("that key was revoked and cannot be issued again")

// ErrDuplicateKey is returned by Add for a public key that is already in the record for another address. A reissue of
// an active key for the same address is a new revision, not a duplicate (ADR 0101).
var ErrDuplicateKey = errors.New("that key is already in the issue record")

// MemIssueRecord is an in-memory IssueRecord, safe for concurrent use.
type MemIssueRecord struct {
	mu      sync.Mutex
	entries []IssueEntry
}

// Add implements IssueRecord.
func (m *MemIssueRecord) Add(_ context.Context, e IssueEntry) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i, x := range m.entries {
		if x.PublicKey != e.PublicKey {
			continue
		}
		if x.RevokedAt != nil {
			return ErrRevokedKey
		}
		if x.Address != e.Address {
			return ErrDuplicateKey
		}
		// A revision cannot move an active key between the sender class and the probe class: that would hide an
		// active sender credential from the inventory.
		if store.PurposeClassChanged(string(x.Purpose), string(e.Purpose)) {
			return ErrDuplicateKey
		}
		// ADR 0101: a reissue of an active key for the same address is a new revision of its record, which replaces
		// the entry (the record holds the latest revision of each key). The entry keeps the greatest issue time of
		// the revisions, as the admin's full-history read does (ADR 0115): a revocation must cover the latest-dated JWT.
		maxAt := x.IssuedAt
		m.entries[i] = copyEntry(e)
		if maxAt.After(e.IssuedAt) {
			m.entries[i].IssuedAt = maxAt
		}
		return nil
	}
	m.entries = append(m.entries, copyEntry(e))
	return nil
}

// ByAddress implements IssueRecord.
func (m *MemIssueRecord) ByAddress(_ context.Context, address string) ([]IssueEntry, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []IssueEntry
	for _, e := range m.entries {
		if e.Address == address {
			out = append(out, copyEntry(e))
		}
	}
	return out, nil
}

// MarkRevoked implements IssueRecord. It marks every entry with that key; the first revocation time is kept.
func (m *MemIssueRecord) MarkRevoked(_ context.Context, pub string, at time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	found := false
	for i := range m.entries {
		if m.entries[i].PublicKey != pub {
			continue
		}
		found = true
		if m.entries[i].RevokedAt == nil {
			t := at
			m.entries[i].RevokedAt = &t
		}
	}
	if !found {
		return ErrUnknownKey
	}
	return nil
}

// All returns every entry, in the order they were added.
func (m *MemIssueRecord) All(context.Context) ([]IssueEntry, error) { return m.Entries(), nil }

// Entries returns a copy of the entries in the order they were added.
func (m *MemIssueRecord) Entries() []IssueEntry {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]IssueEntry, len(m.entries))
	for i, e := range m.entries {
		out[i] = copyEntry(e)
	}
	return out
}

func copyEntry(e IssueEntry) IssueEntry {
	if e.RevokedAt != nil {
		t := *e.RevokedAt
		e.RevokedAt = &t
	}
	return e
}

// Revoker revokes user keys on every server. It returns the account JWT it pushed: the one the servers hold once the
// revocation succeeded. When the push fails it still returns the JWT it tried to push (with the error), as it may have
// reached some servers; "" only when it built none.
type Revoker interface {
	Revoke(ctx context.Context, pubs []string) (accountJWT string, err error)
}

// MintedSource is anything that minted probe credentials and can say which keys.
type MintedSource interface {
	Minted() []string
}

// RecordUpdateError is the error RevokeProbes returns when the revocation succeeded on the servers but marking keys
// revoked in the issue record failed: the credentials are not live, only the record is behind.
type RecordUpdateError struct {
	// Keys is the public keys whose revocation could not be recorded, sorted.
	Keys []string
	// Err is the record failures, joined.
	Err error
}

func (e *RecordUpdateError) Error() string {
	return fmt.Sprintf("the probe credentials are revoked on the servers but the issue record could not be updated for %d key(s): %v", len(e.Keys), e.Err)
}

func (e *RecordUpdateError) Unwrap() error { return e.Err }

// RevokeProbes revokes the probe keys pubs (duplicates ignored) and, once the revocation succeeded, marks each in the
// record as revoked at now. Call it when the gate ends, pass or fail, with a context that outlives the gate's own.
// With no keys it does nothing. An error from the revoker is returned as is and nothing is marked;
// a failure to mark is a *RecordUpdateError, since the keys are then revoked.
func RevokeProbes(ctx context.Context, revoker Revoker, record IssueRecord, pubs []string, now time.Time) error {
	pubs = slices.Clone(pubs)
	sort.Strings(pubs)
	pubs = slices.Compact(pubs)
	if len(pubs) == 0 {
		return nil
	}
	if _, err := revoker.Revoke(ctx, pubs); err != nil {
		return err
	}
	var errs []error
	var failed []string
	for _, p := range pubs {
		if err := record.MarkRevoked(ctx, p, now); err != nil {
			errs = append(errs, err)
			failed = append(failed, p)
		}
	}
	if len(errs) == 0 {
		return nil
	}
	return &RecordUpdateError{Keys: failed, Err: errors.Join(errs...)}
}

// RevokeMinted is RevokeProbes for every key the sources minted. Use it in a defer around Run:
//
//	defer func() { err = errors.Join(err, RevokeMinted(ctx, rv, rec, time.Now(), prober, witnesses)) }()
func RevokeMinted(ctx context.Context, revoker Revoker, record IssueRecord, now time.Time, sources ...MintedSource) error {
	var pubs []string
	for _, s := range sources {
		if s != nil {
			pubs = append(pubs, s.Minted()...)
		}
	}
	return RevokeProbes(ctx, revoker, record, pubs, now)
}
