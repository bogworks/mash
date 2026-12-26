// Package natsauth connects to NATS with a user creds file without turning the client into a signing oracle.
//
// The NATS client signs the server-supplied INFO nonce with the user's nkey seed, whatever bytes the server sent. The
// same seed signs every mash mail (AGENT-SENDER-V1) and registration (AGENT-ID-V1), so a hostile server could send a
// chosen mail signed-input as its "nonce" and collect a valid mail signature (SAP §13.12). A real nats-server nonce is
// 15 characters of base64 raw-URL; the callbacks here sign nothing else. Every mash signed input holds newlines, which
// the nonce alphabet excludes, so no mash signature can be produced for a nonce.
package natsauth

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"github.com/nats-io/jwt/v2"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nkeys"

	"github.com/bogworks/mash/internal/echo"
)

// ErrNotJWTCreds marks a creds file that does not hold a user JWT and its seed.
var ErrNotJWTCreds = errors.New("not operator-mode JWT credentials")

// CredsError says a creds file is not operator-mode JWT credentials, wrapping cause (never the file's content). path
// names the file; "" says "the creds file".
func CredsError(path string, cause error) error {
	what := "the creds file"
	if path != "" {
		what = echo.Path(path)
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

// ErrOtherUser marks a creds file whose user JWT is for another key than the connection was opened with.
var ErrOtherUser = errors.New("the credentials are for another user")

// CredsFileError is a creds file that a connection with UserCredentialsOf could not read.
type CredsFileError struct{ Err error }

func (e *CredsFileError) Error() string { return e.Err.Error() }
func (e *CredsFileError) Unwrap() error { return e.Err }

// UserCredentialsOf is UserCredentials for a connection that signs in as user (its public key) and as no other: the
// caller signs with the key it read at the start, so a file that now holds a new key must not connect.
func UserCredentialsOf(file, user string) nats.Option {
	read := func() ([]byte, error) {
		raw, err := os.ReadFile(file)
		if err != nil {
			return nil, &CredsFileError{err}
		}
		return raw, nil
	}
	token := jwtFor(file, read)
	return nats.UserJWT(func() (string, error) {
		tok, err := token()
		if err != nil {
			return "", err
		}
		uc, err := jwt.DecodeUserClaims(tok)
		if err != nil { // the decoder's error is left out: it may quote the file
			return "", CredsError(file, errors.New("no user JWT"))
		}
		if uc.Subject != user {
			return "", fmt.Errorf("mash: %s has a user JWT for another key than this connection was opened with: %w",
				echo.Path(file), ErrOtherUser)
		}
		return tok, nil
	}, sigFor(file, read))
}

// UserCredentialBytes is nats.UserCredentialBytes with the same refusal.
func UserCredentialBytes(creds []byte) nats.Option {
	read := func() ([]byte, error) { return append([]byte(nil), creds...), nil } // a copy: Wipe zeroes the parsed seed, which aliases its input
	return nats.UserJWT(jwtFor("", read), sigFor("", read))
}

// Connect is nats.Connect for a list of servers of which some may be down. The client tries them in random order and
// returns the error of the last one only, so what a server answered (a refusal, a certificate problem) is lost when one
// that is down is tried after it. When the list fails with the error of a server that did not answer, each server is
// therefore tried once more by itself, all at the same time. The first connection in the order of the list is returned,
// and only when there is none the first error of a server that did answer: as in the client's own list, a server that
// lets the caller in wins over one that refuses. When none answers, the client's own error stands. A connection made this
// way knows only its own server, not the rest of the list; it comes about only when a server comes back between the two
// tries, and the commands that use it end within seconds.
func Connect(url string, opts ...nats.Option) (*nats.Conn, error) {
	nc, err := nats.Connect(url, opts...)
	if err == nil || !Unreachable(err) {
		return nc, err
	}
	var servers []string
	for _, s := range strings.Split(url, ",") { // as the client splits it
		if s = strings.TrimSpace(s); s != "" {
			servers = append(servers, s)
		}
	}
	if len(servers) < 2 {
		return nil, err
	}
	conns, errs := make([]*nats.Conn, len(servers)), make([]error, len(servers))
	var wg sync.WaitGroup
	for i, s := range servers {
		wg.Go(func() { conns[i], errs[i] = nats.Connect(s, opts...) })
	}
	wg.Wait()
	answer := bestAnswer(errs)
	for i, c := range conns {
		if c != nil && i != answer {
			c.Close()
		}
	}
	if answer < 0 {
		return nil, err
	}
	return conns[answer], errs[answer]
}

// bestAnswer is the index of the first server that let the caller in (a nil error), else of the first that answered with
// an error, else -1.
func bestAnswer(errs []error) int {
	if i := slices.Index(errs, nil); i >= 0 {
		return i
	}
	return slices.IndexFunc(errs, func(e error) bool { return !Unreachable(e) })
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

// CheckTLSFiles loads the files TLSOptions names, as the client would, and returns why it cannot. The error is about a
// local file: it holds no part of a server address.
func CheckTLSFiles(ca, cert, key string) error {
	var o nats.Options
	for _, opt := range TLSOptions(ca, cert, key) {
		if err := opt(&o); err != nil {
			return err
		}
	}
	return nil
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
	case errors.As(err, &host), strings.Contains(msg, "x509: certificate is valid for"), strings.Contains(msg, "x509: certificate is not valid for any names"),
		strings.Contains(msg, "x509: cannot validate certificate for"):
		// Go checks the name before the chain, so the CA may be trusted or not: the advice is conditional on this being the server expected
		if h, covered, ok := certName(err); ok {
			return &CertNameError{Host: h, Covered: covered, Err: err, noIPs: len(covered) == 0 && !errors.As(err, &host) && strings.Contains(msg, "any IP SANs")}
		}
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

// ServerSilentError is a server that did not answer: nothing listened, or nothing replied in time. URL is the address
// as it may be shown (password masked by the caller). Its text is the one sentence every mashctl verb says.
type ServerSilentError struct {
	URL string
	Err error // what the connection reported; never shown
}

// With several servers (a comma-separated list) none of them answered, and the sentence says so.
func (e *ServerSilentError) Error() string {
	if strings.Contains(e.URL, ",") {
		return "no server in " + e.URL + " answered"
	}
	return "the server at " + e.URL + " did not answer"
}
func (e *ServerSilentError) Unwrap() error { return e.Err }

// ServerRefusedError is a server that answered and refused the admin credentials.
type ServerRefusedError struct {
	Err error // what the connection reported; never shown
}

func (e *ServerRefusedError) Error() string { return "the server refused the admin credentials" }
func (e *ServerRefusedError) Unwrap() error { return e.Err }

// Refused reports whether err is a server's refusal of the credentials.
func Refused(err error) bool {
	return err != nil && (errors.Is(err, nats.ErrAuthorization) || errors.Is(err, nats.ErrAuthExpired) ||
		strings.Contains(strings.ToLower(err.Error()), "authorization violation"))
}

// RefusedServer is a *ServerRefusedError when err is a refusal of the credentials, else nil.
func RefusedServer(err error) error {
	if Refused(err) {
		return &ServerRefusedError{Err: err}
	}
	return nil
}

// Unreachable reports whether err is a server that did not answer, as opposed to one that answered and refused. A
// certificate problem is not: TLSHint words it. A listener that accepted and closed at once (end of file) is silent.
func Unreachable(err error) bool {
	if err == nil || TLSHint(err).Error() != err.Error() {
		return false
	}
	var ne net.Error
	return errors.Is(err, nats.ErrNoServers) || errors.Is(err, nats.ErrTimeout) || errors.Is(err, nats.ErrConnectionClosed) ||
		errors.Is(err, nats.ErrDisconnected) || (errors.As(err, &ne) && ne.Timeout()) ||
		errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, os.ErrDeadlineExceeded) || strings.Contains(err.Error(), "i/o timeout") ||
		strings.Contains(err.Error(), "connection refused") || strings.Contains(err.Error(), "no such host") ||
		strings.Contains(err.Error(), "network is unreachable") || strings.Contains(err.Error(), "no route to host") ||
		strings.Contains(err.Error(), "no servers available")
}

// SilentServer is a *ServerSilentError for url when err is a server that did not answer, else nil. url is shown, so
// the caller passes it password-masked.
func SilentServer(err error, url string) error {
	if Unreachable(err) {
		return &ServerSilentError{URL: url, Err: err}
	}
	return nil
}

// CertNameError is a connect failure because the server's certificate does not cover the name the client dialed (the
// CA may or may not be trusted: Go checks the name first). Its text is one short sentence that says what the certificate covers and what to do; Err, the
// error from the TLS library, stays reachable with errors.Unwrap.
type CertNameError struct {
	Host    string   // the name or address the client dialed
	Covered []string // the names and addresses the certificate lists; none when it lists none or the error did not say
	Err     error
	noIPs   bool // the certificate has no IP address at all (Go's third text says no more)
}

func (e *CertNameError) Unwrap() error { return e.Err }

func (e *CertNameError) Error() string {
	var has string
	switch {
	case len(e.Covered) == 0 && e.noIPs:
		has = "it lists no IP addresses"
	case len(e.Covered) == 0:
		has = "it lists no names"
	default:
		list := make([]string, len(e.Covered))
		for i, c := range e.Covered {
			list[i] = printable(c) // a server chose these names: no control character reaches a terminal
		}
		more := ""
		if len(list) > 4 {
			more, list = fmt.Sprintf(", and %d more", len(list)-4), list[:4]
		}
		has = "it covers " + strings.Join(list, ", ") + more
	}
	host := echo.Path(e.Host) // %q below escapes it
	return fmt.Sprintf("the server's certificate does not cover %q (%s): if this is the server you expect, dial a name it covers, or reissue the certificate to include %q", host, has, host)
}

// printable is s with every control character and invalid byte shown as a visible escape (\x1b, \u0085).
func printable(s string) string {
	var b strings.Builder
	for i, r := range s {
		switch {
		case r == utf8.RuneError && !utf8.ValidString(s[i:i+1]):
			fmt.Fprintf(&b, "\\x%02x", s[i])
		case unicode.IsControl(r):
			fmt.Fprintf(&b, "\\u%04x", r)
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// certName finds the dialed name and the names the certificate lists in a name-mismatch error: from the
// x509.HostnameError when there is one, else from the text of Go's three messages. ok is false when the error is none
// of them or names no host.
func certName(err error) (host string, covered []string, ok bool) {
	var he x509.HostnameError
	if errors.As(err, &he) && he.Host != "" && he.Certificate != nil {
		covered = append(covered, he.Certificate.DNSNames...)
		for _, ip := range he.Certificate.IPAddresses {
			covered = append(covered, ip.String())
		}
		return he.Host, covered, true
	}
	msg := err.Error()
	word := func(s string) string { // the name is the first word, up to a space or a closing parenthesis
		if i := strings.IndexAny(s, " )"); i >= 0 {
			s = s[:i]
		}
		return s
	}
	if _, rest, found := strings.Cut(msg, "x509: certificate is valid for "); found {
		list, tail, found := strings.Cut(rest, ", not ")
		if h := word(tail); found && h != "" {
			return h, strings.Split(list, ", "), true
		}
	}
	if _, rest, found := strings.Cut(msg, "x509: certificate is not valid for any names, but wanted to match "); found {
		if h := word(rest); h != "" {
			return h, nil, true
		}
	}
	if _, rest, found := strings.Cut(msg, "x509: cannot validate certificate for "); found {
		if h := word(rest); h != "" && strings.Contains(rest, "doesn't contain any IP SANs") {
			return h, nil, true
		}
	}
	return "", nil, false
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

// quoteScheme is the scheme of entry as a message names it. The echo rule reads it as typed: entryHost lowers it,
// and a key's shape is in its capitals.
func quoteScheme(entry, scheme string) string {
	if typed, _, ok := strings.Cut(strings.TrimSpace(entry), "://"); ok && !echo.OK(typed) {
		return echo.Hidden
	}
	return strconv.Quote(scheme)
}

// plainHint is the tail of every refusal of a plain connection: the setting that allows it and the fix.
const plainHint = "set MASH_DANGEROUSLY_SKIP_NATS_ENCRYPTION=1 to allow plain text; the fix is to use a tls:// URL with the server's certificate (MASH_CA or \"ca\" for a private CA)"

// plainRefusal is the error for a plain scheme (every one but tls and wss) to host, with no override. It names the
// scheme and the host, never userinfo. Its words are those of mash; mashctl renders NotEncryptedError in its own.
func plainRefusal(scheme, host, entry string) *NotEncryptedError {
	return &NotEncryptedError{Address: ShownURL(strings.TrimSpace(entry)), Scheme: scheme, msg: fmt.Sprintf("mash: refusing a plain %s:// connection to %q: every mash connection requires TLS, to any host (loopback included); %s", scheme, echo.Path(host), plainHint)}
}

// NotEncryptedError is RequireTLS's refusal of a plain entry (nats:// or ws://) when the override is not set. Address
// is the entry as ShownURL names it (the password masked, a key not shown). It is a configuration error: a command that reports it
// exits 1 like any failure, found with errors.As, never by matching its text. Error() is mash's sentence.
type NotEncryptedError struct {
	Address string
	Scheme  string // "nats" or "ws"
	msg     string
}

func (e *NotEncryptedError) Error() string { return e.msg }

// BadServerError is RequireTLS's refusal of an entry that is not a server address: it has no scheme (and no override
// is set), no host, a port that is not a number, or text that cannot be an address. Address is the entry as ShownURL
// names it. Error() is mash's sentence.
type BadServerError struct {
	Address string
	msg     string
}

func (e *BadServerError) Error() string { return e.msg }

func badServer(entry, host string) error {
	addr := ShownURL(strings.TrimSpace(entry))
	return &BadServerError{Address: addr, msg: fmt.Sprintf("mash: %q is not a server address (host %q): use tls://host:4222", addr, echo.Path(host))}
}

// PlainRefusalError is RequireTLS's refusal of a plain entry when MalformedUserinfo(url): it names no server, because
// the entry may be a piece of a password. mash and mashctl both say its sentence.
type PlainRefusalError struct{ msg string }

func (e *PlainRefusalError) Error() string { return e.msg }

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
// address has none, and an IPv6 host is in brackets. For an address that is not shown it is the example host:4222.
func HostPort(address string) string {
	if address == echo.Hidden {
		return "host:4222"
	}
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
// (MASH_DANGEROUSLY_SKIP_NATS_ENCRYPTION=1) is set. The errors name the scheme and the host, never the URL's userinfo;
// when MalformedUserinfo(url) (a list with users is one) they name no server. Pass the whole list, never one entry.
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
	var secure, unread bool       // unread: an entry is not an address, and it may be a piece of a password
	bad := MalformedUserinfo(url) // an entry may be a piece of a password: name no server
	for _, e := range strings.Split(url, ",") {
		if strings.TrimSpace(e) == "" {
			continue
		}
		scheme, hasScheme, host, _, ok := entryHost(e)
		switch scheme {
		case "tls", "wss", "nats", "ws":
			if !ok && strict && !bad { // a bad list is refused below, or its connection fails, with no part of it named
				return nil, false, badServer(e, host)
			}
			unread = unread || (!ok && strict)
		}
		switch scheme {
		case "tls", "wss":
			secure = true
		case "nats", "ws":
			if !skipEncryption {
				if bad {
					return nil, false, &PlainRefusalError{msg: "mash: refusing a plain connection: every mash connection requires TLS (the server is not named: the address holds a user or password); percent-encode a password; " + plainHint}
				}
				refusal := plainRefusal(scheme, host, e)
				if !hasScheme { // no scheme: not a server address (mash keeps the sentence it had)
					return nil, false, &BadServerError{Address: refusal.Address, msg: refusal.msg}
				}
				return nil, false, refusal
			}
			plain = true
		default:
			if bad {
				return nil, false, errors.New("mash: unsupported scheme in the server address (use tls://, or wss://, and percent-encode a password); the server is not named: the address holds a user or password; the fix is to use a tls:// URL with the server's certificate (MASH_CA or \"ca\" for a private CA)")
			}
			return nil, false, fmt.Errorf("mash: unsupported scheme %s for %q (use tls://, or wss://): the client would dial it as plain text; the fix is to use a tls:// URL with the server's certificate (MASH_CA or \"ca\" for a private CA)", quoteScheme(e, scheme), echo.Path(host))
		}
	}
	if unread { // no Address: the entry may be a piece of a password
		return nil, false, &BadServerError{msg: "mash: the server list holds an address that is not one (it is not named: the list holds a user or password): take the user and password out, or percent-encode the password; each address is tls://host:4222"}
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
