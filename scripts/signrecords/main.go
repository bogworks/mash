// Command signrecords signs the endpoint records that a mashctl before 0.6.6 wrote. From 0.6.6 on mash and mashctl use a
// record only if the account's key signed it. Run it once, by the administrator, where mashctl and its keys are: after
// mashctl is updated and before the sessions are. It is a script, never a mashctl verb or flag.
//
//	(no option)          sign every record whose key is confirmed
//	-address ADDRESS     write a new record for one endpoint whose record is damaged or gone
//
//	-creds FILE          the credentials of an endpoint (may be repeated)
//	-key ADDRESS=KEY     the public key of an endpoint (may be repeated)
//	-timeout DURATION    how long a run may take (default 5m)
//
// It believes no record by itself. The key of an endpoint comes from the signed issue record, a creds file (-creds, or
// <address>.creds in the config directory), a key you give, or the credential of a connected session. A credential counts
// only if a key that mashctl holds signed it, it names the endpoint and it is not cancelled. Where a record says another
// key, or two sources disagree, the script stops and names both. It can be run again.
//
// It reads the same configuration as mashctl (config.json and MASH_* variables) and needs the admin credentials, the
// system account credentials and the account key. It prints public keys only.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nkeys"

	"github.com/bogworks/mash/internal/admin"
	"github.com/bogworks/mash/internal/apply"
	"github.com/bogworks/mash/internal/cliframe"
	"github.com/bogworks/mash/internal/config"
	"github.com/bogworks/mash/internal/ctl"
	"github.com/bogworks/mash/internal/ctlkeys"
	"github.com/bogworks/mash/internal/keysource"
	"github.com/bogworks/mash/internal/natsauth"
	"github.com/bogworks/mash/internal/sap"
)

const usage = `usage: signrecords [-address ADDRESS] [-creds FILE]... [-key ADDRESS=KEY]...
                   [-timeout DURATION]

Signs the endpoint records that a mashctl before 0.6.6 wrote. Run it once,
after mashctl is updated and before the sessions are.

  -address ADDRESS   write a new record for this endpoint only
  -creds FILE        the credentials of an endpoint (may be repeated)
  -key ADDRESS=KEY   the public key of an endpoint (may be repeated)
  -timeout DURATION  how long a run may take (default 5m); give more when the
                     records are many or the server is far away

Put the options at the end of the line you ran. It uses mashctl's configuration
and keys, and can be run again.
`

// defaultTimeout is the time the script has without -timeout.
const defaultTimeout = 5 * time.Minute

func main() {
	os.Exit(run(os.Args[1:], os.LookupEnv, os.Stdout, os.Stderr))
}

func run(args []string, lookup config.Lookup, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("signrecords", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { fmt.Fprint(stderr, usage) }
	var files, given []string
	address := fs.String("address", "", "")
	fs.Func("creds", "", func(v string) error { files = append(files, v); return nil })
	fs.Func("key", "", func(v string) error { given = append(given, v); return nil })
	timeout := fs.Duration("timeout", defaultTimeout, "")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "signrecords: unexpected argument %q\n", fs.Arg(0))
		return 2
	}
	if *timeout <= 0 {
		fmt.Fprintln(stderr, "signrecords: -timeout wants a time above 0, such as 30m")
		return 2
	}
	keys, err := publicKeys(given)
	if err != nil {
		fmt.Fprintln(stderr, "signrecords:", err)
		return 2
	}
	var addr sap.Address
	if *address != "" {
		if addr, err = sap.ParseAddress(*address); err != nil {
			fmt.Fprintln(stderr, "signrecords:", err)
			return 2
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), *timeout)
	defer cancel()
	s, finish, err := open(ctx, lookup)
	if err != nil {
		return report(ctx, err, stderr)
	}
	defer finish()
	s.keys, s.out = keys, stdout
	for _, f := range files {
		c, err := keysource.ReadCreds(f)
		if err != nil {
			return report(ctx, fmt.Errorf("%s: %w; nothing was written", f, err), stderr)
		}
		s.given = append(s.given, c)
	}
	if *address != "" {
		return report(ctx, s.repair(ctx, addr), stderr)
	}
	return report(ctx, s.signAll(ctx), stderr)
}

// publicKeys is the map of the -key values. An error does not show the value, which may be a seed; the flag package would.
func publicKeys(given []string) (map[string]string, error) {
	keys := map[string]string{}
	for _, v := range given {
		a, k, _ := strings.Cut(v, "=")
		addr, err := sap.ParseAddress(a)
		if err != nil || !nkeys.IsValidPublicUserKey(k) {
			return nil, errors.New("-key wants ADDRESS=KEY, where KEY is a public user key (it starts with U)")
		}
		if old := keys[addr.String()]; old != "" && old != k {
			return nil, fmt.Errorf("two keys for %s", addr)
		}
		keys[addr.String()] = k
	}
	return keys, nil
}

// report prints err as the script's answer and returns the exit code.
func report(ctx context.Context, err error, stderr io.Writer) int {
	if err == nil {
		return 0
	}
	if ctx.Err() != nil { // whatever failed, this is why
		defer fmt.Fprintln(stderr, "The time ran out. Run it again with a longer -timeout.")
	}
	if errors.Is(err, errNotAll) {
		return 1
	}
	fmt.Fprintln(stderr, cliframe.Fold("signrecords: "+strings.TrimPrefix(err.Error(), "signrecords: ")))
	var st *stop
	if errors.As(err, &st) && st.next != "" {
		fmt.Fprintln(stderr, cliframe.Fold(st.next))
	}
	return 1
}

// open reads the configuration, connects and gathers what the sources of a key are checked with.
func open(ctx context.Context, lookup config.Lookup) (*signer, func(), error) {
	env := func(k string) string { v, _ := lookup(k); return v }
	cfg, err := loadConfig(lookup, env("HOME"))
	if err != nil {
		return nil, nil, err
	}
	keyDir, err := ctlkeys.DirFor(cfg, env)
	if err != nil {
		return nil, nil, err
	}
	ks, err := ctlkeys.Open(keyDir, cfg.SigningKeyPub)
	if err != nil {
		return nil, nil, err
	}
	kp, account, err := ks.Account()
	if err != nil {
		return nil, nil, fmt.Errorf("the account key: %w", err)
	}
	kp.Wipe()
	held, err := keysource.HeldKeys(ks, account)
	if err != nil {
		return nil, nil, err
	}
	adm, _, closeAdmin, err := ctl.OpenAdminWith("signrecords", cfg, env)
	if err != nil {
		return nil, nil, err
	}
	nc, err := connectSys(cfg)
	if err != nil {
		closeAdmin()
		return nil, nil, err
	}
	finish := func() { nc.Close(); closeAdmin() }
	s := &signer{adm: adm, Sources: keysource.Sources{Account: account, Held: held, Dir: cfg.Dir, Now: time.Now()}}
	if err := s.gather(ctx, cfg, ks, nc); err != nil {
		finish()
		return nil, nil, err
	}
	return s, finish, nil
}

// gather reads the account's revocations, the connected sessions, the issue record and the admin's own credentials.
func (s *signer) gather(ctx context.Context, cfg config.Config, ks *ctlkeys.Authority, nc *nats.Conn) error {
	servers := serverCount(cfg)
	res := apply.NATS{Conn: nc, Inventory: servers}
	var err error
	if s.Canceled, err = apply.Revocations(ctx, apply.RevokeParams{Keys: ks, Resolver: res, Servers: servers}); err != nil {
		return err
	}
	if s.Live, err = liveSessions(ctx, res, s.Account, servers); err != nil {
		return err
	}

	raw, err := config.ReadCredsFile(cfg.AdminCreds)
	if err != nil {
		return err
	}
	id, err := sap.IdentityFromCredsAt(cfg.AdminCreds, raw)
	if err != nil {
		return err
	}
	s.recordAdmin = func(ctx context.Context) error {
		if _, found, err := s.adm.IssuedByKey(ctx, id.User); err != nil || found {
			return err
		}
		return ctl.RecordAdminCreds(ctx, s.adm, cfg.Owner, raw)
	}
	var unsigned []admin.UnsignedKey
	if s.Issued, unsigned, _, err = s.adm.IssuedUnsignedKeys(ctx); err != nil {
		return err
	}
	s.full = map[string]bool{}
	for _, k := range unsigned {
		s.full[k.Key] = k.Full
	}
	return nil
}

// connLister is what liveSessions asks the servers through (apply.NATS).
type connLister interface {
	Servers(ctx context.Context) (apply.ServerSet, error)
	Connz(ctx context.Context, account string, expect []string, page int) ([]apply.ConnzServer, error)
}

// liveSessions is the connected sessions of account. A session that is not seen could be the one whose key disagrees with
// a record, so it fails unless every server gave its whole list.
func liveSessions(ctx context.Context, from connLister, account string, servers int) ([]keysource.Credential, error) {
	set, err := from.Servers(ctx)
	if err != nil {
		return nil, err
	}
	conns, err := from.Connz(ctx, account, set.Names, 0)
	if err != nil {
		return nil, fmt.Errorf("the connected sessions: %w", err)
	}
	if why, _ := set.WhyConnz(servers, conns); why != "" {
		return nil, stopf("Run it again when every server answers.", "the connected sessions: %s; nothing was written", why)
	}
	return keysource.Sessions(conns), nil
}

// loadConfig is the configuration as mashctl reads it: the administrator's host may hold the creds files of several
// endpoints, and that does not stop the script, which acts as none.
func loadConfig(lookup config.Lookup, home string) (config.Config, error) {
	cfg, err := config.Load(lookup, home)
	if errors.Is(err, config.ErrNoURL) || errors.Is(err, config.ErrNoOwner) || errors.Is(err, config.ErrGroupMissing) ||
		errors.Is(err, config.ErrSeveralEndpoints) {
		err = nil
	}
	if errors.Is(err, config.ErrNoConfigDir) && (cfg.URL != "" || cfg.Source["endpoint"] == "installed creds") {
		err = nil
	}
	cfg.Owner, cfg.Group, cfg.Name = cfg.ExplicitOwner, "", ""
	return cfg, err
}

// serverCount is the number of servers config.json lists, 0 when fewer than two (as mashctl).
func serverCount(cfg config.Config) int {
	n := 0
	for _, p := range strings.Split(cfg.URL, ",") {
		if strings.TrimSpace(p) != "" {
			n++
		}
	}
	if n < 2 {
		return 0
	}
	return n
}

// connectSys connects with the system account credentials (config.json "system_creds"), as mashctl does.
func connectSys(cfg config.Config) (*nats.Conn, error) {
	if cfg.SysCreds == "" {
		return nil, errors.New("no system account credentials: run mashctl init --config <file>")
	}
	raw, err := config.ReadCredsFile(cfg.SysCreds)
	if err != nil {
		return nil, fmt.Errorf("system account credentials: %v", err)
	}
	if err := natsauth.CheckCreds(cfg.SysCreds, raw); err != nil {
		return nil, fmt.Errorf("system account credentials: %v", err)
	}
	tlsReq, _, err := natsauth.RequireTLS(cfg.URL, cfg.SkipEncryption)
	if err != nil {
		return nil, fmt.Errorf("connect %s: %v", config.RedactURL(cfg.URL), config.RedactErr(err, cfg.URL))
	}
	opts := append(append(natsauth.TLSOptions(cfg.TLSCA, cfg.TLSCert, cfg.TLSKey), tlsReq...),
		natsauth.UserCredentialBytes(raw), nats.Name("signrecords"), nats.Timeout(5*time.Second), nats.MaxReconnects(0))
	nc, err := nats.Connect(cfg.URL, opts...)
	if err != nil {
		return nil, fmt.Errorf("connect %s: %v", config.RedactURL(cfg.URL), config.RedactErr(natsauth.NoServersHint(natsauth.TLSHint(err)), cfg.URL))
	}
	return nc, nil
}
