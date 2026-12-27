// Package enroll signs the user credential of an endpoint from a PUBLIC key the endpoint made, so no private key
// reaches the central host, and records the endpoint (issue record, directory record, inbox). The same-host path makes
// the key itself and returns the seed for the caller to write 0600.
//
// Create orders its writes so that a run that is killed part-way is finished by running it again (NFR-001): sign,
// issue record, then the directory record and inbox last.
package enroll

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/nats-io/jwt/v2"
	"github.com/nats-io/nkeys"

	"github.com/bogworks/mash/internal/admin"
	"github.com/bogworks/mash/internal/mint"
	"github.com/bogworks/mash/internal/sap"
	"github.com/bogworks/mash/internal/store"
)

// Deps are what enrollment needs.
type Deps struct {
	Keys    mint.Keys
	Admin   *admin.Admin
	Account string // account public key
	// Revoke revokes one user key on every server, under the address's name lock l, which it checks again right before
	// the push (ADR 0058). Reissue requires it.
	Revoke func(ctx context.Context, l admin.NameLock, userPub string) error
	// Generation, when non-nil, returns the generation of the policy in force; it is stamped on every issue record
	// this package writes. An error from it fails the issue before anything is recorded. Nil records generation 0.
	// A caller that reads the generation once up front passes a closure over that value, so this package never reads
	// the ledger. A rerun of a killed create stamps the generation in force at the rerun, not at the first run.
	Generation func(ctx context.Context) (int, error)
	// Scoped, when non-nil, returns the endpoint's scoped account-signing key; the user credential is then signed with
	// it (mint.SignScopedUser, for Account) and not with the legacy signer. The caller owns the key and wipes it.
	// A generation above 0 is stamped only on a credential signed this way: with Scoped nil the stamp is 0 whatever
	// Generation returns (#2524).
	Scoped func(ctx context.Context) (nkeys.KeyPair, error)
	// IssuedAfter, when non-zero, is the time the signed credential must be issued later than (IssuedLater): the server
	// refuses a user JWT issued at or before the revocation of its key. A credential that is not later is refused with
	// CodeClockBehind before the issue record is written.
	IssuedAfter time.Time
	// RevokeRecording, when non-nil, is what Reissue calls in place of Revoke, for a revocation that can refuse before
	// it changes anything. It runs under the address's name lock l, as Revoke does. It calls record as its last step
	// before the change and changes nothing when record fails, so that a refusal leaves no issue record (#2877) and a
	// key that cannot be recorded revokes nothing. When it has nothing to change it need not call record.
	RevokeRecording func(ctx context.Context, l admin.NameLock, userPub string, record func(context.Context) error) error
}

// IssuedLater reports whether a credential with the issue time iat is later than after, compared in unix seconds.
// Every iat is later than the zero time.
func IssuedLater(iat int64, after time.Time) bool { return after.IsZero() || iat > after.Unix() }

// ClockBehind is the refusal of a credential of publicKey with the issue time iat that is not later than after, the
// latest revocation of the key, or nil. A dry run asks it with the time now, as nothing is signed.
func ClockBehind(publicKey string, iat int64, after time.Time) *Refusal {
	if IssuedLater(iat, after) {
		return nil
	}
	return &Refusal{Code: CodeClockBehind, Msg: fmt.Sprintf("this machine's clock is behind the revocation of the key %s..., so the server would refuse a credential signed now; correct the clock, then run the same command again", short(publicKey))}
}

// The refusal codes. When several apply, Create reports the first of: CodePublicKeyInvalid, CodeKeyRetired,
// CodeAddressTaken, CodeClockBehind, CodeKeyUnknown, CodePublicKeyIssued, CodeKeyRevoked.
const (
	CodePublicKeyInvalid = "public_key_invalid"
	CodeKeyRetired       = "key_retired"
	CodeAddressTaken     = "address_taken"
	CodePublicKeyIssued  = "public_key_issued"
	CodeKeyRevoked       = "key_revoked"
	CodeClockBehind      = "clock_behind"
	CodeKeyUnknown       = "public_key_unknown" // nobody can tell whether it was used before
)

// AfterIssueHook is a test seam: Create calls it after the issue record is written and before the directory record
// is, the window in which a killed run leaves a signed, recorded key with no endpoint. A test sets it to stop the run
// there (by panicking, in-process) and then runs Create again to see it complete. Nil in production; nothing in a
// shipped binary sets it.
var AfterIssueHook func()

// Refusal is a refusal a caller reports by its Code (the Code constants).
type Refusal struct{ Code, Msg string }

func (r *Refusal) Error() string { return r.Msg }

// Request is one enrollment. PublicKey "" is the same-host path: enroll makes the key.
type Request struct {
	Addr      sap.Address
	PublicKey string
	Note      string
	Meta      admin.Meta
}

// Result is what enrollment made. Seed is set only on the same-host path: it is a secret, callers write it 0600 and
// never print it.
type Result struct {
	Addr      sap.Address
	PublicKey string
	JWT       string
	Seed      []byte
	Reissued  bool
}

func invalidKey() *Refusal {
	return &Refusal{Code: CodePublicKeyInvalid, Msg: "the public key is not a NATS user public key (U, then 55 base32 characters)"}
}

// SignUser signs the user credential of addr for publicKey. It accepts only a user public key, never a seed or an
// account or operator key.
func (d Deps) SignUser(addr sap.Address, publicKey string) (string, error) {
	if !nkeys.IsValidPublicUserKey(publicKey) {
		return "", invalidKey()
	}
	if err := addr.Validate(); err != nil {
		return "", fmt.Errorf("enroll: %w", err)
	}
	tok, _, err := mint.SignUser(d.Keys, addr, publicKey)
	return tok, err
}

// sign is SignUser that also checks the signing account is Deps.Account, before anything is written.
// With Deps.Scoped set it signs a scoped user with that key instead.
func (d Deps) sign(ctx context.Context, addr sap.Address, publicKey string) (string, error) {
	if !nkeys.IsValidPublicUserKey(publicKey) {
		return "", invalidKey()
	}
	if err := addr.Validate(); err != nil {
		return "", fmt.Errorf("enroll: %w", err)
	}
	if d.Scoped != nil {
		kp, err := d.Scoped(ctx)
		if err != nil {
			return "", fmt.Errorf("enroll: the scoped signing key: %w", err)
		}
		return mint.SignScopedUser(kp, d.Account, addr.String(), publicKey)
	}
	tok, acct, err := mint.SignUser(d.Keys, addr, publicKey)
	if err != nil {
		return "", err
	}
	if acct != d.Account {
		return "", errors.New("enroll: Deps.Account is not the account that signs")
	}
	return tok, nil
}

// key returns the key to use: the given public key, or a fresh one with its seed (same-host).
func key(publicKey string) (pub string, seed []byte, err error) {
	if publicKey != "" {
		if !nkeys.IsValidPublicUserKey(publicKey) {
			return "", nil, invalidKey()
		}
		return publicKey, nil, nil
	}
	kp, err := nkeys.CreateUser()
	if err != nil {
		return "", nil, fmt.Errorf("enroll: make user key: %w", err)
	}
	defer kp.Wipe()
	if pub, err = kp.PublicKey(); err != nil {
		return "", nil, err
	}
	s, err := kp.Seed()
	if err != nil {
		return "", nil, errors.New("enroll: user seed unavailable")
	}
	return pub, append([]byte(nil), s...), nil
}

func short(k string) string { return fmt.Sprintf("%.8s", k) }

// KeyUnknownMsg is the text of the refusal CodeKeyUnknown.
func KeyUnknownMsg(publicKey string) string {
	return fmt.Sprintf("the public key %s... may have been used or revoked before: its issue record is full of entries that are not signed; make a new key", short(publicKey))
}

// record writes the issue record of publicKey for addr and maps its refusals. tok is the JWT just signed for the key:
// its iat is the issue time recorded, so that a revocation dated at it is never taken as older than the credential. own: it is the
// endpoint's key already.
func (d Deps) record(ctx context.Context, addr sap.Address, publicKey, purpose, tok string, own bool) error {
	uc, err := jwt.DecodeUserClaims(tok)
	if err != nil || uc.IssuedAt <= 0 {
		return errors.New("enroll: the signed credential has no readable issue time; no issue record was written")
	}
	if r := ClockBehind(publicKey, uc.IssuedAt, d.IssuedAfter); r != nil {
		return r
	}
	gen := 0
	if d.Generation != nil {
		g, gerr := d.Generation(ctx)
		if gerr != nil {
			return fmt.Errorf("enroll: read the generation of the policy in force: %w", gerr)
		}
		gen = g
	}
	if d.Scoped == nil {
		gen = 0 // not signed through a policy, so the credential carries no generation (#2524)
	}
	write := d.Admin.RecordIssuedGiven
	if own {
		write = d.Admin.RecordIssuedChecked
	}
	err = write(ctx, store.Issued{PublicKey: publicKey, Address: addr.Flat(), Owner: addr.Owner,
		Kind: store.IssuedEndpoint, Tags: []string{}, Generation: gen, Purpose: purpose,
		IssuedAt: time.Unix(uc.IssuedAt, 0).UTC().Format(time.RFC3339)})
	switch {
	case err == nil:
		return nil
	case errors.Is(err, store.ErrKeyBoundElsewhere):
		return &Refusal{Code: CodePublicKeyIssued, Msg: fmt.Sprintf("the public key %s... was already issued to another address", short(publicKey))}
	case errors.Is(err, store.ErrKeyHistoryFull):
		return &Refusal{Code: CodeKeyUnknown, Msg: KeyUnknownMsg(publicKey)}
	case errors.Is(err, store.ErrKeyRevoked):
		return &Refusal{Code: CodeKeyRevoked, Msg: fmt.Sprintf("the public key %s... has been revoked; make a new key", short(publicKey))}
	}
	return err
}

func addressTaken(a sap.Address) *Refusal {
	return &Refusal{Code: CodeAddressTaken, Msg: fmt.Sprintf("endpoint %s already exists; use reissue to give it a new key", a)}
}

// checkAddress reports whether addr already has a record naming pub (a rerun of this Create), and refuses with
// address_taken when the record names another key.
func (d Deps) checkAddress(ctx context.Context, addr sap.Address, pub string) (exists bool, err error) {
	switch user, _, err := d.Admin.UserOf(ctx, addr); {
	case errors.Is(err, admin.ErrNoRecord):
		return false, nil
	case err != nil:
		return false, err
	case user != pub:
		return false, addressTaken(addr)
	}
	return true, nil
}

// Precheck makes, without writing anything, the refusals Create makes before it signs: a retired address, an address
// that names another key, then a public key that is revoked or issued to another address (in the order Create and the
// issue record write give them). publicKey is the key the endpoint will use; it is required. A caller that must write
// something else first (an account record) calls it before that write. It returns a *Refusal, an *admin.NoRoomError
// when the key's issue record has no room for another entry, or another error when a read failed.
func Precheck(ctx context.Context, d Deps, addr sap.Address, publicKey string) error {
	if err := addr.Validate(); err != nil {
		return fmt.Errorf("enroll: %w", err)
	}
	if !nkeys.IsValidPublicUserKey(publicKey) {
		return invalidKey()
	}
	burned, err := d.Admin.IsBurned(ctx, addr)
	if err != nil {
		return err
	}
	if burned {
		return &Refusal{Code: CodeKeyRetired, Msg: fmt.Sprintf("endpoint %s was retired and its address is never reassigned", addr)}
	}
	if _, err := d.checkAddress(ctx, addr, publicKey); err != nil {
		return err
	}
	rec, found, err := d.Admin.IssuedByKey(ctx, publicKey)
	if err != nil || !found {
		return err
	}
	switch {
	case rec.RevokedAt != "":
		return &Refusal{Code: CodeKeyRevoked, Msg: fmt.Sprintf("the public key %s... has been revoked; make a new key", short(publicKey))}
	case rec.Address != addr.Flat():
		return &Refusal{Code: CodePublicKeyIssued, Msg: fmt.Sprintf("the public key %s... was already issued to another address", short(publicKey))}
	}
	return d.Admin.CheckIssuedRoom(ctx, publicKey)
}

// Create enrolls the endpoint at r.Addr. A run that stopped part-way is finished by running it again with the same
// public key; the JWT is signed again. The same-host path makes a new key on every run, so a rerun after a kill leaves
// the earlier key's issue record unused (and unrevoked until retire).
func Create(ctx context.Context, d Deps, r Request) (Result, error) {
	if err := r.Addr.Validate(); err != nil {
		return Result{}, fmt.Errorf("enroll: %w", err)
	}
	pub, seed, err := key(r.PublicKey)
	if err != nil {
		return Result{}, err
	}
	fail := func(err error) (Result, error) { clear(seed); return Result{}, err }
	burned, err := d.Admin.IsBurned(ctx, r.Addr)
	if err != nil {
		return fail(err)
	}
	if burned {
		return fail(&Refusal{Code: CodeKeyRetired, Msg: fmt.Sprintf("endpoint %s was retired and its address is never reassigned", r.Addr)})
	}
	// An address that already has a record is refused before anything is written, so the key is not bound to it.
	if _, err := d.checkAddress(ctx, r.Addr, pub); err != nil {
		return fail(err)
	}
	tok, err := d.sign(ctx, r.Addr, pub)
	if err != nil {
		return fail(err)
	}
	// Looked at again just before the issue record is written (the sign above takes time), so the window in which a
	// concurrent Create of the same address can win unseen is only the gap to Provision's own check under the lock.
	exists, err := d.checkAddress(ctx, r.Addr, pub)
	if err != nil {
		return fail(err)
	}
	if err := d.record(ctx, r.Addr, pub, store.PurposeIssue, tok, exists); err != nil {
		return fail(err)
	}
	if AfterIssueHook != nil {
		AfterIssueHook()
	}
	if !exists {
		_, err := d.Admin.Provision(ctx, r.Addr, pub, d.Account, r.Note, r.Meta)
		if errors.Is(err, admin.ErrLockLost) {
			// The name lock was lost to another admin (clocks apart by more than the lock allows): one more attempt, which
			// finds the winner's record and so reports address_taken instead of asking the caller to try again.
			select {
			case <-ctx.Done():
			case <-time.After(200 * time.Millisecond):
			}
			_, err = d.Admin.Provision(ctx, r.Addr, pub, d.Account, r.Note, r.Meta)
		}
		if err != nil {
			// Lost the race for the address: whether Provision found the record (ErrAlreadyProvisioned) or lost its name
			// lock to the winner (clocks apart by more than the lock allows), the address now names another key.
			if user, _, uerr := d.Admin.UserOf(ctx, r.Addr); uerr == nil {
				switch {
				case user != pub:
					return fail(addressTaken(r.Addr))
				case errors.Is(err, admin.ErrAlreadyProvisioned):
					return Result{Addr: r.Addr, PublicKey: pub, JWT: tok, Seed: seed}, nil // a rerun's own record
				}
			}
			return fail(err)
		}
	}
	return Result{Addr: r.Addr, PublicKey: pub, JWT: tok, Seed: seed}, nil
}

// Reissue gives the existing endpoint at addr a new key (publicKey, or one made here when ""): the old key stays valid
// until the directory record names the new one, then it is revoked. d.Revoke is required. The whole sequence runs under
// the address's name lock. A killed run is finished by running it again; if the kill came after the record changed,
// the old key is no longer known to a rerun that names the new key, so rerun without a key (a further key is made and
// the then-current one is revoked) or retire the endpoint.
func Reissue(ctx context.Context, d Deps, addr sap.Address, publicKey string) (Result, error) {
	if d.Revoke == nil {
		return Result{}, errors.New("enroll: Deps.Revoke is required to reissue")
	}
	if err := addr.Validate(); err != nil {
		return Result{}, fmt.Errorf("enroll: %w", err)
	}
	pub, seed, err := key(publicKey)
	if err != nil {
		return Result{}, err
	}
	fail := func(err error) (Result, error) { clear(seed); return Result{}, err }
	burned, err := d.Admin.IsBurned(ctx, addr)
	if err != nil {
		return fail(err)
	}
	if burned {
		return fail(&Refusal{Code: CodeKeyRetired, Msg: fmt.Sprintf("endpoint %s was retired and its address is never reassigned", addr)})
	}
	var tok string
	err = d.Admin.WithNameLock(ctx, addr, func(ctx context.Context, l admin.NameLock) error {
		old, _, err := d.Admin.UserOfLocked(ctx, l, addr)
		if errors.Is(err, admin.ErrNoRecord) {
			return fmt.Errorf("enroll: endpoint %s does not exist", addr)
		}
		if err != nil {
			return err
		}
		if tok, err = d.sign(ctx, addr, pub); err != nil {
			return err
		}
		recorded := false
		record := func(ctx context.Context) error {
			if recorded { // a write tried again: one record a run
				return nil
			}
			err := d.record(ctx, addr, pub, store.PurposeRotation, tok, old == pub)
			recorded = err == nil
			return err
		}
		if d.RevokeRecording == nil {
			if err := record(ctx); err != nil {
				return err
			}
		}
		// The old key is revoked before the directory record moves to the new one: a run killed between the two leaves
		// the old key revoked and the record on it, and running the same command again moves the record (revoking again
		// is safe). The other order would leave the old key valid with nothing that names it.
		if old != pub {
			var err error
			if d.RevokeRecording != nil {
				err = d.RevokeRecording(ctx, l, old, record)
			} else {
				err = d.Revoke(ctx, l, old)
			}
			if errors.Is(err, admin.ErrLockLost) { // the directory may name another key by now
				return fmt.Errorf("enroll: this run did not cancel the old key %s...: %w", short(old), err)
			}
			if err != nil && errors.Is(context.Cause(ctx), admin.ErrLockLost) { // it may name another here too
				return fmt.Errorf("enroll: this run could not confirm that the old key %s... is cancelled: %w", short(old), err)
			}
			if err != nil {
				return fmt.Errorf("enroll: this run could not confirm that the old key %s... is cancelled; the directory still names it: %w", short(old), err)
			}
			if err := d.Admin.MarkRevoked(ctx, old, time.Now()); err != nil && !errors.Is(err, admin.ErrNotRecorded) {
				return err
			}
		}
		if !recorded { // nothing had to be revoked
			if err := record(ctx); err != nil {
				return err
			}
		}
		_, err = d.Admin.SetUserLocked(ctx, l, addr, d.Account, old, pub)
		return err
	})
	if err != nil {
		return fail(err)
	}
	return Result{Addr: addr, PublicKey: pub, JWT: tok, Seed: seed, Reissued: true}, nil
}
