// Package testenv runs an in-process nats-server in operator mode for
// integration tests. It mirrors production: an operator, a system account,
// and account MASH with JetStream, whose users are issued by MASH's signing
// key and carry mash's real permission template.
package testenv

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bogworks/mash/internal/natsauth"
	"github.com/nats-io/jwt/v2"
	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nkeys"

	"github.com/bogworks/mash/internal/admin"
	"github.com/bogworks/mash/internal/sap"
)

// Owner is the SAP owner used in tests.
const Owner = "o"

// connectTimeout bounds a test client's connect handshake. nats.go's default is 2 s, which a loaded CI runner can
// exceed ("read tcp ...: i/o timeout", #1084); the tests' other local connects use 15 s too.
const connectTimeout = 15 * time.Second

// Env is one running test server and its keys.
type Env struct {
	URL         string
	Owner       string
	Account     string // MASH account public key
	AdminCreds  string // path of the admin's creds file
	AccountSeed string // path of the MASH account identity seed file (0600), as ctlkeys.ImportAccount takes

	CAFile, ClientCert, ClientKey string // PEM paths, set when the server runs with TLS (the client pair only if it requires one)

	srv    *server.Server
	maxPay int32
	tls    bool
	verify bool

	serverCert, serverKey string
	sysPub                string
	port                  int
	dir                   string
	acctSK                nkeys.KeyPair
	opKP                  nkeys.KeyPair
	operator              *jwt.OperatorClaims
	resolver              *server.MemAccResolver
}

// must panics on error; inside a test the panic fails that test.
func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

// Options shape the server for tests of a hosted service's limits. The zero value is the default server.
type Options struct {
	// MaxPayload is the server's max_payload in bytes; 0 keeps nats-server's default (1 MiB).
	MaxPayload int32
	// RequireMaxBytes makes the MASH account refuse a stream or bucket config with no MaxBytes, as Synadia's
	// accounts do (err_code 10113).
	RequireMaxBytes bool
	// TLS serves tls://127.0.0.1 with a certificate from a throwaway CA, whose PEM is Env.CAFile.
	TLS bool
	// RequireClientCert (with TLS) makes the server verify client certificates; Env.ClientCert and Env.ClientKey
	// are one the CA signed.
	RequireClientCert bool
}

// Start launches the server; it is shut down when the test ends.
func Start(t *testing.T) *Env { t.Helper(); return StartWith(t, Options{}) }

// StartWith is Start with options.
func StartWith(t *testing.T, o Options) *Env {
	t.Helper()
	e, err := launch(t.TempDir(), o)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(e.Shutdown)
	return e
}

// Launch is Start without a test: the release check drives real mash binaries against the same server. dir holds the
// server's store and creds files and is the caller's to remove; stop shuts the server down.
func Launch(dir string) (e *Env, stop func(), err error) {
	e, err = launch(dir, Options{})
	if err != nil {
		return nil, nil, err
	}
	return e, e.Shutdown, nil
}

func launch(dir string, o Options) (*Env, error) {
	opKP := must(nkeys.CreateOperator())
	opPub := must(opKP.PublicKey())
	oc := jwt.NewOperatorClaims(opPub)
	oc.Name = "test-operator"
	opJWT := must(oc.Encode(opKP))
	op := must(jwt.DecodeOperatorClaims(opJWT))

	resolver := &server.MemAccResolver{}
	account := func(name string, js bool) (nkeys.KeyPair, string, nkeys.KeyPair, error) {
		kp := must(nkeys.CreateAccount())
		pub := must(kp.PublicKey())
		sk := must(nkeys.CreateAccount())
		skPub := must(sk.PublicKey())
		ac := jwt.NewAccountClaims(pub)
		ac.Name = name
		ac.SigningKeys.Add(skPub)
		if js {
			ac.Limits.JetStreamLimits = jwt.JetStreamLimits{DiskStorage: 256 << 20, MemoryStorage: 64 << 20, Streams: 50, Consumer: 100,
				MaxBytesRequired: o.RequireMaxBytes}
		}
		tok := must(ac.Encode(opKP))
		return kp, pub, sk, resolver.Store(pub, tok)
	}
	_, sysPub, _, err := account("SYS", false)
	if err != nil {
		return nil, err
	}
	mashKP, mashPub, mashSK, err := account("MASH", true)
	if err != nil {
		return nil, err
	}
	mashSeed := must(mashKP.Seed())
	seedPath := filepath.Join(dir, "mash-account.nk")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	if err := os.WriteFile(seedPath, append(mashSeed, '\n'), 0o600); err != nil {
		return nil, err
	}

	e := &Env{Owner: Owner, Account: mashPub, AccountSeed: seedPath, dir: dir, acctSK: mashSK, operator: op, opKP: opKP, resolver: resolver, maxPay: o.MaxPayload, tls: o.TLS, verify: o.RequireClientCert}
	if o.TLS {
		if err := e.setupTLS(dir, o); err != nil {
			return nil, err
		}
	}
	e.sysPub, e.port = sysPub, -1
	if err := e.start(); err != nil {
		return nil, err
	}

	var full jwt.Permissions // admin: unrestricted within MASH
	if e.AdminCreds, _, err = e.mint("admin", full); err != nil {
		e.Shutdown()
		return nil, err
	}
	return e, nil
}

func (e *Env) start() error {
	// NewServer mutates its options, so each start builds fresh ones.
	opts := &server.Options{
		Host:             "127.0.0.1",
		Port:             e.port,
		JetStream:        true,
		StoreDir:         filepath.Join(e.dir, "js"),
		TrustedOperators: []*jwt.OperatorClaims{e.operator},
		AccountResolver:  e.resolver,
		SystemAccount:    e.sysPub,
		NoLog:            true,
		NoSigs:           true,
		MaxPayload:       e.maxPay,
		AuthTimeout:      30, // seconds; the default 2 s drops a CONNECT that a loaded runner is slow to send
		// By default the server's first PING is due 2 s after it reads CONNECT, whether or not it has answered the
		// client's own PING. A loaded runner that takes longer to get there sends PING before PONG, and nats.go fails
		// the connect (#2951). This puts the first PING a PingInterval (2 minutes) out.
		DisableShortFirstPing: true,
	}
	if e.tls {
		tc, err := server.GenTLSConfig(&server.TLSConfigOpts{CertFile: e.serverCert, KeyFile: e.serverKey, CaFile: e.CAFile, Verify: e.verify, Timeout: 5})
		if err != nil {
			return err
		}
		opts.TLSConfig, opts.TLSTimeout, opts.TLSVerify = tc, 5, e.verify
	}
	s, err := server.NewServer(opts)
	if err != nil {
		return err
	}
	go s.Start()
	if !s.ReadyForConnections(10 * time.Second) {
		s.Shutdown()
		return errors.New("nats-server did not start")
	}
	e.srv = s
	e.URL = s.ClientURL()
	envs.Store(e.URL, e)
	e.port = s.Addr().(*net.TCPAddr).Port
	return nil
}

// Restart stops the server and starts it again on the same port and store.
func (e *Env) Restart(t *testing.T) {
	t.Helper()
	e.srv.Shutdown()
	e.srv.WaitForShutdown()
	if err := e.start(); err != nil {
		t.Fatal(err)
	}
}

// Revoke revokes a user key in the MASH account the way mashctl's revocation does: the account claims gain a
// revocation for the key dated now, and the server drops that user's connections and refuses it from then on.
func (e *Env) Revoke(t *testing.T, userPub string) {
	t.Helper()
	e.RevokeAt(t, userPub, time.Now())
}

// RevokeAt is Revoke with the revocation dated at: the server refuses a credential for the key issued at or before it
// and drops a connection signed in with one, and accepts one issued after it.
func (e *Env) RevokeAt(t *testing.T, userPub string, at time.Time) {
	t.Helper()
	e.updateAccount(t, func(ac *jwt.AccountClaims) { ac.RevokeAt(userPub, at) })
}

// AddSigningKey adds a signing key to the MASH account, beside SigningKey.
func (e *Env) AddSigningKey(t *testing.T) nkeys.KeyPair {
	t.Helper()
	kp := must(nkeys.CreateAccount())
	pub := must(kp.PublicKey())
	e.updateAccount(t, func(ac *jwt.AccountClaims) { ac.SigningKeys.Add(pub) })
	return kp
}

func (e *Env) updateAccount(t *testing.T, change func(*jwt.AccountClaims)) {
	t.Helper()
	cur, err := e.resolver.Fetch(e.Account)
	if err != nil {
		t.Fatal(err)
	}
	ac, err := jwt.DecodeAccountClaims(cur)
	if err != nil {
		t.Fatal(err)
	}
	change(ac)
	tok, err := ac.Encode(e.opKP)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.resolver.Store(e.Account, tok); err != nil {
		t.Fatal(err)
	}
	acc, err := e.srv.LookupAccount(e.Account)
	if err != nil {
		t.Fatal(err)
	}
	e.srv.UpdateAccountClaims(acc, ac)
}

// AccountKey is the MASH account's identity key, which signs the directory's entries.
func (e *Env) AccountKey() admin.AccountKey {
	return admin.AccountKey{Public: e.Account, Open: func() (nkeys.KeyPair, error) {
		seed, err := os.ReadFile(e.AccountSeed)
		if err != nil {
			return nil, err
		}
		return nkeys.FromSeed(bytes.TrimSpace(seed))
	}}
}

// SigningKey is the MASH account's signing key, which issues the endpoint users. A test uses it to forge a credential
// that is validly signed but for another key, name or time.
func (e *Env) SigningKey(t *testing.T) nkeys.KeyPair {
	t.Helper()
	return e.acctSK
}

// Reissue is a user JWT for userPub named name with the permissions of the creds file credsPath, signed by the
// account's signing key as mint does and issued at iat (unix seconds): a renewed credential of that endpoint.
func (e *Env) Reissue(t *testing.T, credsPath, name string, iat int64) string {
	t.Helper()
	raw, err := os.ReadFile(credsPath)
	if err != nil {
		t.Fatal(err)
	}
	cur, err := jwt.ParseDecoratedJWT(raw)
	if err != nil {
		t.Fatal(err)
	}
	old, err := jwt.DecodeUserClaims(cur)
	if err != nil {
		t.Fatal(err)
	}
	uc := jwt.NewUserClaims(old.Subject)
	uc.Name = name
	uc.IssuerAccount = e.Account
	uc.Permissions = old.Permissions
	tok := must(uc.Encode(e.acctSK))
	return e.SetIssuedAt(t, tok, iat)
}

// SetIssuedAt re-signs tok with its issued-at set to iat and the account's signing key: Encode stamps the current time.
func (e *Env) SetIssuedAt(t *testing.T, tok string, iat int64) string {
	t.Helper()
	return e.SetIssuedAtBy(t, e.acctSK, tok, iat)
}

// SetIssuedAtBy is SetIssuedAt signed by signer: a test forges a JWT of another account with it.
func (e *Env) SetIssuedAtBy(t *testing.T, signer nkeys.KeyPair, tok string, iat int64) string {
	t.Helper()
	parts := strings.Split(tok, ".")
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		t.Fatal(err)
	}
	var claims map[string]any
	if err := json.Unmarshal(payload, &claims); err != nil {
		t.Fatal(err)
	}
	claims["iat"] = iat
	payload, _ = json.Marshal(claims)
	input := parts[0] + "." + base64.RawURLEncoding.EncodeToString(payload)
	sig, err := signer.Sign([]byte(input))
	if err != nil {
		t.Fatal(err)
	}
	return input + "." + base64.RawURLEncoding.EncodeToString(sig)
}

// Shutdown stops the server without restarting it.
func (e *Env) Shutdown() {
	envs.CompareAndDelete(e.URL, e)
	e.srv.Shutdown()
	e.srv.WaitForShutdown()
}

// Mint issues an endpoint user with mash's permission template and writes
// its creds file. It returns the creds path and the user public key.
func (e *Env) Mint(t *testing.T, a sap.Address) (string, string) {
	t.Helper()
	return e.minted(t, a.Flat(), *admin.Permissions(a))
}

// MintRaw issues a user with arbitrary permissions (for negative tests).
func (e *Env) MintRaw(t *testing.T, name string, p jwt.Permissions) (string, string) {
	t.Helper()
	return e.minted(t, name, p)
}

func (e *Env) minted(t *testing.T, name string, p jwt.Permissions) (string, string) {
	t.Helper()
	path, pub, err := e.mint(name, p)
	if err != nil {
		t.Fatal(err)
	}
	return path, pub
}

func (e *Env) mint(name string, p jwt.Permissions) (string, string, error) {
	ukp := must(nkeys.CreateUser())
	upub := must(ukp.PublicKey())
	seed := must(ukp.Seed())
	uc := jwt.NewUserClaims(upub)
	uc.Name = name
	uc.IssuerAccount = e.Account
	uc.Permissions = p
	tok := must(uc.Encode(e.acctSK))
	creds := must(jwt.FormatUserConfig(tok, seed))
	path := filepath.Join(e.dir, fmt.Sprintf("%s-%s.creds", name, upub[:8]))
	if err := os.WriteFile(path, creds, 0o600); err != nil {
		return "", "", err
	}
	return path, upub, nil
}

// MintEndpoint is Mint without a test.
func (e *Env) MintEndpoint(a sap.Address) (creds, userPub string, err error) {
	return e.mint(a.Flat(), *admin.Permissions(a))
}

// Conn connects with a creds file; it is closed when the test ends.
func (e *Env) Conn(t *testing.T, creds string) *nats.Conn {
	t.Helper()
	nc, err := nats.Connect(e.URL, append(natsauth.TLSOptions(e.CAFile, e.ClientCert, e.ClientKey), natsauth.UserCredentials(creds), nats.Timeout(connectTimeout))...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(nc.Close)
	return nc
}

// ConnAs connects as endpoint name, using its private inbox prefix.
func (e *Env) ConnAs(t *testing.T, creds, name string) *nats.Conn {
	t.Helper()
	prefix := "_INBOX." + name
	if a, err := sap.AddressFromFlat(name); err == nil {
		prefix = a.InboxPrefix()
	}
	nc, err := nats.Connect(e.URL, append(natsauth.TLSOptions(e.CAFile, e.ClientCert, e.ClientKey), natsauth.UserCredentials(creds), nats.CustomInboxPrefix(prefix), nats.Timeout(connectTimeout))...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(nc.Close)
	return nc
}

// Connections is the number of client connections the server holds now.
func (e *Env) Connections() int { return e.srv.NumClients() }

// ConnNames is the name each client connection announced to the server, as /connz shows it.
func (e *Env) ConnNames(t *testing.T) []string {
	t.Helper()
	cz, err := e.srv.Connz(&server.ConnzOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, c := range cz.Conns {
		names = append(names, c.Name)
	}
	return names
}

// Traffic is the server's running totals of messages and bytes received from and sent to its clients.
func (e *Env) Traffic() (inMsgs, outMsgs, inBytes, outBytes int64) {
	v, err := e.srv.Varz(nil)
	if err != nil {
		return 0, 0, 0, 0
	}
	return v.InMsgs, v.OutMsgs, v.InBytes, v.OutBytes
}

// MintUser issues a user whose publish and subscribe allow lists are exactly pub and sub, and returns its .creds
// bytes and public key. Nothing is written to disk. It is what a fake Synadia hands out for a user it was asked to
// create with those lists.
func (e *Env) MintUser(pub, sub []string) (creds []byte, userPub string, err error) {
	var p jwt.Permissions
	p.Pub.Allow.Add(pub...)
	p.Sub.Allow.Add(sub...)
	return e.MintUserWith(p, nil)
}

// MintUserWith is MintUser for a full permission set (deny lists, a response permission) and, if limits is not nil,
// the user's limits (otherwise unlimited, as a user created with -1 limits has).
func (e *Env) MintUserWith(p jwt.Permissions, limits *jwt.NatsLimits) (creds []byte, userPub string, err error) {
	return e.MintUserMod(p, limits, nil)
}

// MintUserMod is MintUserWith that lets mod change the claims (connection types, source CIDRs, times) before signing.
func (e *Env) MintUserMod(p jwt.Permissions, limits *jwt.NatsLimits, mod func(*jwt.UserClaims)) (creds []byte, userPub string, err error) {
	ukp, err := nkeys.CreateUser()
	if err != nil {
		return nil, "", err
	}
	userPub, err = ukp.PublicKey()
	if err != nil {
		return nil, "", err
	}
	seed, err := ukp.Seed()
	if err != nil {
		return nil, "", err
	}
	uc := jwt.NewUserClaims(userPub)
	uc.Name = "minted-user"
	uc.IssuerAccount = e.Account
	uc.Permissions = p
	if limits != nil {
		uc.NatsLimits = *limits
	}
	if mod != nil {
		mod(uc)
	}
	tok, err := uc.Encode(e.acctSK)
	if err != nil {
		return nil, "", err
	}
	creds, err = jwt.FormatUserConfig(tok, seed)
	return creds, userPub, err
}
