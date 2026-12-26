package endpoint

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/nats-io/nats.go"

	"github.com/bogworks/mash/internal/config"
	"github.com/bogworks/mash/internal/natsauth"
)

// CheckServer says whether a server of cfg.URL answers, under the same TLS rules as an endpoint (a plain URL needs
// MASH_DANGEROUSLY_SKIP_NATS_ENCRYPTION=1, the CA and client certificate apply). It signs in with the endpoint's
// credentials when the creds file is usable, so the server sees an ordinary client and logs no authentication failure
// for the probe. A server that answers and refuses the sign-in has answered, so that is no error (the sign-in row says
// the credentials are refused); so is a connection that is made. Only when no usable creds file exists (none
// configured, missing, unreadable, or not JWT credentials: the creds row says so) does it connect with no credentials,
// as there is nothing else to use; the server then refuses it, which is also an answer.
// What it returns is the failure to reach a server, redacted. It opens nothing it leaves open.
func CheckServer(ctx context.Context, cfg config.Config) error {
	tlsReq, err := EndpointTLS(cfg)
	if err != nil {
		return err
	}
	opts := append(append(natsauth.TLSOptions(cfg.TLSCA, cfg.TLSCert, cfg.TLSKey), tlsReq...),
		nats.Name("mash doctor"), nats.NoReconnect())
	if cfg.Creds != "" {
		if raw, err := config.ReadCredsFile(cfg.Creds); err == nil && natsauth.CheckCreds(cfg.Creds, raw) == nil {
			opts = append(opts, natsauth.UserCredentialBytes(raw))
		}
	}
	nc, err := connect(ctx, cfg.URL, opts...)
	if err == nil {
		nc.Close()
		return nil
	}
	if isAuthFailure(err) {
		return nil
	}
	werr := fmt.Errorf("mash: connect %s: %w", config.ShownURL(cfg.URL), config.RedactErr(natsauth.TLSHint(err), cfg.URL))
	if kind := classifyServerError(err); kind != nil {
		return &ServerError{Kind: kind, Err: werr}
	}
	return werr
}

// The kinds of failure CheckServer tells apart, for errors.Is: each has its own text and fix in doctor, and is not
// "the server did not answer".
var (
	// ErrServerCertUntrusted: the server answered a TLS handshake with a certificate the client does not trust (a
	// self-signed or unknown CA, an expired certificate, a name that does not match).
	ErrServerCertUntrusted = errors.New("the server's certificate is not trusted")
	// ErrServerCertName: the certificate is from a CA the client trusts but does not cover the name the client dialed.
	// It is a kind of ErrServerCertUntrusted: a CheckServer failure that is this one is that one too.
	ErrServerCertName = errors.New("the server's certificate does not cover the name the client dialed")
	// ErrServerNotTLS: the address is tls:// but what answered does not speak TLS (a plain server, or not a NATS
	// server at all).
	ErrServerNotTLS = errors.New("the server does not speak TLS")
	// ErrServerRefusedClientCert: the server refused the client certificate, or requires one and got none.
	ErrServerRefusedClientCert = errors.New("the server refused the client certificate")
)

// certNameKind is the Kind of a name mismatch: it is both ErrServerCertName and ErrServerCertUntrusted.
var certNameKind = errors.Join(ErrServerCertName, ErrServerCertUntrusted)

// ServerError is CheckServer's failure when it is one of the kinds above: Kind is the sentinel, Err the full error.
type ServerError struct {
	Kind error
	Err  error
}

func (e *ServerError) Error() string   { return e.Err.Error() }
func (e *ServerError) Unwrap() []error { return []error{e.Kind, e.Err} }

// classifyServerError sorts a failure to connect into the kinds of ServerError; nil when it is none of them.
func classifyServerError(err error) error {
	var unknown x509.UnknownAuthorityError
	var invalid x509.CertificateInvalidError
	var host x509.HostnameError
	var rec tls.RecordHeaderError
	msg := err.Error()
	switch {
	case errors.As(err, &host), strings.Contains(msg, "x509: certificate is valid for"),
		strings.Contains(msg, "x509: certificate is not valid for any names"), strings.Contains(msg, "x509: cannot validate certificate for"):
		return certNameKind
	case errors.As(err, &unknown), errors.As(err, &invalid), strings.Contains(msg, "x509:"):
		return ErrServerCertUntrusted
	case errors.As(err, &rec), errors.Is(err, nats.ErrSecureConnWanted), strings.Contains(msg, "first record does not look like a TLS handshake"),
		strings.Contains(msg, "secure connection not available"):
		return ErrServerNotTLS
	case strings.Contains(msg, "remote error: tls:"), strings.Contains(msg, "closed by remote after TLS handshake"):
		return ErrServerRefusedClientCert
	}
	return nil
}

// TLSFailure is the kind of TLS failure that a failed connect is (ErrServerCertUntrusted, ErrServerCertName,
// ErrServerNotTLS or ErrServerRefusedClientCert, for errors.Is), or nil when it is none.
func TLSFailure(err error) error {
	if err == nil {
		return nil
	}
	return classifyServerError(err)
}

// RefusedFile is the file, in the endpoint's spool directory (SpoolDir of its configuration), that holds the number of
// unverified messages the endpoint refused. The contract with its writer (S7's refusing serve, which does not exist
// yet: nothing writes the file today):
//
//   - the name is "refused-unverified", directly in the spool directory;
//   - the content is one line, a non-negative whole number in decimal text, such as "3"; the trailing newline is
//     optional and surrounding white space is ignored;
//   - the writer keeps the running total, and replaces the file whole (write a temporary file in the same directory,
//     then rename it), so a reader never sees half a number.
const RefusedFile = "refused-unverified"

// RefusedCount is the number of unverified messages refused for the endpoint cfg configures: what RefusedFile holds
// (see there for the format and who writes it). A missing file is 0; so is an empty or unreadable file, and so is
// anything that is not one non-negative whole number (garbage, a negative number, several lines), with no error:
// doctor never fails over advice.
func RefusedCount(cfg config.Config) int {
	d, err := SpoolDir(cfg)
	if err != nil {
		return 0
	}
	b, err := os.ReadFile(filepath.Join(d, RefusedFile))
	if err != nil {
		return 0
	}
	n, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil || n < 0 {
		return 0
	}
	return n
}
