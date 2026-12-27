// Package credswap checks and swaps in a new credential for the same endpoint key.
//
// A renewal (`mashctl endpoint renew`) gives an endpoint a new user JWT for the public key it already has (ADR 0218). The credential
// carries no secret, so it can travel as mail. The endpoint keeps its seed. Before the endpoint replaces its creds file
// it runs Check, and a failed check replaces nothing. Swap does both under one read of the file. Nothing here needs a
// policy file or a server.
package credswap

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/nats-io/jwt/v2"
	"github.com/nats-io/nkeys"

	"github.com/bogworks/mash/internal/config"
	"github.com/bogworks/mash/internal/policy"
)

// Each sentinel names one failed check. Check wraps one, so errors.Is tells which.
var (
	// ErrSeedDelivered marks a delivery that holds a seed. Only a JWT may be delivered.
	ErrSeedDelivered = errors.New("the delivery holds a seed; only a user JWT may be delivered")
	// ErrTooLarge marks a JWT longer than mash allows a user JWT to be.
	ErrTooLarge = errors.New("the JWT is larger than mash allows a user JWT to be")
	// ErrNotJWT marks a delivery that is not a user JWT.
	ErrNotJWT = errors.New("the delivery is not a user JWT")
	// ErrBadSignature marks a JWT whose signature or issuer is not valid.
	ErrBadSignature = errors.New("the JWT's signature or issuer is not valid")
	// ErrWrongSigner marks a JWT signed by a key the endpoint has no local reason to trust.
	ErrWrongSigner = errors.New("the JWT is not signed by this endpoint's account key or the key that signed its current credential")
	// ErrNotValidNow marks a JWT that is expired or not yet valid.
	ErrNotValidNow = errors.New("the JWT is expired or not yet valid")
	// ErrIssuedInFuture marks a JWT whose issued-at is later than now plus clockSkew.
	ErrIssuedInFuture = errors.New("the JWT is issued in the future")
	// ErrLockTimeout marks a creds file whose lock another writer held for too long.
	ErrLockTimeout = errors.New("the creds file is locked by another writer")
	// ErrWrongAccount marks a JWT for another account than the current credential's.
	ErrWrongAccount = errors.New("the JWT is for a different account")
	// ErrWrongName marks a JWT not named for the endpoint's address.
	ErrWrongName = errors.New("the JWT is not named for this endpoint's address")
	// ErrWrongKey marks a JWT for another public key than the seed in the creds file.
	ErrWrongKey = errors.New("the JWT is for a different key than this endpoint's seed")
	// ErrBearerToken marks a user JWT that is a bearer token.
	ErrBearerToken = errors.New("the JWT is a bearer token, which signs in without the seed")
	// ErrNotNewer marks a JWT not issued strictly later than the current credential.
	ErrNotNewer = errors.New("the JWT was not issued later than the current credential")
	// ErrCurrentCreds marks a current creds file that is not a user JWT with its seed.
	ErrCurrentCreds = errors.New("the current creds file is not a user JWT with its seed")
	// ErrChanged marks a creds file that changed while the swap was being made.
	ErrChanged = errors.New("the creds file changed during the swap")
)

// Want is what the receiver knows about itself.
type Want struct {
	// Address is the endpoint's dotted address, owner.group.name. The delivered JWT is named exactly that.
	Address string
}

// seedRE finds a bare user seed in a delivery.
var seedRE = regexp.MustCompile(`\bSU[A-Z2-7]{50,}`)

// clockSkew is how far ahead of this endpoint's clock a delivered JWT's issued-at may be. The JWT is signed on the
// operator's host, whose clock may run slightly ahead of the endpoint's. A larger iat is refused: once swapped in, it
// would make every ordinary later credential fail the strictly-newer check until that date.
var clockSkew = 5 * time.Minute

// lockWait is how long Swap waits for the lock beside the creds file.
var lockWait = 10 * time.Second

// lockFile takes an exclusive advisory lock on "<path>.lock", which is created 0600 if missing and never removed. It
// polls without blocking, so a stuck holder costs lockWait and no more, and less when ctx is done first: the wait ends
// then with the same ErrLockTimeout, a transient failure. It returns the locked file and the func that releases the lock.
func lockFile(ctx context.Context, path string) (*os.File, func(), error) {
	f, err := os.OpenFile(path+".lock", os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, nil, fmt.Errorf("credswap: %w", err)
	}
	deadline := time.Now().Add(lockWait)
	for {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return f, func() { _ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN); f.Close() }, nil
		}
		if err != syscall.EWOULDBLOCK && err != syscall.EINTR {
			f.Close()
			return nil, nil, fmt.Errorf("credswap: %w", err)
		}
		if time.Now().After(deadline) || ctx.Err() != nil {
			f.Close()
			return nil, nil, fail(ErrLockTimeout, "%s.lock is held by another writer; nothing was written", path)
		}
		select {
		case <-ctx.Done():
		case <-time.After(10 * time.Millisecond):
		}
	}
}

// afterCheck runs between the check and the final read before the rename; tests use it to change the file there. The
// final read is a best-effort check: it narrows, but cannot close, the window for a writer that takes no lock, because
// the read and the rename are two operations. Swap, "mash join --replace" and mashctl's endpoint create, reissue and
// renew take "<path>.lock"; a person editing the file does not.
var afterCheck = func() {}

// SetAfterCheckForTest installs f as the hook Swap runs between its check and its final read, and returns the function
// that restores the previous hook. Tests in other packages use it to change the creds file under a swap.
func SetAfterCheckForTest(f func()) (restore func()) {
	old := afterCheck
	afterCheck = f
	return func() { afterCheck = old }
}

// SetLockWaitForTest sets how long Swap waits for the lock and returns the function that restores the previous wait.
// Tests in other packages use it to see a lock timeout without waiting out the full wait.
func SetLockWaitForTest(d time.Duration) (restore func()) {
	old := lockWait
	lockWait = d
	return func() { lockWait = old }
}

func fail(sentinel error, format string, a ...any) error {
	return fmt.Errorf("credswap: %w: %s", sentinel, fmt.Sprintf(format, a...))
}

func account(uc *jwt.UserClaims) string {
	if uc.IssuerAccount != "" {
		return uc.IssuerAccount
	}
	return uc.Issuer
}

// Check runs the receiver checks of a renewed credential. current is the endpoint's creds file and delivered is the
// delivered user JWT. All of these must hold:
//
//   - the delivery is a JWT alone, with no seed;
//   - it is no longer than policy.UserJWTLimit (ErrTooLarge);
//   - its signature is valid;
//   - it is not a bearer token (ErrBearerToken);
//   - it is for the same account as the current credential;
//   - it is signed by the account's own key, or by the key that signed the current credential (the endpoint cannot see
//     the account's other signing keys, so it trusts only what it already holds);
//   - it is valid now: not expired and not before its start (ErrNotValidNow);
//   - it is not issued in the future: its iat is at most clockSkew after now (ErrIssuedInFuture, a sentinel of its own);
//   - its name is want.Address;
//   - its subject is the public key of the seed in the creds file;
//   - it was issued strictly later than the current credential.
//
// It returns the delivered claims, or an error wrapping the sentinel of the first check that failed.
func Check(current []byte, delivered string, want Want) (*jwt.UserClaims, error) {
	if strings.Contains(delivered, "NKEY SEED") || seedRE.MatchString(delivered) {
		return nil, fail(ErrSeedDelivered, "send a JWT alone")
	}
	delivered = strings.TrimSpace(delivered)
	if len(delivered) > policy.UserJWTLimit {
		return nil, fail(ErrTooLarge, "it is %d bytes; the limit is %d", len(delivered), policy.UserJWTLimit)
	}
	if !strings.HasPrefix(delivered, "eyJ") || strings.Count(delivered, ".") != 2 || strings.ContainsAny(delivered, " \t\r\n") {
		return nil, fail(ErrNotJWT, "it does not have the shape of a JWT")
	}
	nc, err := claimsOf(current)
	if err != nil {
		return nil, err
	}
	// The seed decides the key. The current JWT's subject is not trusted on its own.
	kp, err := nkeys.ParseDecoratedNKey(current)
	if err != nil {
		return nil, fail(ErrCurrentCreds, "no user seed")
	}
	defer kp.Wipe()
	pub, err := kp.PublicKey()
	if err != nil {
		return nil, fail(ErrCurrentCreds, "the seed has no public key")
	}

	// DecodeUserClaims verifies the signature against the claims' issuer.
	uc, err := jwt.DecodeUserClaims(delivered)
	if err != nil {
		return nil, fail(ErrBadSignature, "it does not decode or verify: %v", err)
	}
	if !nkeys.IsValidPublicAccountKey(uc.Issuer) || (uc.IssuerAccount != "" && !nkeys.IsValidPublicAccountKey(uc.IssuerAccount)) {
		return nil, fail(ErrBadSignature, "its issuer is not an account key")
	}
	if uc.BearerToken {
		return nil, fail(ErrBearerToken, "bearer_token is true; a user JWT here must need the seed")
	}
	if account(uc) != account(nc) {
		return nil, fail(ErrWrongAccount, "it is not for the account of the current credential")
	}
	if !(uc.Issuer == account(nc) && (uc.IssuerAccount == "" || uc.IssuerAccount == uc.Issuer)) && uc.Issuer != nc.Issuer {
		return nil, fail(ErrWrongSigner, "it is signed by %s", uc.Issuer)
	}
	// An exp or nbf of 0 means no limit.
	now := time.Now().Unix()
	if (uc.Expires != 0 && uc.Expires <= now) || uc.NotBefore > now {
		return nil, fail(ErrNotValidNow, "it is expired or not yet valid")
	}
	if uc.IssuedAt > now+int64(clockSkew/time.Second) {
		return nil, fail(ErrIssuedInFuture, "issued at %d, which is more than %s after now (%d)", uc.IssuedAt, clockSkew, now)
	}
	if want.Address == "" || uc.Name != want.Address {
		return nil, fail(ErrWrongName, "it is named %q, not %q", uc.Name, want.Address)
	}
	if uc.Subject != pub {
		return nil, fail(ErrWrongKey, "its key is %s, not %s", uc.Subject, pub)
	}
	if uc.IssuedAt <= nc.IssuedAt {
		return nil, fail(ErrNotNewer, "issued at %d, the current credential at %d", uc.IssuedAt, nc.IssuedAt)
	}
	return uc, nil
}

func claimsOf(current []byte) (*jwt.UserClaims, error) {
	tok, err := nkeys.ParseDecoratedJWT(current)
	if err != nil {
		return nil, fail(ErrCurrentCreds, "no user JWT")
	}
	nc, err := jwt.DecodeUserClaims(tok)
	if err != nil {
		return nil, fail(ErrCurrentCreds, "its JWT does not decode: %v", err)
	}
	return nc, nil
}

// sameFile reports whether path names the open file f. It opens nothing.
func sameFile(f *os.File, path string) bool {
	held, herr := f.Stat()
	named, nerr := os.Stat(path)
	return herr == nil && nerr == nil && os.SameFile(held, named)
}

// ResolveError is Lock's failure for a creds path whose links cannot be followed: one that leads nowhere, or into a
// folder that cannot be searched.
type ResolveError struct{ Err error }

func (e *ResolveError) Error() string { return "credswap: " + e.Err.Error() }

// Unwrap returns the failure of the file system.
func (e *ResolveError) Unwrap() error { return e.Err }

// Lock takes the lock that every writer of the creds file at path holds while it reads and replaces it: "<path>.lock",
// and then, when path is a symlink, the lock of the file it leads to, so every alias of one file contends on that
// file's lock (unless that is the lock file already held: only a folder on the way is a symlink). It returns the
// resolved path, which is resolved under the first lock, and the func that releases both. A lock held too long
// (lockWait, or ctx done first) is ErrLockTimeout; a path that cannot be resolved is a *ResolveError.
func Lock(ctx context.Context, path string) (resolved string, unlock func(), err error) {
	locked, unlockSupplied, err := lockFile(ctx, path)
	if err != nil {
		return "", nil, err
	}
	resolved, err = filepath.EvalSymlinks(path)
	if err != nil {
		unlockSupplied()
		return "", nil, &ResolveError{err}
	}
	if resolved == path || sameFile(locked, resolved+".lock") {
		return resolved, unlockSupplied, nil
	}
	// The supplied path's lock first, then the resolved file's. A writer through the target alone takes only the
	// resolved lock, so this order cannot deadlock.
	_, unlockResolved, err := lockFile(ctx, resolved)
	if err != nil {
		unlockSupplied()
		return "", nil, err
	}
	return resolved, func() { unlockResolved(); unlockSupplied() }, nil
}

// Swap replaces the creds file at path with one that holds delivered and the seed already in the file. It reads the
// file, runs Check on what it read, writes a 0600 temp file in the same directory, syncs it, and renames it over path
// only if the file still holds the bytes Check judged. It takes Lock and holds it from the read to the rename, so two
// deliveries cannot cross: the one that waits re-reads the file and is judged against the newer credential. "mash join
// --replace" and mashctl's endpoint create, reissue and renew take "<path>.lock" too. The re-read before the rename is
// a best-effort check for a writer that takes no lock. If path is a symlink, Swap replaces the file it points to, not
// the link. A failed check, a changed file or a lock held too long
// (lockWait, or ctx done first, in SwapContext) replaces nothing. The file is read as the rest of mash reads creds
// (config.ReadCredsFile): a regular file, not readable by other users.
func Swap(path, delivered string, want Want) error {
	return SwapContext(context.Background(), path, delivered, want)
}

// SwapContext is Swap with a context: a wait for either lock (the supplied path's, then the resolved file's, both under
// ctx) ends when ctx is done, as ErrLockTimeout, so a caller with a deadline is not held up for lockWait per lock.
func SwapContext(ctx context.Context, path, delivered string, want Want) error {
	path, unlock, err := Lock(ctx, path)
	if err != nil {
		return err
	}
	defer unlock()
	cur, err := config.ReadCredsFile(path)
	if err != nil {
		return fmt.Errorf("credswap: %w", err)
	}
	if _, err := Check(cur, delivered, want); err != nil {
		return err
	}
	seed, err := nkeys.ParseDecoratedNKey(cur)
	if err != nil {
		return fail(ErrCurrentCreds, "no user seed")
	}
	defer seed.Wipe()
	raw, err := seed.Seed()
	if err != nil {
		return fail(ErrCurrentCreds, "no user seed")
	}
	defer clear(raw)
	out, err := jwt.FormatUserConfig(strings.TrimSpace(delivered), raw)
	if err != nil {
		return fmt.Errorf("credswap: %w", err)
	}
	defer clear(out)

	mode := os.FileMode(0o600)
	if fi, err := os.Stat(path); err == nil && fi.Mode().Perm()&0o077 == 0 {
		mode = fi.Mode().Perm() // a stricter file stays as strict
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".swap-*")
	if err != nil {
		return fmt.Errorf("credswap: %w", err)
	}
	name := tmp.Name()
	renamed := false
	defer func() {
		if !renamed {
			_ = os.Remove(name) // a failed swap leaves no temp file behind
		}
	}()
	werr := tmp.Chmod(mode)
	if werr == nil {
		_, werr = tmp.Write(out)
	}
	if werr == nil {
		werr = tmp.Sync()
	}
	if cerr := tmp.Close(); werr == nil {
		werr = cerr
	}
	if werr != nil {
		return fmt.Errorf("credswap: %w", werr)
	}
	afterCheck()
	// Best effort: a writer that holds the lock cannot have changed the file, and one that takes no lock can still
	// change it between this read and the rename. Replace only the bytes that were judged.
	if now, err := config.ReadCredsFile(path); err != nil || string(now) != string(cur) {
		return fail(ErrChanged, "%s changed; nothing was written", path)
	}
	if err := os.Rename(name, path); err != nil {
		return fmt.Errorf("credswap: %w", err)
	}
	renamed = true
	// The swap is made. Syncing the directory is best effort: its failure must not read as "nothing was replaced".
	if d, err := os.Open(filepath.Dir(path)); err == nil {
		_ = d.Sync()
		d.Close()
	}
	return nil
}
