package endpoint

import (
	"errors"
	"strings"
	"time"

	"github.com/nats-io/nats.go"
)

// SetConnectionCallback sets f to be called with an authorization failure of this connection (the credentials were
// revoked or reissued), and with nil each time it connects again.
func (e *Endpoint) SetConnectionCallback(f func(error)) {
	if e.connFn != nil {
		e.connFn.Store(&f)
	}
}

// KeyReplaced reports that the creds file now holds another user key than the one this endpoint was opened with, which
// signs its mail: the connection signs in with the new one, and a recipient refuses what is signed with the old. A
// renewed JWT for the same key is not a replacement, and a file that cannot be read says nothing.
func (e *Endpoint) KeyReplaced() bool {
	id, _, err := readIdentities(e.cfg.Creds)
	return err == nil && id.User != e.id.User
}

// IsAuthFailure reports whether err is the server refusing, expiring or revoking the endpoint's credentials.
func IsAuthFailure(err error) bool { return isAuthFailure(err) }

func isAuthFailure(err error) bool {
	if errors.Is(err, nats.ErrAuthorization) || errors.Is(err, nats.ErrAuthExpired) || errors.Is(err, nats.ErrAuthRevoked) ||
		errors.Is(err, nats.ErrAccountAuthExpired) {
		return true
	}
	t := strings.ToLower(err.Error())
	return strings.Contains(t, "authorization violation") || strings.Contains(t, "authentication revoked") ||
		strings.Contains(t, "authentication expired")
}

// refusalLogEvery is how often a sign-in that stays refused is logged again (ClientOptions.KeepTrying).
const refusalLogEvery = time.Minute

// refusalLog keeps the log of a refused sign-in from flooding: every try is refused and reported.
type refusalLog struct{ at time.Time } // the last line; zero: nothing is refused

func (r *refusalLog) due(now time.Time) bool {
	if !r.at.IsZero() && now.Sub(r.at) < refusalLogEvery {
		return false
	}
	r.at = now
	return true
}

// over reports that a refusal was logged and ends it.
func (r *refusalLog) over() bool {
	was := !r.at.IsZero()
	r.at = time.Time{}
	return was
}
