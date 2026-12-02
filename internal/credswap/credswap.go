// Package credswap checks and swaps in a new credential for the same endpoint key.
//
// A same-key re-sign gives an endpoint a new user JWT for the public key it already has (ADR 0218). The credential
// carries no secret, so it can travel as mail. The endpoint keeps its seed. Before the endpoint replaces its creds file
// it runs Check, and a failed check replaces nothing. Swap does both under one read of the file. Nothing here needs a
// policy file or a server.
package credswap

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/nats-io/jwt/v2"
	"github.com/nats-io/nkeys"
)

// Each sentinel names one failed check. Check wraps one, so errors.Is tells which.
var (
	// ErrSeedDelivered marks a delivery that holds a seed. Only a JWT may be delivered.
	ErrSeedDelivered = errors.New("the delivery holds a seed; only a user JWT may be delivered")
	// ErrNotJWT marks a delivery that is not a user JWT.
	ErrNotJWT = errors.New("the delivery is not a user JWT")
	// ErrBadSignature marks a JWT whose signature or issuer is not valid.
	ErrBadSignature = errors.New("the JWT's signature or issuer is not valid")
	// ErrWrongAccount marks a JWT for another account than the current credential's.
	ErrWrongAccount = errors.New("the JWT is for a different account")
	// ErrWrongName marks a JWT not named for the endpoint's address.
	ErrWrongName = errors.New("the JWT is not named for this endpoint's address")
	// ErrWrongKey marks a JWT for another public key than the seed in the creds file.
	ErrWrongKey = errors.New("the JWT is for a different key than this endpoint's seed")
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

// afterCheck runs between the check and the final read before the rename; tests use it to change the file there.
var afterCheck = func() {}

func fail(sentinel error, format string, a ...any) error {
	return fmt.Errorf("credswap: %w: %s", sentinel, fmt.Sprintf(format, a...))
}

func account(uc *jwt.UserClaims) string {
	if uc.IssuerAccount != "" {
		return uc.IssuerAccount
	}
	return uc.Issuer
}

// Check runs the receiver checks of a same-key re-sign. current is the endpoint's creds file and delivered is the
// delivered user JWT. All of these must hold:
//
//   - the delivery is a JWT alone, with no seed;
//   - its signature is valid and its issuer is an account key, or a signing key of the account it names;
//   - it is for the same account as the current credential;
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
	if account(uc) != account(nc) {
		return nil, fail(ErrWrongAccount, "it is not for the account of the current credential")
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

// Swap replaces the creds file at path with one that holds delivered and the seed already in the file. It reads the
// file, runs Check on what it read, writes a 0600 temp file in the same directory, syncs it, and renames it over path
// only if the file still holds the bytes Check judged. A failed check, or a changed file, replaces nothing.
func Swap(path, delivered string, want Want) error {
	cur, err := os.ReadFile(path)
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
	// Another writer may have changed the file since it was read: replace only the bytes that were judged.
	if now, err := os.ReadFile(path); err != nil || string(now) != string(cur) {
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
