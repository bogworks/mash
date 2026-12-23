package natsauth_test

import (
	"bufio"
	"crypto/x509"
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
		// macOS: Go verifies through the platform, whose error is untyped text (crypto/x509/root_darwin.go)
		{"nats: tls error: tls: failed to verify certificate: x509: \u201c127.0.0.1\u201d certificate is not trusted", `"ca"`},
		{"remote error: tls: bad certificate", "tls_cert and tls_key"},
		{"remote error: tls: certificate required", "tls_cert and tls_key"},
	} {
		if got := natsauth.TLSHint(errors.New(c.err)); !strings.Contains(got.Error(), c.want) || !strings.Contains(got.Error(), c.err) {
			t.Errorf("natsauth.TLSHint(%q) = %q, want it to name %q", c.err, got, c.want)
		}
	}
	plain := errors.New("connection refused")
	if natsauth.TLSHint(plain) != plain {
		t.Error("a non-TLS error must pass through unchanged")
	}
}

const sanAdvice = `: if this is the server you expect, dial a name it covers, or reissue the certificate to include `

// A certificate that does not cover the dialed name: the sentence names the host and what the certificate covers,
// from each of Go's three texts and from the real error; "ca" is never advised.
func TestTLSHintNameMismatch(t *testing.T) {
	cert := &x509.Certificate{DNSNames: []string{"nats.test", "b.test"}, IPAddresses: []net.IP{net.ParseIP("10.0.0.1")}}
	for _, c := range []struct {
		name string
		err  error
		want string
	}{
		{"valid for", errors.New("tls: failed to verify certificate: x509: certificate is valid for nats.test, b.test, not 127.0.0.1"),
			`"127.0.0.1" (it covers nats.test, b.test)`},
		{"no names", errors.New("x509: certificate is not valid for any names, but wanted to match 127.0.0.1"),
			`"127.0.0.1" (it lists no names)`},
		{"no IP SANs", errors.New("x509: cannot validate certificate for 127.0.0.1 because it doesn't contain any IP SANs"),
			`"127.0.0.1" (it lists no IP addresses)`},
		{"real error", fmt.Errorf("tls: failed to verify certificate: %w", x509.HostnameError{Certificate: cert, Host: "127.0.0.1"}),
			`"127.0.0.1" (it covers nats.test, b.test, 10.0.0.1)`},
		{"real error, no names", x509.HostnameError{Certificate: &x509.Certificate{}, Host: "h.test"},
			`"h.test" (it lists no names)`},
	} {
		got := natsauth.TLSHint(c.err)
		var ne *natsauth.CertNameError
		if !errors.As(got, &ne) {
			t.Errorf("%s: %T %q, want a CertNameError", c.name, got, got)
			continue
		}
		host := ne.Host
		want := "the server's certificate does not cover " + c.want + sanAdvice + `"` + host + `"`
		if got.Error() != want || errors.Unwrap(got) != c.err || strings.Contains(got.Error(), `"ca"`) {
			t.Errorf("%s:\n got  %q\n want %q", c.name, got, want)
		}
	}
	long := &natsauth.CertNameError{Host: "h", Covered: []string{"a", "b", "c", "d", "e", "f"}}
	if !strings.Contains(long.Error(), "it covers a, b, c, d, and 2 more)") {
		t.Errorf("a long list is cut: %q", long)
	}
	// a name-mismatch text with no host in it keeps the generic hint
	odd := errors.New("x509: certificate is valid for a.test")
	if got := natsauth.TLSHint(odd).Error(); !strings.Contains(got, "name or address in the server setting") {
		t.Errorf("unparsed text: %q", got)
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
	for _, u := range []string{"nats://user:pw@host:4222", "user:pw@host:4222", "tls://host:4222", "nats://a@b@host/x", "host"} {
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

// When the list cannot be cut into servers safely (MalformedUserinfo), the refusal is of no kind that names one.
func TestRequireTLSNamesNoServerWhenThePasswordIsMalformed(t *testing.T) {
	for _, u := range []string{"nats://a@b@host/x@y", "nats://u:FAKE,PW@h:4222", "tls://u:FAKE,PW@h:4222", "tls://u:FAKE,nats://PW@h:4222", "tls://u:FAKE,foo://PW@h:4222"} {
		for _, f := range []func(string, bool) ([]nats.Option, bool, error){natsauth.RequireTLS, natsauth.RequireTLSAsMash} {
			_, _, err := f(u, false)
			var bad *natsauth.BadServerError
			var plain *natsauth.NotEncryptedError
			if err == nil || errors.As(err, &bad) || errors.As(err, &plain) || strings.Contains(err.Error(), "FAKE") || strings.Contains(err.Error(), "PW") {
				t.Errorf("%s: %T %v", u, err, err)
			}
		}
	}
}

func TestHostPortOfAnAddressNotShown(t *testing.T) {
	if got := natsauth.HostPort(natsauth.ShownURL("nats://SUAFAKESEEDAAAAAAAAAAAAAAAA:4222")); got != "host:4222" {
		t.Errorf("HostPort = %q", got)
	}
}

func TestCertNameErrorEscapesControlCharacters(t *testing.T) {
	e := &natsauth.CertNameError{Host: "h\x1b[2J", Covered: []string{"a\x1b]0;pwn\x07.test", "b\x85.test"}, Err: errors.New("x509")}
	got := e.Error()
	for _, r := range got {
		if r < 0x20 || (r >= 0x7f && r < 0xa0) {
			t.Fatalf("control character %U reached the text: %q", r, got)
		}
	}
	if !strings.Contains(got, `a\u001b]0;pwn\u0007.test`) {
		t.Errorf("covered name not escaped visibly: %q", got)
	}
}
