// Package keysource says which user key an endpoint has, from what the administrator can trust: the signed issue record,
// the endpoint's creds file and the credential of a connected session. Never from the endpoint's directory record.
package keysource

import (
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"time"

	"github.com/nats-io/jwt/v2"
	"github.com/nats-io/nkeys"

	"github.com/bogworks/mash/internal/apply"
	"github.com/bogworks/mash/internal/config"
	"github.com/bogworks/mash/internal/ctlkeys"
	"github.com/bogworks/mash/internal/sap"
	"github.com/bogworks/mash/internal/store"
)

// Sources is what the keys come from and what they are checked with.
type Sources struct {
	Account  string               // the account's public key
	Held     map[string]bool      // the public keys mashctl signs credentials with
	Canceled map[string]time.Time // the account's revocations
	Dir      string               // the config directory, whose <address>.creds files are read
	Live     []Credential         // of connected sessions
	Issued   []store.Issued       // the signed issue record
	Now      time.Time
}

// Credential is a user JWT and where it was found.
type Credential struct {
	From   string
	Claims *jwt.UserClaims
}

// Source is a key that a trusted source names for an endpoint.
type Source struct {
	Key  string
	From string
	At   int64 // when the credential was issued; 0 when the source does not say
	Err  error // ErrCancelled or ErrExpired: the key is the endpoint's and no longer opens anything
}

// ErrCancelled and ErrExpired are why a key that is the endpoint's does not count any more.
var (
	ErrCancelled = errors.New("it is cancelled")
	ErrExpired   = errors.New("it has expired")
)

// Check says why c does not count for addr. Its signature was checked by its issuer key when it was decoded.
func (s *Sources) Check(c Credential, addr sap.Address) error {
	uc := c.Claims
	account := uc.IssuerAccount
	if account == "" {
		account = uc.Issuer
	}
	switch {
	case uc.Name != addr.String():
		return fmt.Errorf("it names %s, not %s", config.Clean(uc.Name), addr)
	case !nkeys.IsValidPublicUserKey(uc.Subject):
		return errors.New("it is of no user key")
	case account != s.Account:
		return errors.New("it is of another account")
	case !s.Held[uc.Issuer]:
		return errors.New("no key that mashctl holds signed it")
	case uc.Expires != 0 && uc.Expires <= s.Now.Unix():
		return ErrExpired
	}
	return s.Cancelled(uc.Subject, uc.IssuedAt)
}

// Cancelled says why the key key, in a credential issued at iat (0: not known), is cancelled.
func (s *Sources) Cancelled(key string, iat int64) error {
	for _, k := range []string{key, jwt.All} {
		if at, ok := s.Canceled[k]; ok && iat <= at.Unix() {
			return ErrCancelled
		}
	}
	for _, r := range s.Issued {
		if r.PublicKey == key && r.RevokedAt != "" {
			return ErrCancelled
		}
	}
	return nil
}

// IssueRecord is every key that the signed issue record names for addr.
func (s *Sources) IssueRecord(addr sap.Address) ([]Source, error) {
	var out []Source
	for _, r := range s.Issued {
		if r.Kind != store.IssuedEndpoint || r.Address != addr.Flat() || r.EffectivePurpose() == store.PurposeProbe {
			continue
		}
		at, err := time.Parse(time.RFC3339, r.IssuedAt)
		if err != nil {
			return nil, fmt.Errorf("the issue record of key %s: %w", r.PublicKey, err)
		}
		out = append(out, Source{r.PublicKey, "the issue record", at.Unix(), s.Cancelled(r.PublicKey, at.Unix())})
	}
	return out, nil
}

// Credentials is every key that the creds file and the connected sessions of addr name. notes says of each credential
// that does not count, or not any more, why.
func (s *Sources) Credentials(addr sap.Address) (out []Source, notes []string) {
	var all []Credential
	for _, a := range config.InstalledEndpoints(s.Dir) {
		if a != addr.String() {
			continue
		}
		path := filepath.Join(s.Dir, a+".creds")
		c, err := ReadCreds(path)
		if err != nil {
			if !errors.Is(err, fs.ErrNotExist) {
				notes = append(notes, fmt.Sprintf("not used: %s: %v", path, err))
			}
			continue
		}
		all = append(all, c)
	}
	for _, c := range s.Live {
		if c.Claims.Name == addr.String() {
			all = append(all, c)
		}
	}
	seen := map[string]bool{}
	for _, c := range all {
		err := s.Check(c, addr)
		if err != nil {
			if n := fmt.Sprintf("not used: %s: %v", c.From, err); !seen[n] {
				seen[n] = true
				notes = append(notes, n)
			}
			if !errors.Is(err, ErrCancelled) && !errors.Is(err, ErrExpired) {
				continue
			}
		}
		out = append(out, Source{c.Claims.Subject, c.From, c.Claims.IssuedAt, err})
	}
	return out, notes
}

// Sessions is the credentials of connected sessions.
func Sessions(servers []apply.ConnzServer) []Credential {
	var out []Credential
	for _, sv := range servers {
		for _, c := range sv.Conns {
			if c.Claims != nil && c.Claims.Subject == c.Key {
				out = append(out, Credential{"a connected session", c.Claims})
			}
		}
	}
	return out
}

// ReadCreds reads the creds file at path. The key in it must be its JWT's.
func ReadCreds(path string) (Credential, error) {
	raw, err := config.ReadCredsFile(path)
	if err != nil {
		return Credential{}, err
	}
	defer clear(raw)
	if _, err := sap.IdentityFromCredsAt(path, raw); err != nil {
		return Credential{}, err
	}
	tok, err := jwt.ParseDecoratedJWT(raw)
	if err != nil {
		return Credential{}, errors.New("it holds no readable JWT")
	}
	uc, err := jwt.DecodeUserClaims(tok)
	if err != nil {
		return Credential{}, errors.New("it holds no readable user JWT")
	}
	return Credential{path, uc}, nil
}

// HeldKeys is the public half of every key that mashctl signs credentials with.
func HeldKeys(ks *ctlkeys.Authority, account string) (map[string]bool, error) {
	held := map[string]bool{account: true}
	switch kp, pub, err := ks.Signing(); {
	case err == nil:
		kp.Wipe()
		held[pub] = true
	case !errors.Is(err, ctlkeys.ErrNoSigningKey):
		return nil, err
	}
	for _, list := range []func() (map[string]string, error){ks.GroupPublics, ks.EndpointPublics} {
		pubs, err := list()
		if err != nil {
			return nil, err
		}
		for _, p := range pubs {
			held[p] = true
		}
	}
	return held, nil
}
