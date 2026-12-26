package endpoint

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nats-io/nats.go"

	"github.com/bogworks/mash/internal/config"
	"github.com/bogworks/mash/internal/natsauth"
	"github.com/bogworks/mash/internal/testenv"
)

func refusedCfg(t *testing.T) (config.Config, string) {
	t.Helper()
	cfg := config.Config{Owner: "acme", Group: "demo", Name: "bob", StateDir: t.TempDir()}
	d, err := SpoolDir(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return cfg, d
}

// The count of refused unverified messages is what the file holds; anything else, or no file, is none.
func TestRefusedCount(t *testing.T) {
	cfg, dir := refusedCfg(t)
	if n := RefusedCount(cfg); n != 0 {
		t.Fatalf("no file: %d", n)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	for body, want := range map[string]int{"3\n": 3, "12": 12, " 7 \n": 7, "0": 0, "": 0, "many": 0, "-2": 0, "1.5": 0, "5\n6\n": 0, "\x00\xff": 0} {
		if err := os.WriteFile(filepath.Join(dir, RefusedFile), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if n := RefusedCount(cfg); n != want {
			t.Errorf("%q: %d, want %d", body, n, want)
		}
	}
	if n := RefusedCount(config.Config{}); n != 0 {
		t.Errorf("no endpoint: %d", n)
	}
}

// The contract with the writer (S7's refusing serve): the file is "refused-unverified" in the endpoint's spool directory,
// one decimal number, and the reader finds it where SpoolDir says. A fixed name: the writer is built against it.
func TestRefusedFileContract(t *testing.T) {
	if RefusedFile != "refused-unverified" {
		t.Fatalf("the file is %q", RefusedFile)
	}
	cfg, dir := refusedCfg(t)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "refused-unverified"), []byte("3\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if n := RefusedCount(cfg); n != 3 {
		t.Fatalf("a writer that follows the contract: %d", n)
	}
	// the file of another endpoint is not this one's
	other := cfg
	other.Name = "carol"
	if n := RefusedCount(other); n != 0 {
		t.Fatalf("another endpoint: %d", n)
	}
}

// The failures CheckServer tells apart, from the errors a TLS connection gives.
func TestClassifyServerError(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want error
	}{
		{"unknown authority", x509.UnknownAuthorityError{}, ErrServerCertUntrusted},
		{"wrapped unknown authority", fmt.Errorf("tls: failed to verify certificate: %w", x509.UnknownAuthorityError{}), ErrServerCertUntrusted},
		{"hostname", x509.HostnameError{Certificate: &x509.Certificate{}, Host: "h"}, certNameKind},
		{"hostname text", errors.New("x509: certificate is valid for a.test, not h"), certNameKind},
		{"no IP SANs text", errors.New("x509: cannot validate certificate for 127.0.0.1 because it doesn't contain any IP SANs"), certNameKind},
		{"expired", x509.CertificateInvalidError{Reason: x509.Expired}, ErrServerCertUntrusted},
		{"x509 text", errors.New("x509: certificate has expired"), ErrServerCertUntrusted},
		{"record header", tls.RecordHeaderError{Msg: "first record does not look like a TLS handshake"}, ErrServerNotTLS},
		{"record header text", errors.New("tls: first record does not look like a TLS handshake"), ErrServerNotTLS},
		{"plain nats server", nats.ErrSecureConnWanted, ErrServerNotTLS},
		{"client cert refused", errors.New("remote error: tls: bad certificate"), ErrServerRefusedClientCert},
		{"nothing listens", errors.New("dial tcp 127.0.0.1:1: connect: connection refused"), nil},
	} {
		if got := classifyServerError(tc.err); got != tc.want {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
	}
	e := &ServerError{Kind: ErrServerNotTLS, Err: errors.New("mash: connect x: boom")}
	if !errors.Is(e, ErrServerNotTLS) || errors.Is(e, ErrServerCertUntrusted) || e.Error() != "mash: connect x: boom" {
		t.Errorf("ServerError: %v", e)
	}
}

// TLSFailure tells a TLS failure from another one, also through the wrapping of a failed connect.
func TestTLSFailure(t *testing.T) {
	t.Parallel()
	if got := TLSFailure(fmt.Errorf("mash: connect x: %w", x509.UnknownAuthorityError{})); !errors.Is(got, ErrServerCertUntrusted) {
		t.Errorf("unknown authority: %v", got)
	}
	if got := TLSFailure(fmt.Errorf("mash: connect x: %w", nats.ErrSecureConnWanted)); !errors.Is(got, ErrServerNotTLS) {
		t.Errorf("plain server: %v", got)
	}
	for _, err := range []error{nil, context.DeadlineExceeded, nats.ErrNoServers} {
		if got := TLSFailure(err); got != nil {
			t.Errorf("%v: %v, want nil", err, got)
		}
	}
}

// CheckServer says a server answered when something speaks NATS and asks for credentials (or accepts none), and says
// the server did not answer when nothing listens; a plain URL is refused before anything is dialled.
func TestCheckServer(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close() // nothing listens there now
	cfg := config.Config{URL: "tls://" + addr, Name: "bob", Owner: "acme", Group: "demo"}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := CheckServer(ctx, cfg); err == nil {
		t.Fatal("a closed port answered")
	}
	cfg.URL = "nats://" + addr
	if err := CheckServer(ctx, cfg); err == nil || !strings.Contains(err.Error(), "MASH_DANGEROUSLY_SKIP_NATS_ENCRYPTION") {
		t.Fatalf("a plain URL with no override: %v", err)
	}
}

// A certificate from a trusted CA that lacks the dialed name is its own kind, still an untrusted-certificate failure
// for every caller that tests that, and its text is the one sentence with the name and what the certificate covers.
func TestCheckServerNameMismatch(t *testing.T) {
	for _, tc := range []struct {
		dns    []string
		covers string
	}{
		{[]string{"nats.test"}, "(it covers nats.test)"},
		{nil, "(it lists no names)"},
	} {
		url, ca := testenv.SANMissServer(t, tc.dns...)
		cfg := config.Config{URL: url, TLSCA: ca, Name: "bob", Owner: "acme", Group: "demo"}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		err := CheckServer(ctx, cfg)
		cancel()
		if !errors.Is(err, ErrServerCertName) || !errors.Is(err, ErrServerCertUntrusted) {
			t.Fatalf("%v: err = %v, want both name and untrusted kinds", tc.dns, err)
		}
		want := `the server's certificate does not cover "127.0.0.1" ` + tc.covers +
			`: if this is the server you expect, dial a name it covers, or reissue the certificate to include "127.0.0.1"`
		if !strings.HasSuffix(err.Error(), want) || strings.Count(err.Error(), "x509") != 0 {
			t.Errorf("%v: err = %q, want it to end with %q and carry no raw x509 text", tc.dns, err, want)
		}
		var ne *natsauth.CertNameError
		if !errors.As(err, &ne) || ne.Host != "127.0.0.1" {
			t.Errorf("%v: no CertNameError for the host in %v", tc.dns, err)
		}
	}
}

// Go checks the name before the chain, so a server with an untrusted CA and a wrong name reports the name. The text
// must not call the certificate trusted, and its advice stays conditional on this being the expected server.
func TestCheckServerWrongCAAndWrongName(t *testing.T) {
	url, _ := testenv.SANMissServer(t, "evil.test")
	_, otherCA := testenv.SANMissServer(t, "other.test") // a CA that did not sign the server's certificate
	cfg := config.Config{URL: url, TLSCA: otherCA, Name: "bob", Owner: "acme", Group: "demo"}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	err := CheckServer(ctx, cfg)
	if err == nil {
		t.Fatal("want a failure")
	}
	if strings.Contains(err.Error(), "is trusted") || strings.Contains(err.Error(), "CA is trusted") {
		t.Errorf("the text claims trust: %q", err)
	}
	if !strings.Contains(err.Error(), "if this is the server you expect") {
		t.Errorf("the advice is not conditional: %q", err)
	}
}

// A plain TCP stand-in for a NATS server: it sends an INFO that asks for a signed nonce, records the CONNECT line, and
// refuses it, as a real server does.
func connectRecorder(t *testing.T) (url string, connects func() []string) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	var mu sync.Mutex
	var got []string
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				fmt.Fprintf(c, "INFO {\"server_id\":\"x\",\"version\":\"2.10.0\",\"host\":\"127.0.0.1\",\"port\":4222,\"auth_required\":true,\"nonce\":\"abcdefghijklmnop\",\"max_payload\":1048576,\"proto\":1}\r\n")
				line, err := bufio.NewReader(c).ReadString('\n')
				if err != nil {
					return
				}
				mu.Lock()
				got = append(got, line)
				mu.Unlock()
				fmt.Fprintf(c, "-ERR 'Authorization Violation'\r\n")
			}()
		}
	}()
	return "nats://" + ln.Addr().String(), func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), got...)
	}
}

// With a usable creds file the probe signs in (a server never sees a connection without credentials from it), and a
// refusal is still an answer; with no usable creds file it connects without, and that is an answer too.
func TestCheckServerSignsInWhenItCan(t *testing.T) {
	f := newFixture(t, "a")
	url, connects := connectRecorder(t)
	cfg := f.cfg("a")
	cfg.URL = url
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := CheckServer(ctx, cfg); err != nil {
		t.Fatalf("a server that refused the sign-in: %v", err)
	}
	got := connects()
	if len(got) != 1 || !strings.Contains(got[0], `"jwt"`) || !strings.Contains(got[0], `"sig"`) || !strings.Contains(got[0], `"mash doctor"`) {
		t.Fatalf("want one CONNECT with a JWT and a signature, got %q", got)
	}
	for name, creds := range map[string]string{"none": "", "missing": filepath.Join(t.TempDir(), "no.creds")} {
		cfg.Creds = creds
		before := len(connects())
		if err := CheckServer(ctx, cfg); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		got = connects()
		if len(got) != before+1 || strings.Contains(got[before], `"jwt"`) {
			t.Fatalf("%s: want one CONNECT without a JWT, got %q", name, got[before:])
		}
	}
	// the real server accepts the creds: a connection that is made is an answer
	if err := CheckServer(ctx, f.cfg("a")); err != nil {
		t.Fatalf("real server: %v", err)
	}
}
