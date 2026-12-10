// Package natsauth connects to NATS with a user creds file without turning the client into a signing oracle.
//
// The NATS client signs the server-supplied INFO nonce with the user's nkey seed, whatever bytes the server sent. The
// same seed signs every mash mail (AGENT-SENDER-V1) and registration (AGENT-ID-V1), so a hostile server could send a
// chosen mail signed-input as its "nonce" and collect a valid mail signature (SAP §13.12). A real nats-server nonce is
// 15 characters of base64 raw-URL; the callbacks here sign nothing else. Every mash signed input holds newlines, which
// the nonce alphabet excludes, so no mash signature can be produced for a nonce.
package natsauth

import (
	"crypto/x509"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"

	"github.com/nats-io/jwt/v2"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nkeys"
)

// ErrNotJWTCreds marks a creds file that does not hold a user JWT and its seed.
var ErrNotJWTCreds = errors.New("not operator-mode JWT credentials")

// CredsError says a creds file is not operator-mode JWT credentials, wrapping cause (never the file's content). path
// names the file; "" says "the creds file".
func CredsError(path string, cause error) error {
	what := "the creds file"
	if path != "" {
		what = path
	}
	return fmt.Errorf("mash: %s is not operator-mode JWT credentials (a .creds file with a user JWT and its seed, from `nsc` or Synadia Cloud); token, user/password and plain-nkey servers are not supported: %w: %w", what, ErrNotJWTCreds, cause)
}

// CheckCreds returns a CredsError unless raw holds a user JWT and its seed.
func CheckCreds(path string, raw []byte) error {
	tok, err := nkeys.ParseDecoratedJWT(raw)
	if err == nil {
		_, err = jwt.DecodeUserClaims(tok)
	}
	if err != nil {
		return CredsError(path, fmt.Errorf("no user JWT: %w", err))
	}
	kp, err := nkeys.ParseDecoratedNKey(raw)
	if err != nil {
		return CredsError(path, fmt.Errorf("no user seed: %w", err))
	}
	kp.Wipe()
	return nil
}

// nonceRE is the shape of a server nonce: nats-server sends 15 base64 raw-URL characters. The range leaves room for
// other server builds without admitting anything with a newline or other punctuation.
var nonceRE = regexp.MustCompile(`^[A-Za-z0-9_-]{8,32}$`)

// CheckNonce refuses anything that is not shaped like a server nonce.
func CheckNonce(nonce []byte) error {
	if !nonceRE.Match(nonce) {
		return fmt.Errorf("natsauth: refusing to sign a connect challenge that is not a server nonce (%d bytes)", len(nonce))
	}
	return nil
}

func sigFor(path string, read func() ([]byte, error)) nats.SignatureHandler {
	return func(nonce []byte) ([]byte, error) {
		if err := CheckNonce(nonce); err != nil {
			return nil, err
		}
		raw, err := read()
		if err != nil {
			return nil, err
		}
		kp, err := nkeys.ParseDecoratedNKey(raw)
		if err != nil {
			return nil, CredsError(path, fmt.Errorf("no usable user seed: %w", err))
		}
		defer kp.Wipe()
		return kp.Sign(nonce)
	}
}

func jwtFor(path string, read func() ([]byte, error)) nats.UserJWTHandler {
	return func() (string, error) {
		raw, err := read()
		if err != nil {
			return "", err
		}
		tok, err := nkeys.ParseDecoratedJWT(raw)
		if err != nil || !strings.HasPrefix(tok, "eyJ") || strings.Count(tok, ".") != 2 { // the shape only; CheckCreds decodes the claims
			return "", CredsError(path, errors.New("no user JWT"))
		}
		return tok, nil
	}
}

// UserCredentials is nats.UserCredentials for a creds file (read at each connect, so a rotated file is picked up),
// refusing to sign a nonce that is not a server nonce.
func UserCredentials(file string) nats.Option {
	read := func() ([]byte, error) { return os.ReadFile(file) }
	return nats.UserJWT(jwtFor(file, read), sigFor(file, read))
}

// UserCredentialBytes is nats.UserCredentialBytes with the same refusal.
func UserCredentialBytes(creds []byte) nats.Option {
	read := func() ([]byte, error) { return append([]byte(nil), creds...), nil } // a copy: Wipe zeroes the parsed seed, which aliases its input
	return nats.UserJWT(jwtFor("", read), sigFor("", read))
}

// TLSOptions are the client options for mash's TLS settings: ca is a PEM file of root CAs that replaces the system
// roots, and cert and key are a PEM client certificate and its key. An empty setting adds nothing.
func TLSOptions(ca, cert, key string) []nats.Option {
	var opts []nats.Option
	if ca != "" {
		opts = append(opts, nats.RootCAs(ca))
	}
	if cert != "" || key != "" {
		opts = append(opts, nats.ClientCert(cert, key))
	}
	return opts
}

// TLSHint appends the setting to change to a connect error that is a TLS failure: a server certificate the client
// does not trust points at "ca" (MASH_CA), a certificate that does not list the server's name at the server setting, a server that refuses the client's certificate (or wants one) at tls_cert and tls_key.
// Any other error is returned unchanged.
func TLSHint(err error) error {
	if err == nil {
		return nil
	}
	var unknown x509.UnknownAuthorityError
	var host x509.HostnameError
	msg := err.Error()
	switch {
	case errors.As(err, &host), strings.Contains(msg, "x509: certificate is valid for"), strings.Contains(msg, "x509: certificate is not valid for any names"):
		// the CA is trusted; the name in the server setting is not one the certificate lists, so "ca" would not help
		return fmt.Errorf("%w (the name or address in the server setting must be one the server's certificate lists: use that name, or give the server a certificate that lists this one)", err)
	case errors.As(err, &unknown), strings.Contains(msg, "unknown authority"),
		// On macOS Go verifies through the platform, which returns an untyped error, not UnknownAuthorityError:
		// crypto/x509/root_darwin.go wraps the OS text as fmt.Errorf("x509: %s", err), and the OS says
		// `“127.0.0.1” certificate is not trusted` for a chain that ends in a CA it does not trust.
		strings.Contains(msg, "x509:") && strings.Contains(msg, "certificate is not trusted"):
		return fmt.Errorf("%w (the server's certificate is not trusted: set \"ca\" or MASH_CA to the PEM file of the CA that signed it)", err)
	case strings.Contains(msg, "remote error: tls:"), strings.Contains(msg, "closed by remote after TLS handshake"):
		return fmt.Errorf("%w (the server refused the client certificate or requires one: set tls_cert and tls_key, or MASH_TLS_CERT and MASH_TLS_KEY, to a certificate the server's CA signed)", err)
	}
	return err
}

const noServersHint = "(check MASH_SERVER and that at least one listed server is up)"

// NoServersHint appends what to check to a "no servers available for connection" error: the URL list, and that one
// listed server is up. Any other error is returned unchanged.
func NoServersHint(err error) error {
	if err == nil || strings.HasSuffix(err.Error(), noServersHint) {
		return err
	}
	if errors.Is(err, nats.ErrNoServers) || strings.Contains(err.Error(), "no servers available for connection") {
		return fmt.Errorf("%w %s", err, noServersHint)
	}
	return err
}

// maskEntry hides the userinfo of one server entry, as config.RedactURL does (natsauth cannot import config): anything
// before the last "@" of the authority is replaced by "***".
func maskEntry(entry string) string {
	e := strings.TrimSpace(entry)
	prefix, rest := "", e
	if i := strings.Index(e, "://"); i >= 0 {
		prefix, rest = e[:i+3], e[i+3:]
	}
	end := len(rest)
	if j := strings.IndexAny(rest, "/?#"); j >= 0 {
		end = j
	}
	if at := strings.LastIndex(rest[:end], "@"); at >= 0 {
		return prefix + "***@" + rest[at+1:]
	}
	return e
}

// plainHint is the tail of every refusal of a plain connection: the setting that allows it and the fix.
const plainHint = "set MASH_DANGEROUSLY_SKIP_NATS_ENCRYPTION=1 to allow plain text; the fix is to use a tls:// URL with the server's certificate (MASH_CA or \"ca\" for a private CA)"

// plainRefusal is the error for a plain scheme (every one but tls and wss) to host, with no override. It names the
// scheme and the host, never userinfo. Its words are those of mash; mashctl renders NotEncryptedError in its own.
func plainRefusal(scheme, host, entry string) *NotEncryptedError {
	return &NotEncryptedError{Address: maskEntry(entry), Scheme: scheme, msg: fmt.Sprintf("mash: refusing a plain %s:// connection to %q: every mash connection requires TLS, to any host (loopback included); %s", scheme, host, plainHint)}
}

// NotEncryptedError is RequireTLS's refusal of a plain entry (nats:// or ws://) when the override is not set. Address
// is the entry as it was given, with the password masked. It is a configuration error: a command that reports it
// exits 1 like any failure, found with errors.As, never by matching its text. Error() is mash's sentence.
type NotEncryptedError struct {
	Address string
	Scheme  string // "nats" or "ws"
	msg     string
}

func (e *NotEncryptedError) Error() string { return e.msg }

// BadServerError is RequireTLS's refusal of an entry that is not a server address: it has no scheme (and no override
// is set), no host, a port that is not a number, or text that cannot be an address. Address is the entry as it was
// given, with the password masked. Error() is mash's sentence.
type BadServerError struct {
	Address string
	msg     string
}

func (e *BadServerError) Error() string { return e.msg }

func badServer(entry, host string) error {
	addr := maskEntry(entry)
	return &BadServerError{Address: addr, msg: fmt.Sprintf("mash: %q is not a server address (host %q): use tls://host:4222", addr, host)}
}

// entryHost reads one server entry (the scheme is optional): its lower-case scheme, whether it had one, its host and
// its port ("" when there is none), and whether the rest is an address at all: a host that is not empty and has no
// space, and a port that is a number from 1 to 65535.
func entryHost(entry string) (scheme string, hasScheme bool, host, port string, ok bool) {
	e := strings.TrimSpace(entry)
	scheme = "nats"
	if sch, rest, found := strings.Cut(e, "://"); found {
		scheme, e, hasScheme = strings.ToLower(sch), rest, true
	}
	if i := strings.IndexAny(e, "/?#"); i >= 0 {
		e = e[:i]
	}
	if i := strings.LastIndex(e, "@"); i >= 0 {
		e = e[i+1:]
	}
	var rest string
	switch {
	case strings.HasPrefix(e, "["):
		end := strings.Index(e, "]")
		if end < 0 {
			return scheme, hasScheme, e, "", false
		}
		host, rest = e[1:end], e[end+1:]
		if rest != "" && !strings.HasPrefix(rest, ":") {
			return scheme, hasScheme, host, "", false
		}
	case strings.Count(e, ":") > 1:
		return scheme, hasScheme, e, "", false
	default:
		host, rest, _ = strings.Cut(e, ":")
		if strings.Contains(e, ":") {
			rest = ":" + rest
		}
	}
	if rest != "" {
		port = rest[1:]
		n, err := strconv.Atoi(port)
		if err != nil || n < 1 || n > 65535 || strings.Trim(port, "0123456789") != "" {
			return scheme, hasScheme, host, port, false
		}
	}
	return scheme, hasScheme, host, port, host != "" && !strings.ContainsAny(host, " \t\r\n")
}

// HostPort is the host:port of a server address, for the hint that says what to write: the port is 4222 when the
// address has none, and an IPv6 host is in brackets.
func HostPort(address string) string {
	_, _, host, port, _ := entryHost(address)
	if port == "" {
		port = "4222"
	}
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	return host + ":" + port
}

// RequireTLS is the one rule for every connection mash and mashctl make (admin, system and endpoint), applied to url (a
// comma-separated server list) before anything is connected. Every entry must be tls:// or wss://, to any host
// (loopback included). An entry whose scheme is not nats, tls, ws or wss is refused as unsupported in every case (the
// client would dial it as plain TCP). A plain entry (nats://, ws://, or no scheme) is refused unless skipEncryption
// (MASH_DANGEROUSLY_SKIP_NATS_ENCRYPTION=1) is set. The errors name the scheme and the host, never the URL's userinfo.
//
// With skipEncryption set, a plain entry is allowed to any host: no TLS is forced (a list may mix plain and TLS
// entries, and each works as its scheme says), and plain says an entry was plain. Nothing is printed here: every
// command prints the one warning at start (config.WarnSkipEncryption). Otherwise the list is all TLS and nats.Secure() makes the connection fail when
// the server does not offer TLS. Servers a server advertises are never added to the client's pool.
func RequireTLS(url string, skipEncryption bool) (opts []nats.Option, plain bool, err error) {
	return requireTLS(url, skipEncryption, true)
}

// RequireTLSAsMash is RequireTLS with the checks mash always made: a tls:// or wss:// entry is accepted as it is given
// (a bad port or an empty host fails later, when the server does not answer), and a plain entry with a bad port is
// refused as plain. mash and mash-mail use it so that their words do not change.
func RequireTLSAsMash(url string, skipEncryption bool) (opts []nats.Option, plain bool, err error) {
	return requireTLS(url, skipEncryption, false)
}

func requireTLS(url string, skipEncryption, strict bool) (opts []nats.Option, plain bool, err error) {
	var secure bool
	for _, e := range strings.Split(url, ",") {
		if strings.TrimSpace(e) == "" {
			continue
		}
		scheme, hasScheme, host, _, ok := entryHost(e)
		switch scheme {
		case "tls", "wss", "nats", "ws":
			if !ok && strict {
				return nil, false, badServer(e, host)
			}
		}
		switch scheme {
		case "tls", "wss":
			secure = true
		case "nats", "ws":
			if !skipEncryption {
				refusal := plainRefusal(scheme, host, e)
				if !hasScheme { // no scheme: not a server address (mash keeps the sentence it had)
					return nil, false, &BadServerError{Address: refusal.Address, msg: refusal.msg}
				}
				return nil, false, refusal
			}
			plain = true
		default:
			return nil, false, fmt.Errorf("mash: unsupported scheme %q for %q (use tls://, or wss://): the client would dial it as plain text; the fix is to use a tls:// URL with the server's certificate (MASH_CA or \"ca\" for a private CA)", scheme, host)
		}
	}
	opts = []nats.Option{nats.IgnoreDiscoveredServers()}
	if plain {
		return opts, true, nil
	}
	if secure {
		opts = append(opts, nats.Secure())
	}
	return opts, false, nil
}
