package natsauth_test

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/nats.go"

	"github.com/bogworks/mash/internal/config"
	"github.com/bogworks/mash/internal/natsauth"
	"github.com/bogworks/mash/internal/sap"
	"github.com/bogworks/mash/internal/testenv"
)

// A real nats-server accepts the connect, and its nonce passes the check.
func TestConnectsToRealServer(t *testing.T) {
	e := testenv.Start(t)
	creds, _ := e.Mint(t, sap.Address{Owner: "o", Group: "g", Instance: "x"})

	c, err := net.Dial("tcp", strings.TrimPrefix(e.URL, "nats://"))
	if err != nil {
		t.Fatal(err)
	}
	line, _ := bufio.NewReader(c).ReadString('\n')
	_ = c.Close()
	var info struct {
		Nonce string `json:"nonce"`
	}
	if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "INFO ")), &info); err != nil {
		t.Fatal(err)
	}
	if len(info.Nonce) != 15 {
		t.Fatalf("server nonce %q, want 15 characters", info.Nonce)
	}
	if err := natsauth.CheckNonce([]byte(info.Nonce)); err != nil {
		t.Fatal(err)
	}

	nc, err := nats.Connect(e.URL, nats.Timeout(15*time.Second), natsauth.UserCredentials(creds))
	if err != nil {
		t.Fatal(err)
	}
	nc.Close()
}

func TestTLSOptions(t *testing.T) {
	if n := len(natsauth.TLSOptions("", "", "")); n != 0 {
		t.Fatalf("no settings: %d options", n)
	}
	if n := len(natsauth.TLSOptions("ca.pem", "c.pem", "k.pem")); n != 2 {
		t.Fatalf("all settings: %d options, want 2", n)
	}
}

func TestTLSHint(t *testing.T) {
	for _, c := range []struct{ err, want string }{
		{"tls: failed to verify certificate: x509: certificate signed by unknown authority", `"ca"`},
		{"tls: failed to verify certificate: x509: certificate is valid for nats.example.com, not other.example.com", "name or address in the server setting"},
		{"x509: certificate is not valid for any names, but wanted to match 127.0.0.1", "name or address in the server setting"},
		// macOS: Go verifies through the platform, whose error is untyped text (crypto/x509/root_darwin.go)
		{"nats: tls error: tls: failed to verify certificate: x509: \u201c127.0.0.1\u201d certificate is not trusted", `"ca"`},
		{"remote error: tls: bad certificate", "tls_cert and tls_key"},
		{"remote error: tls: certificate required", "tls_cert and tls_key"},
	} {
		if got := natsauth.TLSHint(errors.New(c.err)); !strings.Contains(got.Error(), c.want) || !strings.Contains(got.Error(), c.err) {
			t.Errorf("natsauth.TLSHint(%q) = %q, want it to name %q", c.err, got, c.want)
		}
	}
	if got := natsauth.TLSHint(errors.New("x509: certificate is valid for a.example.com, not b.example.com")).Error(); strings.Contains(got, `"ca"`) {
		t.Errorf("a name mismatch must not advise setting ca: %q", got)
	}
	plain := errors.New("connection refused")
	if natsauth.TLSHint(plain) != plain {
		t.Error("a non-TLS error must pass through unchanged")
	}
}

func TestTLSHintClosedAfterHandshake(t *testing.T) {
	err := errors.New("nats: tls error: connection closed by remote after TLS handshake: write: broken pipe")
	if got := natsauth.TLSHint(err).Error(); !strings.Contains(got, "tls_cert") || !strings.Contains(got, "tls_key") {
		t.Fatalf("hint = %q", got)
	}
}

// fakeServer answers the NATS handshake and advertises connect_urls with a non-loopback address.
func fakeServer(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				fmt.Fprint(c, `INFO {"server_id":"x","version":"2.10.0","proto":1,"max_payload":1048576,"connect_urls":["192.0.2.7:4222"]}`+"\r\n")
				r := bufio.NewReader(c)
				for {
					line, err := r.ReadString('\n')
					if err != nil {
						return
					}
					if strings.HasPrefix(line, "PING") {
						fmt.Fprint(c, "PONG\r\n")
					}
				}
			}()
		}
	}()
	return "nats://" + ln.Addr().String()
}

func TestAdvertisedServersAreNotUsed(t *testing.T) {
	url := fakeServer(t)
	// control: without the option the advertised address is taken into the pool
	nc, err := nats.Connect(url, nats.Timeout(15*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if len(nc.DiscoveredServers()) == 0 {
		t.Fatal("control: the fake server's advertised address was not discovered")
	}
	nc.Close()

	opts, plain, err := natsauth.RequireTLS(url, true)
	if err != nil {
		t.Fatal(err)
	}
	if !plain {
		t.Error("a plain connection under the override is not reported as plain")
	}
	nc, err = nats.Connect(url, append(opts, nats.Timeout(15*time.Second))...)
	if err != nil {
		t.Fatal(err)
	}
	defer nc.Close()
	if d := nc.DiscoveredServers(); len(d) != 0 {
		t.Errorf("discovered servers %v, want none", d)
	}
	for _, s := range nc.Servers() {
		if strings.Contains(s, "192.0.2.7") {
			t.Errorf("the pool holds the advertised address: %v", nc.Servers())
		}
	}
	for _, u := range []string{url, "tls://example.com:4222"} {
		opts, _, err := natsauth.RequireTLS(u, true)
		if err != nil {
			t.Fatal(err)
		}
		if o := optionsOf(t, opts); !o.IgnoreDiscoveredServers {
			t.Errorf("%s: discovered servers are not ignored", u)
		}
	}
}

func optionsOf(t *testing.T, opts []nats.Option) nats.Options {
	t.Helper()
	var o nats.Options
	for _, f := range opts {
		if err := f(&o); err != nil {
			t.Fatal(err)
		}
	}
	return o
}

func TestRequireTLS(t *testing.T) {
	for _, tc := range []struct {
		url      string
		override bool
		wantErr  string // "" = accepted
		secure   bool   // the options force TLS
		plain    bool   // the URL has a plain entry the override let through
	}{
		{"tls://example.com:4222", false, "", true, false},
		{"tls://127.0.0.1:4222", false, "", true, false},
		{"tls://localhost:4222", false, "", true, false},
		{"wss://[::1]:443", false, "", true, false},
		{"tls://a.example.com:4222,tls://b.example.com:4222", false, "", true, false},
		{"tls://example.com:4222", true, "", true, false},
		{"nats://127.0.0.1:4222", false, "refusing a plain nats:// connection to \"127.0.0.1\"", false, false},
		{"nats://localhost:4222", false, "refusing a plain nats:// connection to \"localhost\"", false, false},
		{"nats://[::1]:4222", false, "refusing a plain nats:// connection to \"::1\"", false, false},
		{"nats://example.com:4222", false, "refusing a plain nats:// connection to \"example.com\"", false, false},
		{"ws://example.com:80", false, "refusing a plain ws://", false, false},
		{"example.com:4222", false, "refusing a plain nats://", false, false},
		{"127.0.0.1:4222", false, "refusing a plain nats://", false, false},
		{"foo://example.com:4222", false, "unsupported scheme \"foo\"", false, false},
		{"foo://127.0.0.1:4222", true, "unsupported scheme \"foo\"", false, false},
		{"tls://a.example.com:4222,nats://b.example.com:4222", false, "refusing a plain nats:// connection to \"b.example.com\"", false, false},
		{"nats://127.0.0.1:4222,tls://example.com:4222", false, "refusing a plain nats://", false, false},
		{"nats://127.0.0.1:4222", true, "", false, true},
		{"nats://localhost:4222", true, "", false, true},
		{"nats://[::1]:4222", true, "", false, true},
		{"nats://example.com:4222", true, "", false, true},
		{"ws://example.com:80", true, "", false, true},
		{"example.com:4222", true, "", false, true},
		{"tls://a.example.com:4222,nats://b.example.com:4222", true, "", false, true},
		{"nats://x.example.com:4222,nats://y.example.com:4222", true, "", false, true},
	} {
		opts, plain, err := natsauth.RequireTLS(tc.url, tc.override)
		if tc.wantErr != "" {
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("%s override=%v: err %v, want %q", tc.url, tc.override, err, tc.wantErr)
			}
			if err != nil && (opts != nil || plain) {
				t.Errorf("%s: a refusal returned options or plain", tc.url)
			}
			if err != nil && !strings.Contains(tc.wantErr, "unsupported") && !strings.Contains(err.Error(), "MASH_DANGEROUSLY_SKIP_NATS_ENCRYPTION=1") {
				t.Errorf("%s: refusal does not name MASH_DANGEROUSLY_SKIP_NATS_ENCRYPTION: %v", tc.url, err)
			}
			if err != nil && !strings.Contains(err.Error(), `"ca"`) {
				t.Errorf("%s: refusal does not name the fix: %v", tc.url, err)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s override=%v: %v", tc.url, tc.override, err)
			continue
		}
		o := optionsOf(t, opts)
		if o.Secure != tc.secure {
			t.Errorf("%s override=%v: Secure = %v, want %v", tc.url, tc.override, o.Secure, tc.secure)
		}
		if !o.IgnoreDiscoveredServers || o.CustomDialer != nil {
			t.Errorf("%s: IgnoreDiscoveredServers = %v, CustomDialer set = %v", tc.url, o.IgnoreDiscoveredServers, o.CustomDialer != nil)
		}
		if plain != tc.plain {
			t.Errorf("%s override=%v: plain = %v, want %v", tc.url, tc.override, plain, tc.plain)
		}
	}
}

func TestRequireTLSNeverPrintsUserinfo(t *testing.T) {
	for _, url := range []string{"nats://user:s3cret@example.com:4222", "ws://tok3n@127.0.0.1:80", "foo://user:s3cret@example.com:4222"} {
		_, _, err := natsauth.RequireTLS(url, false)
		if err == nil {
			t.Fatalf("%s accepted", url)
		}
		for _, secret := range []string{"s3cret", "tok3n", "user:"} {
			if strings.Contains(err.Error(), secret) {
				t.Errorf("%s: error carries userinfo: %v", url, err)
			}
		}
	}
	if _, plain, err := natsauth.RequireTLS("nats://user:s3cret@example.com:4222", true); err != nil || !plain {
		t.Errorf("override: plain %v, err %v", plain, err)
	}
}

func TestNoServersHint(t *testing.T) {
	for _, err := range []error{nats.ErrNoServers, fmt.Errorf("wrapped: %w", nats.ErrNoServers), errors.New("nats: no servers available for connection")} {
		got := natsauth.NoServersHint(err).Error()
		if !strings.Contains(got, "no servers available for connection") || !strings.HasSuffix(got, "(check MASH_SERVER and that at least one listed server is up)") {
			t.Errorf("hint = %q", got)
		}
		if again := natsauth.NoServersHint(natsauth.NoServersHint(err)).Error(); again != got {
			t.Errorf("not idempotent: %q", again)
		}
	}
	plain := errors.New("connection refused")
	if natsauth.NoServersHint(plain) != plain || natsauth.NoServersHint(nil) != nil {
		t.Error("another error must pass through unchanged")
	}
}

// A refusal of an address is typed: mashctl says it in its own words, and mash keeps the sentence it had.
func TestRequireTLSTypedRefusals(t *testing.T) {
	for _, tc := range []struct {
		url      string
		override bool
		bad      bool   // BadServerError; otherwise NotEncryptedError
		address  string // the entry the error names, password masked
		hostPort string // for the hint of a NotEncryptedError
	}{
		{"notaurl", false, true, "notaurl", ""},
		{"127.0.0.1:4222", false, true, "127.0.0.1:4222", ""},
		{"tls://", false, true, "tls://", ""},
		{"tls://:4222", true, true, "tls://:4222", ""},
		{"nats://h:0", true, true, "nats://h:0", ""},
		{"tls://h:4222x", false, true, "tls://h:4222x", ""},
		{"tls://a b:4222", false, true, "tls://a b:4222", ""},
		{"ws://example.com:80", false, false, "ws://example.com:80", "example.com:80"},
		{"nats://127.0.0.1:4222", false, false, "nats://127.0.0.1:4222", "127.0.0.1:4222"},
		{"nats://u:s3cret@example.com", false, false, "nats://***@example.com", "example.com:4222"},
		{"ws://[::1]:80", false, false, "ws://[::1]:80", "[::1]:80"},
		{"tls://a.example.com:4222, nats://b.example.com:4222", false, false, "nats://b.example.com:4222", "b.example.com:4222"},
		{"tls://a.example.com:4222,notaurl", false, true, "notaurl", ""},
	} {
		_, _, err := natsauth.RequireTLS(tc.url, tc.override)
		var bad *natsauth.BadServerError
		var plain *natsauth.NotEncryptedError
		switch {
		case tc.bad && errors.As(err, &bad):
			if bad.Address != tc.address {
				t.Errorf("%s: address %q, want %q", tc.url, bad.Address, tc.address)
			}
		case !tc.bad && errors.As(err, &plain):
			if plain.Address != tc.address || natsauth.HostPort(plain.Address) != tc.hostPort {
				t.Errorf("%s: address %q host:port %q, want %q %q", tc.url, plain.Address, natsauth.HostPort(plain.Address), tc.address, tc.hostPort)
			}
		default:
			t.Errorf("%s: err %v (%T), want bad=%v", tc.url, err, err, tc.bad)
			continue
		}
		if strings.Contains(err.Error(), "s3cret") {
			t.Errorf("%s: the text carries the password: %v", tc.url, err)
		}
	}
	// with the override, a scheme-less host is allowed as before
	if _, plain, err := natsauth.RequireTLS("notaurl", true); err != nil || !plain {
		t.Errorf("override: notaurl: plain %v, err %v", plain, err)
	}
	// tls:// and wss:// with a good address, and other schemes, are as before
	for _, u := range []string{"tls://h.example.com", "wss://h.example.com:443", "tls://[::1]:4222"} {
		if _, _, err := natsauth.RequireTLS(u, false); err != nil {
			t.Errorf("%s: %v", u, err)
		}
	}
	// leading zeros in a port are a port
	if _, _, err := natsauth.RequireTLS("tls://127.0.0.1:04222", false); err != nil {
		t.Errorf("leading zero: %v", err)
	}
	// mash's reading accepts a tls:// or wss:// entry as given, and refuses a plain one as plain
	for _, u := range []string{"tls://h:99999", "tls://a b", "tls://", "wss://h:0"} {
		if _, _, err := natsauth.RequireTLSAsMash(u, false); err != nil {
			t.Errorf("as mash %s: %v", u, err)
		}
	}
	if _, _, err := natsauth.RequireTLSAsMash("nats://h:99999", false); err == nil || !strings.Contains(err.Error(), "refusing a plain nats://") {
		t.Errorf("as mash nats://h:99999: %v", err)
	}
	if _, _, err := natsauth.RequireTLS("foo://h:4222", false); err == nil || !strings.Contains(err.Error(), "unsupported scheme") {
		t.Errorf("foo://: %v", err)
	}
}

// The mask in an error is the one every other message uses.
func TestMaskEntryMatchesRedactURL(t *testing.T) {
	for _, u := range []string{"nats://user:pw@host:4222", "user:pw@host:4222", "tls://host:4222", "nats://a@b@host/x@y", "host"} {
		_, _, err := natsauth.RequireTLS(u, false)
		var bad *natsauth.BadServerError
		var plain *natsauth.NotEncryptedError
		got := ""
		switch {
		case errors.As(err, &bad):
			got = bad.Address
		case errors.As(err, &plain):
			got = plain.Address
		default:
			if err != nil || config.RedactURL(u) != u {
				t.Errorf("%s: err %v, want an address error or none with the text unchanged", u, err)
			}
			continue
		}
		if want := config.RedactURL(u); got != want {
			t.Errorf("%s: %q, want %q", u, got, want)
		}
	}
}
