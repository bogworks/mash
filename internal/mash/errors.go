package mash

import (
	"context"
	"errors"
	"net"
	"strings"
	"syscall"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/bogworks/mash/internal/endpoint"
	"github.com/bogworks/mash/internal/natsauth"
)

// apiError is an error of this package: its text, the sentinel it answers to (nil: none) and the cause.
type apiError struct {
	text        string
	kind, cause error
}

func (e *apiError) Error() string { return e.text }

func (e *apiError) Unwrap() []error {
	if e.kind == nil {
		return []error{e.cause}
	}
	return []error{e.kind, e.cause}
}

// credsFileError is a credentials file that cannot be used.
type credsFileError struct{ err error }

func (e *credsFileError) Error() string { return e.err.Error() }
func (e *credsFileError) Unwrap() error { return e.err }

// apiErr is err, from the core, as this package returns it. The order of the cases matters: several of these failures
// are also net.Errors, or are wrapped in one of the core's wider kinds.
func apiErr(err error) error {
	switch err.(type) {
	case nil, *apiError, *UncertainError:
		return err
	}
	as := func(kind error, what string) error {
		text := "mash: "
		if what != "" {
			text += what + ": "
		}
		return &apiError{text: text + said(err), kind: kind, cause: err}
	}
	var missing *endpoint.CredsMissingError
	var file *credsFileError
	switch {
	case errors.Is(err, context.Canceled):
		return as(nil, "")
	case endpoint.TLSFailure(err) != nil:
		return tlsError(endpoint.TLSFailure(err), err)
	case endpoint.IsAuthFailure(err):
		return as(ErrCredentials, "the server refuses the credentials; ask the administrator for new ones")
	case errors.As(err, &file), errors.As(err, &missing), errors.Is(err, natsauth.ErrNotJWTCreds):
		return as(ErrCredentials, "the credentials file cannot be used; check Options.Credentials")
	case errors.Is(err, endpoint.ErrCredsMismatch):
		return as(ErrCredentials, "the credentials are not this endpoint's; check Options.Address and Options.Credentials")
	case errors.Is(err, endpoint.ErrRecordDamaged), errors.Is(err, endpoint.ErrDirectoryUnusable):
		return as(nil, "")
	case errors.Is(err, nats.ErrPermissionViolation):
		return as(ErrNotAllowed, "the server does not allow this; ask the administrator what the endpoint may do")
	case errors.Is(err, endpoint.ErrNotProvisioned):
		if errors.Is(err, jetstream.ErrKeyNotFound) || errors.Is(err, jetstream.ErrKeyDeleted) {
			return as(ErrCredentials, "the endpoint does not exist; ask the administrator to add it with mashctl")
		}
		// The record was not read, so whether it is there is not known.
		_, why, found := strings.Cut(said(err), "is not provisioned: ")
		if !found {
			why = said(err)
		}
		return &apiError{text: "mash: the endpoint's directory record could not be read; try again: " + why,
			kind: ErrUnreachable, cause: err}
	case unreachable(err):
		return as(ErrUnreachable, "the server cannot be reached; check Options.Servers and that the server runs")
	}
	return as(nil, "")
}

// said is the text of err without the "mash: " prefixes of the core.
func said(err error) string {
	return strings.ReplaceAll(strings.TrimPrefix(err.Error(), "mash: "), ": mash: ", ": ")
}

// tlsError has no sentinel: the server was reached, and the settings are wrong.
func tlsError(kind, err error) error {
	what := "the server's certificate is not trusted; set Options.CA to the CA that signed it"
	switch {
	case errors.Is(kind, endpoint.ErrServerCertName):
		what = "the server's certificate does not cover its name in Options.Servers; use a name that it covers"
	case errors.Is(kind, endpoint.ErrServerNotTLS):
		what = "the server does not speak TLS; check Options.Servers"
	case errors.Is(kind, endpoint.ErrServerRefusedClientCert):
		what = "the server refuses the client certificate or asks for one; check Options.Cert and Options.Key"
	}
	// The core's advice in brackets names settings of the mash command.
	detail, _, _ := strings.Cut(said(err), " (the ")
	return &apiError{text: "mash: " + what + ": " + detail, cause: err}
}

// unreachable reports whether err is a server that did not answer.
func unreachable(err error) bool {
	// Not errors.As with a net.Error: the errno of a local file that cannot be read passes for one.
	var op *net.OpError
	return errors.As(err, &op) || errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.ECONNRESET) ||
		natsauth.Unreachable(err)
}

func uncertainText(e *UncertainError) string {
	text := "mash: the server did not answer, so the mail may or may not be stored: " +
		"send it again within 2 minutes with the Key of this error, and it is stored once"
	if e.Err != nil {
		text += " (" + said(e.Err) + ")"
	}
	return text
}
