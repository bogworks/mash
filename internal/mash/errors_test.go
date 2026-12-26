package mash

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"strings"
	"syscall"
	"testing"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/bogworks/mash/internal/endpoint"
	"github.com/bogworks/mash/internal/natsauth"
)

var sentinels = []error{ErrNoEndpoint, ErrNotAllowed, ErrUnreachable, ErrNotOnline, ErrTooLarge, ErrNameHeld,
	ErrNotHeld, ErrCredentials}

// wantKind fails unless err answers to want and to no other sentinel (nil: to none) and has the prefix exactly once.
func wantKind(t *testing.T, err, want error) {
	t.Helper()
	if err == nil {
		t.Fatal("no error")
	}
	for _, s := range sentinels {
		if got := errors.Is(err, s); got != (s == want) {
			t.Errorf("errors.Is(%q, %q) = %v", err, s, got)
		}
	}
	if s := err.Error(); !strings.HasPrefix(s, "mash: ") || strings.Count(s, "mash: ") != 1 {
		t.Errorf("the prefix is not there once: %q", s)
	}
}

func TestErrorMapping(t *testing.T) {
	t.Parallel()
	connect := func(err error) error { return fmt.Errorf("mash: connect tls://h:4222: %w", err) }
	unread := func(err error) error {
		return fmt.Errorf("mash: endpoint alice.dev.design is not provisioned: %w",
			errors.Join(endpoint.ErrNotProvisioned, err))
	}
	for _, tc := range []struct {
		name string
		err  error
		want error // the sentinel; nil: none
		also error // a cause that errors.Is still finds
	}{
		{"cancelled", connect(context.Canceled), nil, context.Canceled},
		{"unknown authority", connect(x509.UnknownAuthorityError{}), nil, nil},
		// A TLS alert is a net.Error too.
		{"client certificate refused", connect(&net.OpError{Op: "remote error",
			Err: errors.New("remote error: tls: bad certificate")}), nil, nil},
		{"plain server", connect(nats.ErrSecureConnWanted), nil, nats.ErrSecureConnWanted},
		{"authorization", connect(nats.ErrAuthorization), ErrCredentials, nats.ErrAuthorization},
		{"revoked", connect(nats.ErrAuthRevoked), ErrCredentials, nats.ErrAuthRevoked},
		{"expired", connect(nats.ErrAuthExpired), ErrCredentials, nats.ErrAuthExpired},
		{"another endpoint's creds", connect(endpoint.ErrCredsMismatch), ErrCredentials, endpoint.ErrCredsMismatch},
		{"creds missing", &endpoint.CredsMissingError{Path: "/x", Err: fs.ErrNotExist}, ErrCredentials, fs.ErrNotExist},
		{"creds unreadable", &credsFileError{&fs.PathError{Op: "open", Path: "/x", Err: syscall.EACCES}},
			ErrCredentials, fs.ErrPermission},
		{"not a creds file", natsauth.CredsError("/x", io.EOF), ErrCredentials, natsauth.ErrNotJWTCreds},
		{"record absent", unread(jetstream.ErrKeyNotFound), ErrCredentials, jetstream.ErrKeyNotFound},
		{"record deleted", unread(jetstream.ErrKeyDeleted), ErrCredentials, jetstream.ErrKeyDeleted},
		{"record read timed out", unread(context.DeadlineExceeded), ErrUnreachable, context.DeadlineExceeded},
		{"record read refused by JetStream", unread(errors.New("status 503")), ErrUnreachable, nil},
		{"record damaged", fmt.Errorf("mash: x: %w", endpoint.ErrRecordDamaged), nil, endpoint.ErrRecordDamaged},
		{"directory unusable", fmt.Errorf("mash: x: %w", endpoint.ErrDirectoryUnusable), nil,
			endpoint.ErrDirectoryUnusable},
		{"permission", fmt.Errorf("mash: send: %w", nats.ErrPermissionViolation), ErrNotAllowed, nats.ErrPermissionViolation},
		{"refused", connect(&net.OpError{Op: "dial", Err: os.NewSyscallError("connect", syscall.ECONNREFUSED)}),
			ErrUnreachable, syscall.ECONNREFUSED},
		{"reset", connect(syscall.ECONNRESET), ErrUnreachable, syscall.ECONNRESET},
		{"EOF", connect(io.EOF), ErrUnreachable, io.EOF},
		{"no servers", connect(nats.ErrNoServers), ErrUnreachable, nats.ErrNoServers},
		{"timeout", connect(nats.ErrTimeout), ErrUnreachable, nats.ErrTimeout},
		{"deadline", connect(context.DeadlineExceeded), ErrUnreachable, context.DeadlineExceeded},
		// The errno of a file error passes for a net.Error.
		{"CA file missing", connect(&fs.PathError{Op: "open", Path: "/ca.pem", Err: syscall.ENOENT}), nil, fs.ErrNotExist},
		{"other", errors.New("mash: something else"), nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := apiErr(tc.err)
			wantKind(t, got, tc.want)
			if !errors.Is(got, tc.err) {
				t.Errorf("the cause is lost: %q", got)
			}
			if tc.also != nil && !errors.Is(got, tc.also) {
				t.Errorf("errors.Is(%q, %q) is false", got, tc.also)
			}
			if again := apiErr(got); again != got {
				t.Errorf("mapped twice: %q", again)
			}
		})
	}
	if apiErr(nil) != nil {
		t.Error("nil is no error")
	}
}

func TestUncertainError(t *testing.T) {
	t.Parallel()
	e := &UncertainError{Key: "k1", Err: fmt.Errorf("mash: send: %w", nats.ErrTimeout)}
	for _, want := range []string{"may or may not be stored", "Key", "2 minutes", "send: nats: timeout"} {
		if !strings.Contains(e.Error(), want) {
			t.Errorf("%q does not say %q", e, want)
		}
	}
	wantKind(t, e, nil)
	if !errors.Is(e, nats.ErrTimeout) || apiErr(e) != error(e) {
		t.Errorf("the cause or the type is lost: %v", apiErr(e))
	}

	const clause = "a refusal by the server was seen while several sends to this address were on their way"
	for _, ambiguous := range []bool{false, true} {
		got := apiErr(&endpoint.SendTimeoutError{To: peer, Key: "k2", Err: nats.ErrTimeout, Ambiguous: ambiguous})
		if key := uncertain(t, got, nats.ErrTimeout); key != "k2" {
			t.Errorf("Key %q", key)
		}
		wantKind(t, got, nil)
		if strings.Contains(got.Error(), clause) != ambiguous {
			t.Errorf("Ambiguous %v: %q", ambiguous, got)
		}
		if s := got.Error(); strings.Contains(s, "mashctl") || strings.Contains(s, "--") {
			t.Errorf("%q names a part of the mash command", s)
		}
	}
}
