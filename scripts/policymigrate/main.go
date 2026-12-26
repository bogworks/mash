// Command policymigrate is the one migration of mash 0.6.0 (contract r8 REQ-018): endpoints made before the first
// policy get, once, a new credential for their same key, signed by their own new key, and the old credential is
// revoked. Run it once per account, by the administrator, where mashctl and the operator key are. It is a script, never
// a mashctl verb or flag.
//
//	policymigrate keys        [-owner O]                 step 1: one key per endpoint, in one proved account write
//	policymigrate credentials [-owner O] [-state D]      step 2: a new credential for each endpoint's same key
//	policymigrate deliver     [-owner O] [-state D] -out D   step 3: one <address>.jwt file per endpoint
//	policymigrate receive     -jwt F -creds F -account A -address OWNER.GROUP.NAME
//	                                                     step 3, on the endpoint's host: check, then replace
//	policymigrate revoke      [-owner O] [-state D] [-revoke-unproved ADDR,ADDR]
//	                                                     step 4: revoke old credentials that are proved replaced
//	policymigrate status      [-owner O] [-state D]      where each endpoint is, step by step
//
// Every subcommand can be run again. Each prints a short table and the next command to type. Nothing prints a secret.
//
// Once a policy of the owner is in force or pending, or when its ledger cannot be read, step 1 refuses: it would put
// the 0.5.x permissions back. Set MASH_POLICY_BUCKET as for mashctl policy.
//
// Step 1 gives each endpoint a template that is exactly its 0.5.x permission set, so no reach changes, and refuses
// before any write if the account (with room for step 4's revocations) is over the servers' limit. Step 2 signs the
// credentials and records them in the issue record. Step 3 either route: `deliver` writes the files, `receive` is
// the check on the host that holds the endpoint's creds file; it replaces nothing unless the signature, the account,
// the name, the key and the issue time are all right. Step 4 revokes each old credential at one second before its new
// credential's issue time, once a server shows the endpoint connected on the new one. An endpoint not seen is named as
// a cutoff and is revoked only if you name it with -revoke-unproved; one revoked before its new credential arrived
// cannot connect until it does.
//
// It reads the same configuration as mashctl (config.json and MASH_* variables), needs the admin credentials, the
// system account credentials and the operator key.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/nats-io/jwt/v2"
	"github.com/nats-io/nats.go"

	"github.com/bogworks/mash/internal/apply"
	"github.com/bogworks/mash/internal/config"
	"github.com/bogworks/mash/internal/ctl"
	"github.com/bogworks/mash/internal/ctlkeys"
	"github.com/bogworks/mash/internal/listset"
	"github.com/bogworks/mash/internal/natsauth"
	"github.com/bogworks/mash/internal/policyapply"
	"github.com/bogworks/mash/internal/policyserve"
)

const usage = `usage: policymigrate <command> [flags]

  keys          step 1: one key per endpoint, one proved account write
  credentials   step 2: a new credential for each endpoint's same key
  deliver       step 3: write one <address>.jwt file per endpoint (-out DIR)
  receive       step 3, on the endpoint's host: check, then replace its creds
  revoke        step 4: revoke old credentials that are proved replaced
  status        where each endpoint is, step by step

Run each in that order; each can be run again. Try: policymigrate keys -h
`

func main() { os.Exit(run(os.Args[1:], os.Stdout, os.Stderr)) }

// deadline bounds one run.
const deadline = 5 * time.Minute

// openLive builds the Migration from the configuration; a test replaces it.
var openLive = openMigration

func run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 || args[0] == "-h" || args[0] == "-help" || args[0] == "help" {
		fmt.Fprint(stdout, usage)
		if len(args) == 0 {
			return 2
		}
		return 0
	}
	cmd := args[0]
	fs := flag.NewFlagSet("policymigrate "+cmd, flag.ContinueOnError)
	fs.SetOutput(stderr)
	owner := fs.String("owner", "", "the owner whose endpoints are migrated (default: the configured owner)")
	state := fs.String("state", "", "where the new credentials are kept between the steps (default: <config dir>/migration)")
	out := fs.String("out", "", "deliver: the directory to write the <address>.jwt files in")
	unproved := fs.String("revoke-unproved", "", "revoke: endpoints not seen on their new credential to revoke anyway (addr,addr)")
	jwtFile := fs.String("jwt", "", "receive: the delivered <address>.jwt file")
	creds := fs.String("creds", "", "receive: the endpoint's creds file")
	account := fs.String("account", "", "receive: the account's public key (deliver prints it)")
	address := fs.String("address", "", "receive: the endpoint's address, owner.group.name")
	switch cmd {
	case "keys", "credentials", "deliver", "revoke", "status", "receive":
	default:
		fmt.Fprintf(stderr, "policymigrate: unknown command %q\n%s", cmd, usage)
		return 2
	}
	if err := fs.Parse(args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "policymigrate %s: unexpected argument %q\n", cmd, fs.Arg(0))
		return 2
	}

	if cmd == "receive" {
		if *jwtFile == "" || *creds == "" || *account == "" || *address == "" {
			fmt.Fprintln(stderr, "policymigrate receive: -jwt, -creds, -account and -address are all needed; nothing was changed")
			return 2
		}
		return report(Receive{JWTFile: *jwtFile, CredsFile: *creds, Account: *account, Address: *address, Out: stdout}.Run(), stdout, stderr)
	}

	ctx, cancel := context.WithTimeout(context.Background(), deadline)
	defer cancel()
	m, closeFn, err := openLive(*owner, *state)
	if err != nil {
		return report(err, stdout, stderr)
	}
	defer closeFn()
	m.Out = stdout
	var rerr error
	switch cmd {
	case "keys":
		rerr = m.StepKeys(ctx)
	case "credentials":
		rerr = m.StepCredentials(ctx)
	case "deliver":
		m.printf("account %s\n", m.Account)
		rerr = m.StepDeliver(ctx, *out)
	case "revoke":
		var names []string
		for _, a := range strings.Split(*unproved, ",") {
			if a = strings.TrimSpace(a); a != "" {
				names = append(names, a)
			}
		}
		rerr = m.StepRevoke(ctx, names)
	case "status":
		rerr = m.StepStatus(ctx)
	}
	return report(rerr, stdout, stderr)
}

// report prints err as the script's answer and returns the exit code.
func report(err error, stdout, stderr io.Writer) int {
	if err == nil {
		return 0
	}
	var r *refusal
	if errors.As(err, &r) {
		fmt.Fprintln(stderr, "policymigrate:", r.msg)
		if r.next != "" {
			fmt.Fprintln(stderr, wrap("Next: ", r.next, "  "))
		}
		return 1
	}
	fmt.Fprintln(stderr, "policymigrate:", err)
	return 1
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
		return nil, err // it names no userinfo
	}
	opts := append(append(natsauth.TLSOptions(cfg.TLSCA, cfg.TLSCert, cfg.TLSKey), tlsReq...),
		natsauth.UserCredentialBytes(raw), nats.Name("policymigrate"), nats.Timeout(5*time.Second), nats.MaxReconnects(0))
	nc, err := nats.Connect(cfg.URL, opts...)
	if err != nil {
		return nil, fmt.Errorf("connect %s: %v", config.RedactURL(cfg.URL), config.RedactErr(natsauth.NoServersHint(natsauth.TLSHint(err)), cfg.URL))
	}
	return nc, nil
}

// loadConfig is the configuration as mashctl reads it (cmd/mashctl loadConfig): the administrator's host usually holds the
// creds files that `mashctl endpoint create` installed, several of them, and that must not stop the script, which acts
// as no endpoint. The owner is the explicit one (MASH_ENDPOINT or config.json "owner"); -owner overrides it.
func loadConfig(lookup config.Lookup, home string) (config.Config, error) {
	cfg, err := config.Load(lookup, home)
	if errors.Is(err, config.ErrNoURL) || errors.Is(err, config.ErrNoOwner) || errors.Is(err, config.ErrGroupMissing) ||
		errors.Is(err, config.ErrSeveralEndpoints) {
		err = nil
	}
	if cfg.Source["endpoint"] == "installed creds" && errors.Is(err, config.ErrNoConfigDir) {
		err = nil
	}
	if errors.Is(err, config.ErrNoConfigDir) && cfg.URL != "" {
		err = nil
	}
	cfg.Owner, cfg.Group, cfg.Name = cfg.ExplicitOwner, "", ""
	return cfg, err
}

// openMigration wires the real key store, issue record, servers and signer.
func openMigration(owner, state string) (*Migration, func(), error) {
	env := os.Getenv // passed on, as mashctl does: the configuration code finds the home directory
	cfg, err := loadConfig(os.LookupEnv, env("HOME"))
	if err != nil {
		return nil, nil, err
	}
	if owner != "" {
		cfg.Owner = owner
	}
	if cfg.Owner == "" {
		return nil, nil, errors.New("no owner: name it with -owner, or set MASH_ENDPOINT")
	}
	if state == "" {
		if cfg.Dir == "" {
			return nil, nil, errors.New("no config directory is found; name where to keep the credentials with -state")
		}
		state = filepath.Join(cfg.Dir, "migration", cfg.Owner)
	}
	keyDir, err := ctlkeys.DirFor(cfg, env)
	if err != nil {
		return nil, nil, err
	}
	ks, err := ctlkeys.Open(keyDir, cfg.SigningKeyPub)
	if err != nil {
		return nil, nil, err
	}
	_, acct, err := ks.Account()
	if err != nil {
		return nil, nil, fmt.Errorf("the account key: %w", err)
	}
	trust, err := apply.LoadTrust(ks)
	if err != nil {
		return nil, nil, fmt.Errorf("the operator trust: %w", err)
	}
	adm, _, closeAdmin, err := ctl.OpenAdminWith("policymigrate", cfg, env)
	if err != nil {
		return nil, nil, err
	}
	nc, err := connectSys(cfg)
	if err != nil {
		closeAdmin()
		return nil, nil, err
	}
	closeFn := func() { nc.Close(); closeAdmin() }

	servers := serverCount(cfg)
	res := apply.NATS{Conn: nc, Inventory: servers}
	cl := policyapply.NATSCluster{Conn: nc, Inventory: servers}
	live := &liveAccount{nc: nc, cl: cl, res: res, account: acct, owner: cfg.Owner, trust: trust, servers: servers}
	live.issuer = &policyserve.Issuer{Cluster: cl, Resolver: res, Keys: ks, Account: acct, Owner: cfg.Owner, Trust: trust, Servers: servers}
	return &Migration{
		Owner: cfg.Owner, Account: acct, State: state,
		Issues: adm, Keys: ks, Signer: policyserve.EndpointSigner{Keys: ks},
		Acct: live, Policy: livePolicy(cfg, env, adm.Conn(), acct), Conns: live, Revoker: liveRevoker{keys: ks, res: res, servers: servers},
		Clock: realClock{},
	}, closeFn, nil
}

// liveAccount is Account and Conns over the system account connection.
type liveAccount struct {
	nc      *nats.Conn
	cl      policyapply.Cluster
	res     apply.NATS
	issuer  *policyserve.Issuer
	account string
	owner   string
	trust   apply.Trust
	servers int
}

var (
	_ Account = (*liveAccount)(nil)
	_ Conns   = (*liveAccount)(nil)
)

func (l *liveAccount) Limits(ctx context.Context) ([]listset.ServerLimits, error) {
	infos, err := policyserve.ReadServers(ctx, l.nc, max(l.servers, 1))
	if err != nil {
		return nil, err
	}
	return policyserve.Limits(infos), nil
}

// Claims are the distinct records every server holds: the applied record of each server that has loaded the account,
// and, when some server has not, the stored records. Every one is verified against the operator trust.
func (l *liveAccount) Claims(ctx context.Context) ([]*jwt.AccountClaims, error) {
	_, claims, err := l.records(ctx)
	return claims, err
}

// Tokens are the signed tokens of Claims.
func (l *liveAccount) Tokens(ctx context.Context) ([]string, error) {
	toks, _, err := l.records(ctx)
	return toks, err
}

// records are the distinct signed records the servers hold, told apart by the whole token, and their claims.
func (l *liveAccount) records(ctx context.Context) ([]string, []*jwt.AccountClaims, error) {
	set, err := l.cl.Servers(ctx)
	if err != nil {
		return nil, nil, err
	}
	return l.recordsOn(ctx, set)
}

// recordsOn is records for servers already discovered: it does no discovery of its own.
func (l *liveAccount) recordsOn(ctx context.Context, set apply.ServerSet) ([]string, []*jwt.AccountClaims, error) {
	applied, err := l.cl.AppliedAll(ctx, l.account)
	if err != nil {
		return nil, nil, err
	}
	if !set.Complete(l.servers) || len(applied) < max(l.servers, len(set.Names)) {
		return nil, nil, fmt.Errorf("only %d servers answered the account record request; %s", len(applied), set.Why(l.servers))
	}
	// As many replies as servers is not enough: each discovered server has to be one of them.
	for _, s := range set.Servers {
		if _, ok := applied[s.ID]; !ok {
			return nil, nil, fmt.Errorf("server %.64s did not answer the account record request", config.Clean(s.Name))
		}
	}
	var toks []string
	stored := false
	for _, a := range applied {
		switch {
		case a.Err != "":
			return nil, nil, fmt.Errorf("a server answered the account record request with an error (%s)", config.Clean(a.Err))
		case a.NotLoaded:
			stored = true
		default:
			toks = append(toks, a.JWT)
		}
	}
	if stored {
		more, err := l.cl.LookupAll(ctx, l.account, apply.LookupFullWindow)
		if err != nil {
			return nil, nil, err
		}
		// These replies carry no server identity, so a count is the best check there is. There is one per reply, and
		// equal records are not merged.
		// Every discovered server is in applied by now, so len(applied) counts them and any further server that answered.
		// More replies than that mean a server that is not known, so the count ties no reply to a known one (as apply.Prove).
		want := max(l.servers, len(set.Names), len(applied))
		if len(more) < want {
			return nil, nil, fmt.Errorf("only %d of %d servers answered the stored record request", len(more), want)
		}
		if len(more) > want {
			return nil, nil, fmt.Errorf("%d servers answered the stored record request but only %d are known", len(more), want)
		}
		toks = append(toks, more...)
	}
	seen := map[string]bool{}
	var (
		held []string
		out  []*jwt.AccountClaims
	)
	for _, t := range toks {
		if t == "" {
			return nil, nil, errors.New("a server holds no account record")
		}
		ac, err := apply.VerifyAccountJWT(t, l.account, l.trust)
		if err != nil {
			return nil, nil, err
		}
		if !seen[t] {
			seen[t] = true
			held, out = append(held, t), append(out, ac)
		}
	}
	return held, out, nil
}

func (l *liveAccount) Sign(ctx context.Context, c *listset.Compiled) (string, string, error) {
	l.issuer.Ctx = ctx
	tok, err := l.issuer.Sign(listset.Record{}, c)
	return tok, l.issuer.SignedFrom(), err
}

func (l *liveAccount) Write(ctx context.Context, base, token string) error {
	if err := apply.CheckBeforePush(token, l.account, l.trust); err != nil {
		return err
	}
	set, err := l.cl.Servers(ctx)
	if err != nil {
		return err
	}
	if !set.Complete(l.servers) {
		return errors.New(set.Why(l.servers))
	}
	// The token was signed earlier, from base. The servers are discovered already, so only this read is between the
	// compare and the push. token itself is what an earlier run of this step may have left on some servers.
	held, _, err := l.recordsOn(ctx, set)
	if err != nil {
		return fmt.Errorf("read the account record again before the push: %w", err)
	}
	for _, t := range held {
		if t != base && t != token {
			return errRecordChanged
		}
	}
	acks, err := l.cl.Push(ctx, token, set.Names)
	if err != nil {
		return err
	}
	got := map[string]bool{}
	for _, a := range acks {
		if !a.OK() {
			return fmt.Errorf("server %.64s refused the update (code %d)", config.Clean(a.Server), a.Code)
		}
		got[a.Server] = true
	}
	for _, n := range set.Names {
		if !got[n] {
			return fmt.Errorf("server %.64s did not acknowledge the update", config.Clean(n))
		}
	}
	proof, err := policyapply.ProveWrite(ctx, l.cl, l.account, token, set.Servers, l.trust)
	if err != nil {
		return err
	}
	if !proof.All() {
		var bad []string
		for s, why := range proof.NotProved {
			bad = append(bad, config.Clean(s)+": "+config.Clean(why))
		}
		sort.Strings(bad)
		return fmt.Errorf("not proved on %s", strings.Join(bad, "; "))
	}
	return nil
}

func (l *liveAccount) Connz(ctx context.Context) ([]apply.ConnzServer, error) {
	set, err := l.cl.Servers(ctx)
	if err != nil {
		return nil, err
	}
	return l.res.Connz(ctx, l.account, set.Names, 0)
}

// liveRevoker revokes with apply.RevokeUsers, each key at its own time.
type liveRevoker struct {
	keys    *ctlkeys.Authority
	res     apply.NATS
	servers int
}

func (r liveRevoker) RevokeAt(ctx context.Context, at map[string]time.Time) error {
	users := make([]string, 0, len(at))
	for k := range at {
		users = append(users, k)
	}
	sort.Strings(users)
	res, err := apply.RevokeUsers(ctx, apply.RevokeParams{Keys: r.keys, Resolver: r.res, Servers: r.servers, At: at}, users)
	if err != nil {
		return err
	}
	if !res.Complete {
		return errors.New("not every server acknowledged the update")
	}
	return nil
}
