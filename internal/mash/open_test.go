package mash

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nats-io/jwt/v2"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/nats-io/nkeys"

	"github.com/bogworks/mash/internal/admin"
	"github.com/bogworks/mash/internal/sap"
	"github.com/bogworks/mash/internal/store"
	"github.com/bogworks/mash/internal/testenv"
)

const (
	alice = "alice.dev.design"
	bob   = "bob.dev.review"
)

// deployment is a test server with its directory.
type deployment struct {
	env   *testenv.Env
	adm   map[string]*admin.Admin // by owner
	watch *nats.Conn              // of prompts
}

func start(t *testing.T, o testenv.Options) *deployment {
	t.Helper()
	d := &deployment{env: testenv.StartWith(t, o), adm: map[string]*admin.Admin{}}
	for _, owner := range []string{"alice", "bob"} {
		adm, err := admin.New(d.env.Conn(t, d.env.AdminCreds), owner, d.env.AccountKey())
		if err != nil {
			t.Fatal(err)
		}
		if err := adm.Init(context.Background()); err != nil {
			t.Fatal(err)
		}
		d.adm[owner] = adm
	}
	return d
}

func address(t *testing.T, s string) sap.Address {
	t.Helper()
	a, err := sap.ParseAddress(s)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func (d *deployment) options(s, creds string) Options {
	return Options{Address: s, Servers: []string{d.env.URL}, Credentials: creds, CA: d.env.CAFile,
		Cert: d.env.ClientCert, Key: d.env.ClientKey, DangerouslySkipEncryption: d.env.CAFile == ""}
}

// add provisions the endpoint at s and returns the options that open it, and its user key.
func (d *deployment) add(t *testing.T, s string) (Options, string) {
	t.Helper()
	a := address(t, s)
	creds, user := d.env.Mint(t, a)
	if _, err := d.adm[a.Owner].Provision(context.Background(), a, user, d.env.Account, "", admin.Meta{}); err != nil {
		t.Fatal(err)
	}
	return d.options(s, creds), user
}

func openOK(t *testing.T, o Options) *Endpoint {
	t.Helper()
	e, err := Open(context.Background(), o)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = e.Close() })
	return e
}

func openFails(t *testing.T, ctx context.Context, o Options, want error) error {
	t.Helper()
	e, err := Open(ctx, o)
	if err == nil {
		_ = e.Close()
		t.Fatal("opened")
	}
	wantKind(t, err, want)
	return err
}

func within(t *testing.T, d time.Duration) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), d)
	t.Cleanup(cancel)
	return ctx
}

func (d *deployment) waitConnections(t *testing.T, want int) {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); d.env.Connections() != want; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("the server has %d connections, want %d", d.env.Connections(), want)
		}
	}
}

// listen is a server that does serve with each connection, and its address.
func listen(t *testing.T, serve func(net.Conn)) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			t.Cleanup(func() { _ = c.Close() })
			serve(c)
		}
	}()
	return ln.Addr().String()
}

// closedAddr is an address where nothing listens.
func closedAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	_ = ln.Close()
	return ln.Addr().String()
}

func TestOpenAndClose(t *testing.T) {
	t.Parallel()
	d := start(t, testenv.Options{})
	o, _ := d.add(t, alice)
	p, _ := d.add(t, bob)
	before := d.env.Connections()
	a, b := openOK(t, o), openOK(t, p)
	d.waitConnections(t, before+2)
	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() {
			if err := a.Close(); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	d.waitConnections(t, before+1) // bob's is untouched
	for range 2 {
		if err := b.Close(); err != nil {
			t.Error(err)
		}
	}
	d.waitConnections(t, before)
}

func TestOpenOverTLS(t *testing.T) {
	t.Parallel()
	d := start(t, testenv.Options{TLS: true, RequireClientCert: true})
	o, _ := d.add(t, alice)
	openOK(t, o)

	for _, tc := range []struct {
		name, says string
		change     func(*Options)
	}{
		{"no CA", "Options.CA", func(o *Options) { o.CA = "" }},
		{"another CA", "Options.CA", func(o *Options) { o.CA = testenv.OtherCA(t) }},
		{"no client certificate", "Options.Cert", func(o *Options) { o.Cert, o.Key = "", "" }},
		{"a name the certificate lacks", "does not cover", func(o *Options) {
			o.Servers = []string{strings.Replace(o.Servers[0], "127.0.0.1", "localhost", 1)}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			p := o
			tc.change(&p)
			err := openFails(t, within(t, 10*time.Second), p, nil)
			if !strings.Contains(err.Error(), tc.says) || strings.Contains(err.Error(), "MASH_") {
				t.Errorf("%q: want %q and no variable", err, tc.says)
			}
		})
	}
	t.Run("CA file missing", func(t *testing.T) {
		t.Parallel()
		p := o
		p.CA = filepath.Join(t.TempDir(), "none.pem")
		if err := openFails(t, within(t, 10*time.Second), p, nil); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("%q does not carry fs.ErrNotExist", err)
		}
	})
}

func TestOpenPlainServer(t *testing.T) {
	t.Parallel()
	d := start(t, testenv.Options{})
	o, _ := d.add(t, alice)

	strict := o
	strict.DangerouslySkipEncryption = false
	err := openFails(t, context.Background(), strict, nil)
	if !strings.Contains(err.Error(), "Options.DangerouslySkipEncryption") || strings.Contains(err.Error(), "MASH_") {
		t.Errorf("%q does not point at the field", err)
	}
	openOK(t, o)

	under := o
	under.Servers = []string{strings.Replace(d.env.URL, "nats://", "tls://", 1)}
	err = openFails(t, within(t, 10*time.Second), under, nil)
	if !strings.Contains(err.Error(), "does not speak TLS") {
		t.Errorf("a plain server under tls://: %q", err)
	}
}

func TestOpenSeveralServers(t *testing.T) {
	t.Parallel()
	d := start(t, testenv.Options{})
	o, _ := d.add(t, alice)
	closed := "nats://" + closedAddr(t)
	o.Servers = []string{closed, d.env.URL}
	for range 6 { // the client picks the order
		openOK(t, o)
	}
	o.Servers = []string{d.env.URL, closed}
	for range 6 {
		openOK(t, o)
	}
}

// With several servers the client reports one server's error only, and the text says so.
func TestOpenSeveralServersUnreachable(t *testing.T) {
	t.Parallel()
	d := start(t, testenv.Options{})
	o, user := d.add(t, alice)
	const says = "only one server's error is known"
	one, two := "nats://"+closedAddr(t), "nats://"+closedAddr(t)

	o.Servers = []string{one, two}
	err := openFails(t, context.Background(), o, ErrUnreachable)
	if !strings.Contains(err.Error(), says) || !errors.Is(err, nats.ErrNoServers) {
		t.Errorf("two servers: %q", err)
	}
	o.Servers = []string{one}
	if err := openFails(t, context.Background(), o, ErrUnreachable); strings.Contains(err.Error(), says) {
		t.Errorf("one server: %q", err)
	}

	d.env.Revoke(t, user)
	o.Servers = []string{d.env.URL, one}
	for range 8 { // the client picks the order
		_, err := Open(context.Background(), o)
		if !errors.Is(err, ErrCredentials) && (!errors.Is(err, ErrUnreachable) || !strings.Contains(err.Error(), says)) {
			t.Fatalf("a refusing and a closed server: %v", err)
		}
	}
}

func TestOpenCredentials(t *testing.T) {
	t.Parallel()
	d := start(t, testenv.Options{})
	o, _ := d.add(t, alice)
	p, _ := d.add(t, bob)
	with := func(creds string) Options { c := o; c.Credentials = creds; return c }
	write := func(t *testing.T, body []byte, mode os.FileMode) string {
		t.Helper()
		path := filepath.Join(t.TempDir(), "x.creds")
		if err := os.WriteFile(path, body, mode); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(path, mode); err != nil {
			t.Fatal(err)
		}
		return path
	}
	raw, err := os.ReadFile(o.Credentials)
	if err != nil {
		t.Fatal(err)
	}

	t.Run("another endpoint's", func(t *testing.T) {
		t.Parallel()
		openFails(t, context.Background(), with(p.Credentials), ErrCredentials)
	})
	t.Run("another user of this endpoint", func(t *testing.T) {
		t.Parallel()
		creds, _ := d.env.Mint(t, address(t, alice))
		openFails(t, context.Background(), with(creds), ErrCredentials)
	})
	t.Run("missing", func(t *testing.T) {
		t.Parallel()
		err := openFails(t, context.Background(), with(filepath.Join(t.TempDir(), "none.creds")), ErrCredentials)
		if !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("%q does not carry fs.ErrNotExist", err)
		}
	})
	t.Run("readable by others", func(t *testing.T) {
		t.Parallel()
		err := openFails(t, context.Background(), with(write(t, raw, 0o644)), ErrCredentials)
		if !strings.Contains(err.Error(), "chmod 600") {
			t.Errorf("%q does not say what to do", err)
		}
	})
	t.Run("not a creds file", func(t *testing.T) {
		t.Parallel()
		openFails(t, context.Background(), with(write(t, []byte("hello\n"), 0o600)), ErrCredentials)
	})
	t.Run("never added", func(t *testing.T) {
		t.Parallel()
		creds, _ := d.env.Mint(t, address(t, "alice.dev.nobody"))
		c := with(creds)
		c.Address = "alice.dev.nobody"
		err := openFails(t, context.Background(), c, ErrCredentials)
		if !errors.Is(err, jetstream.ErrKeyNotFound) {
			t.Errorf("%q", err)
		}
	})
	t.Run("removed", func(t *testing.T) {
		t.Parallel()
		c, _ := d.add(t, "alice.dev.gone")
		if err := d.adm["alice"].Deprovision(context.Background(), address(t, "alice.dev.gone")); err != nil {
			t.Fatal(err)
		}
		err := openFails(t, context.Background(), c, ErrCredentials)
		if !errors.Is(err, jetstream.ErrKeyDeleted) {
			t.Errorf("%q", err)
		}
	})
}

func TestOpenRevoked(t *testing.T) {
	t.Parallel()
	d := start(t, testenv.Options{})
	o, user := d.add(t, alice)
	d.env.Revoke(t, user)
	openFails(t, context.Background(), o, ErrCredentials)
}

// A record read that fails is not an endpoint that was removed. Here the server drops the read, as a lost answer would.
func TestOpenRecordNotRead(t *testing.T) {
	t.Parallel()
	d := start(t, testenv.Options{})
	o, _ := d.add(t, alice)
	a := address(t, alice)
	perms := *admin.Permissions(a)
	perms.Pub.Deny = jwt.StringList{"$JS.API.DIRECT.GET.KV_" + store.DirectoryBucket + ".>"}
	o.Credentials, _ = d.env.MintRaw(t, a.Flat(), perms)
	err := openFails(t, within(t, 3*time.Second), o, ErrUnreachable)
	if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "could not be read") {
		t.Errorf("%q", err)
	}
	// A server answered, so nothing is said of the others.
	o.Servers = []string{d.env.URL, "nats://" + closedAddr(t)}
	err = openFails(t, within(t, 3*time.Second), o, ErrUnreachable)
	if !strings.Contains(err.Error(), "could not be read") || strings.Contains(err.Error(), "server's error") {
		t.Errorf("two servers: %q", err)
	}
}

func TestOpenDamagedRecord(t *testing.T) {
	t.Parallel()
	d := start(t, testenv.Options{})
	o, _ := d.add(t, alice)
	d.add(t, bob) // so that the directory is not unusable as a whole
	js, err := jetstream.New(d.env.Conn(t, d.env.AdminCreds))
	if err != nil {
		t.Fatal(err)
	}
	kv, err := testenv.Directory(context.Background(), js)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := kv.Put(context.Background(), address(t, alice).Flat(), []byte("damaged")); err != nil {
		t.Fatal(err)
	}
	err = openFails(t, context.Background(), o, nil)
	if !strings.Contains(err.Error(), "damaged") {
		t.Errorf("%q", err)
	}
}

func TestOpenNoServer(t *testing.T) {
	t.Parallel()
	d := start(t, testenv.Options{})
	o, _ := d.add(t, alice)
	at := func(addr string) Options { c := o; c.Servers = []string{"nats://" + addr}; return c }
	silent := listen(t, func(net.Conn) {})

	t.Run("down", func(t *testing.T) {
		t.Parallel()
		openFails(t, context.Background(), at(closedAddr(t)), ErrUnreachable)
	})
	t.Run("hangs up", func(t *testing.T) {
		t.Parallel()
		openFails(t, context.Background(), at(listen(t, func(c net.Conn) { _ = c.Close() })), ErrUnreachable)
	})
	t.Run("never speaks", func(t *testing.T) {
		t.Parallel()
		for range 5 { // the dial and the context end at about the same time
			err := openFails(t, within(t, 200*time.Millisecond), at(silent), ErrUnreachable)
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("%q does not carry the deadline", err)
			}
		}
	})
	t.Run("cancelled", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithCancel(context.Background())
		time.AfterFunc(100*time.Millisecond, cancel)
		began := time.Now()
		err := openFails(t, ctx, at(silent), nil)
		if !errors.Is(err, context.Canceled) || time.Since(began) > 10*time.Second {
			t.Errorf("%q after %s", err, time.Since(began))
		}
	})
}

func TestOptionsNameTheField(t *testing.T) {
	t.Parallel()
	good := Options{Address: alice, Servers: []string{"tls://127.0.0.1:1"}, Credentials: "/nowhere"}
	kp, err := nkeys.CreateUser()
	if err != nil {
		t.Fatal(err)
	}
	raw, err := kp.Seed()
	if err != nil {
		t.Fatal(err)
	}
	seed := string(raw)
	for _, tc := range []struct {
		field  string
		change func(*Options)
	}{
		{"Options.Address", func(o *Options) { o.Address = "" }},
		{"Options.Address", func(o *Options) { o.Address = "alice" }},
		{"Options.Address", func(o *Options) { o.Address = seed }},
		{"Options.Servers", func(o *Options) { o.Servers = nil }},
		{"Options.Servers[1]", func(o *Options) { o.Servers = []string{"tls://a:1", " "} }},
		{"Options.Servers[0]", func(o *Options) { o.Servers = []string{"tls://a:1,tls://b:1"} }},
		{"Options.Servers", func(o *Options) { o.Servers = []string{"a:4222"} }},
		{"Options.Servers", func(o *Options) { o.Servers = []string{"http://a:4222"} }},
		{"Options.Credentials", func(o *Options) { o.Credentials = "" }},
		{"Options.Cert and Options.Key", func(o *Options) { o.Cert = "/c" }},
		{"Options.Cert and Options.Key", func(o *Options) { o.Key = "/k" }},
	} {
		o := good
		tc.change(&o)
		err := openFails(t, context.Background(), o, nil)
		if !strings.Contains(err.Error(), tc.field) || strings.Contains(err.Error(), seed) ||
			strings.Contains(err.Error(), "MASH_") {
			t.Errorf("%q does not name %s, or says too much", err, tc.field)
		}
	}
}

// everything is every text that can be had from err and its causes.
func everything(err error) string {
	if err == nil {
		return ""
	}
	s := fmt.Sprintf("%v %+v ", err, err)
	switch u := err.(type) {
	case interface{ Unwrap() error }:
		s += everything(u.Unwrap())
	case interface{ Unwrap() []error }:
		for _, c := range u.Unwrap() {
			s += everything(c)
		}
	}
	return s
}

func TestNoPasswordInAnError(t *testing.T) {
	t.Parallel()
	d := start(t, testenv.Options{})
	o, _ := d.add(t, alice)
	revoked, user := d.add(t, bob)
	d.env.Revoke(t, user)
	const password = "s3cretpw"
	with := "nats://alice:" + password + "@"
	plain := strings.TrimPrefix(d.env.URL, "nats://")
	for name, c := range map[string]struct {
		o       Options
		skip    bool
		servers []string
	}{
		"plain refused":     {o, false, []string{with + plain}},
		"no scheme":         {o, false, []string{"alice:" + password + "@" + plain}},
		"list with users":   {o, false, []string{with + plain, with + plain}},
		"unknown scheme":    {o, false, []string{"http://alice:" + password + "@" + plain}},
		"bad port":          {o, true, []string{with + "127.0.0.1:x"}},
		"slash in password": {o, true, []string{"nats://alice:/" + password + "@" + plain}},
		"server down":       {o, true, []string{with + closedAddr(t)}},
		"TLS":               {o, true, []string{"tls://alice:" + password + "@" + plain}},
		"refused":           {revoked, true, []string{with + plain}},
	} {
		c.o.DangerouslySkipEncryption, c.o.Servers = c.skip, c.servers
		e, err := Open(within(t, 5*time.Second), c.o)
		if err == nil {
			_ = e.Close()
			t.Errorf("%s: opened", name)
			continue
		}
		if s := everything(err); strings.Contains(s, password) {
			t.Errorf("%s: the password is in %q", name, s)
		}
	}
}
