// Command livetool is the small client side of scripts/policymigrate/live/live.sh: it connects endpoints with their
// creds files, holds a connection open, lists the account's connections as a system user does, and reads a creds
// file's public claims. It prints no seed and no token. It runs only inside the live script's throwaway container.
package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/nats-io/jwt/v2"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nkeys"

	"github.com/bogworks/mash/internal/apply"
	"github.com/bogworks/mash/internal/sap"
)

func main() { os.Exit(run(os.Args[1:])) }

func run(args []string) int {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "livetool: info|connect|hold|pair|connz|tamper|acctjwt")
		return 2
	}
	fs := flag.NewFlagSet(args[0], flag.ExitOnError)
	creds := fs.String("creds", "", "creds file")
	url := fs.String("url", "", "server url")
	ca := fs.String("ca", "", "CA file")
	addr := fs.String("address", "", "endpoint address")
	expect := fs.String("expect", "ok", "connect: ok or refused")
	name := fs.String("name", "", "connection name")
	logf := fs.String("log", "", "hold: log file")
	from := fs.String("from", "", "pair: sender creds")
	to := fs.String("to", "", "pair: receiver creds")
	fromAddr := fs.String("from-address", "", "pair: sender address")
	toAddr := fs.String("to-address", "", "pair: receiver address")
	account := fs.String("account", "", "connz: account public key")
	in := fs.String("in", "", "tamper: input jwt file")
	out := fs.String("out", "", "tamper: output jwt file")
	_ = fs.Parse(args[1:])
	var err error
	switch args[0] {
	case "info":
		err = info(*creds)
	case "connect":
		err = connect(*creds, *url, *ca, *addr, *name, *expect)
	case "hold":
		err = hold(*creds, *url, *ca, *name, *logf)
	case "pair":
		err = pair(*from, *fromAddr, *to, *toAddr, *url, *ca)
	case "connz":
		err = connz(*creds, *url, *ca, *account)
	case "tamper":
		err = tamper(*in, *out)
	case "acctjwt":
		err = acctjwt(*in)
	default:
		err = fmt.Errorf("unknown command %q", args[0])
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "livetool:", err)
		return 1
	}
	return 0
}

func readCreds(path string) (tok string, pub string, err error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", "", err
	}
	tok, err = jwt.ParseDecoratedJWT(raw)
	if err != nil {
		return "", "", err
	}
	kp, err := nkeys.ParseDecoratedNKey(raw)
	if err != nil {
		return "", "", err
	}
	defer kp.Wipe()
	pub, err = kp.PublicKey()
	return tok, pub, err
}

// info prints the public claims of a creds file: the key pair's public key and the credential's issuer, iat and shape.
func info(path string) error {
	tok, pub, err := readCreds(path)
	if err != nil {
		return err
	}
	uc, err := jwt.DecodeUserClaims(tok)
	if err != nil {
		return err
	}
	acct := uc.IssuerAccount
	if acct == "" {
		acct = uc.Issuer
	}
	perms := len(uc.Pub.Allow) + len(uc.Sub.Allow)
	fmt.Printf("seed-public-key=%s\nsubject=%s\nissuer=%s\naccount=%s\nname=%s\niat=%d\ncredential-permission-lines=%d\nscoped=%v\n",
		pub, uc.Subject, uc.Issuer, acct, uc.Name, uc.IssuedAt, perms, uc.HasEmptyPermissions())
	return nil
}

func dial(creds, url, ca, name string, extra ...nats.Option) (*nats.Conn, error) {
	pem, err := os.ReadFile(ca)
	if err != nil {
		return nil, err
	}
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(pem)
	opts := []nats.Option{nats.UserCredentials(creds), nats.Secure(&tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}),
		nats.MaxReconnects(0), nats.Timeout(5 * time.Second), nats.Name(name)}
	return nats.Connect(url, append(opts, extra...)...)
}

// connect connects once, and (when it is expected to work) shows the endpoint's 0.5.x reach: a reply-inbox round trip
// on its own inbox, a publish to a peer's mail subject that is allowed, and one to another owner's that is refused.
func connect(creds, url, ca, address, name, expect string) error {
	if name == "" {
		name = "livetool"
	}
	var mu sync.Mutex
	var violations []string
	nc, err := dial(creds, url, ca, name, nats.ErrorHandler(func(_ *nats.Conn, _ *nats.Subscription, e error) {
		mu.Lock()
		violations = append(violations, e.Error())
		mu.Unlock()
	}))
	if expect == "refused" {
		if err == nil {
			nc.Close()
			return errors.New("connected, but the connection was expected to be refused")
		}
		fmt.Printf("refused as expected: %v\n", err)
		return nil
	}
	if err != nil {
		return fmt.Errorf("connect: %w", err)
	}
	defer nc.Close()
	fmt.Printf("connected as %s\n", name)
	a, err := sap.ParseAddress(address)
	if err != nil {
		return err
	}
	subj := a.InboxPrefix() + ".livetool"
	sub, err := nc.SubscribeSync(subj)
	if err != nil {
		return err
	}
	if err := nc.Publish(subj, []byte("ping")); err != nil {
		return err
	}
	if _, err := sub.NextMsg(3 * time.Second); err != nil {
		return fmt.Errorf("own-inbox round trip: %w", err)
	}
	fmt.Printf("  subscribe+publish on its own inbox %s: ok\n", subj)
	peer := fmt.Sprintf("agents.mail.%s.work.peer", a.Owner)
	if err := nc.Publish(peer, []byte("hi")); err != nil {
		return err
	}
	_ = nc.Flush()
	time.Sleep(300 * time.Millisecond)
	mu.Lock()
	n := len(violations)
	mu.Unlock()
	if n != 0 {
		return fmt.Errorf("publish to %s inside its reach was refused: %v", peer, violations)
	}
	fmt.Printf("  publish to a peer of its owner (%s): allowed\n", peer)
	other := "agents.mail.bob.home.laptop"
	if err := nc.Publish(other, []byte("no")); err != nil {
		return err
	}
	_ = nc.Flush()
	time.Sleep(500 * time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	if len(violations) == 0 {
		return fmt.Errorf("publish to another owner (%s) was not refused", other)
	}
	fmt.Printf("  publish to another owner (%s): refused by the server (permissions violation)\n", other)
	return nil
}

// hold keeps one connection open, logging what happens to it, until it is closed or the process gets SIGTERM.
func hold(creds, url, ca, name, logPath string) error {
	lf, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	defer lf.Close()
	logf := func(f string, a ...any) { fmt.Fprintf(lf, time.Now().UTC().Format("15:04:05")+" "+f+"\n", a...) }
	done := make(chan struct{})
	nc, err := dial(creds, url, ca, name,
		nats.DisconnectErrHandler(func(_ *nats.Conn, e error) { logf("%s disconnected: %v", name, e) }),
		nats.ErrorHandler(func(_ *nats.Conn, _ *nats.Subscription, e error) { logf("%s error: %v", name, e) }),
		nats.ClosedHandler(func(*nats.Conn) { logf("%s closed", name); close(done) }))
	if err != nil {
		logf("%s connect failed: %v", name, err)
		return err
	}
	logf("%s connected", name)
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGTERM, syscall.SIGINT)
	select {
	case <-done:
	case <-sig:
		nc.Close()
	}
	return nil
}

// pair shows delivery between two endpoints inside reach: a prompt from one reaches the other.
func pair(from, fromAddr, to, toAddr, url, ca string) error {
	fa, err := sap.ParseAddress(fromAddr)
	if err != nil {
		return err
	}
	ta, err := sap.ParseAddress(toAddr)
	if err != nil {
		return err
	}
	rc, err := dial(to, url, ca, "pair-to")
	if err != nil {
		return fmt.Errorf("%s: %w", toAddr, err)
	}
	defer rc.Close()
	sc, err := dial(from, url, ca, "pair-from")
	if err != nil {
		return fmt.Errorf("%s: %w", fromAddr, err)
	}
	defer sc.Close()
	ts, err := ta.Subjects()
	if err != nil {
		return err
	}
	sub, err := rc.SubscribeSync(ts.Prompt)
	if err != nil {
		return err
	}
	_ = rc.Flush()
	if err := sc.Publish(ts.Prompt, []byte("hello")); err != nil {
		return err
	}
	if _, err := sub.NextMsg(3 * time.Second); err != nil {
		return fmt.Errorf("%s -> %s on %s: %w", fa, ta, ts.Prompt, err)
	}
	fmt.Printf("delivered: %s -> %s on %s\n", fa, ta, ts.Prompt)
	return nil
}

// connz lists the account's connections as a system user sees them.
func connz(sysCreds, url, ca, account string) error {
	nc, err := dial(sysCreds, url, ca, "livetool-sys")
	if err != nil {
		return err
	}
	defer nc.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	srv, err := apply.NATS{Conn: nc, Inventory: 1}.Connz(ctx, account, nil, 0)
	if err != nil {
		return err
	}
	var rows []string
	for _, s := range srv {
		for _, c := range s.Conns {
			rows = append(rows, fmt.Sprintf("  %-10s key=%s issuer=%s iat=%d user-name=%s", c.Name, c.Key, c.IssuerKey, c.IssuedAt, c.UserName))
		}
	}
	sort.Strings(rows)
	fmt.Printf("connz (%d servers): %d connections\n%s\n", len(srv), len(rows), strings.Join(rows, "\n"))
	return nil
}

// tamper copies a JWT file with one character of its signature changed.
func tamper(in, out string) error {
	raw, err := os.ReadFile(in)
	if err != nil {
		return err
	}
	tok := []byte(strings.TrimSpace(string(raw)))
	i := len(tok) - 3
	if tok[i] == 'A' {
		tok[i] = 'B'
	} else {
		tok[i] = 'A'
	}
	return os.WriteFile(out, append(tok, '\n'), 0o600)
}

// acctjwt prints the public shape of an account JWT file (the resolver's copy): its size, scoped keys and revocations.
func acctjwt(path string) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	tok := strings.TrimSpace(string(raw))
	ac, err := jwt.DecodeAccountClaims(tok)
	if err != nil {
		return err
	}
	scoped := 0
	var roles []string
	for k := range ac.SigningKeys {
		if sc, ok := ac.SigningKeys.GetScope(k); ok {
			if us, ok := sc.(*jwt.UserScope); ok {
				scoped++
				roles = append(roles, us.Role)
			}
		}
	}
	sort.Strings(roles)
	fmt.Printf("account=%s bytes=%d signing-keys=%d scoped-keys=%d revocations=%d\nscoped-roles=%s\n",
		ac.Subject, len(tok), len(ac.SigningKeys), scoped, len(ac.Revocations), strings.Join(roles, ","))
	return nil
}
