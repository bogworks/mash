package rig

import (
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/nats-io/jwt/v2"
	"github.com/nats-io/nkeys"
)

// Where things are inside the containers. Every container of a run has the same layout.
const (
	rigRoot = "/rig"

	// BinDir holds mash, mashctl and the stand-in program on every machine; it is first on an endpoint's PATH.
	BinDir = rigRoot + "/bin"
	// HomeDir is the HOME of everything run on a machine. The endpoints' config and credentials are under it.
	HomeDir = rigRoot + "/home"
	// LedgerDir is an empty directory on every machine for what a program there writes and the run collects.
	LedgerDir = rigRoot + "/ledger"
	// StandInPath is the stand-in program on every machine.
	StandInPath = BinDir + "/standin"

	configDir = HomeDir + "/.config/mash"
	joinDir   = rigRoot + "/join"
	adminHome = rigRoot + "/admin"
	adminIn   = adminHome + "/in"
	joinOut   = adminHome + "/join"
	serverDir = rigRoot + "/server"

	serverPort = 4222
)

// authority is the server's trust setup in operator mode: what mashctl is given and what server.conf holds. mash
// installs and makes no server, so the rig does.
type authority struct {
	operatorJWT, serverConf      []byte
	operatorSeed, accountSeed    []byte
	adminCreds, systemCreds      []byte
	systemAccount, sharedAccount string
}

// accountDisk is the JetStream storage of the one account: by mash's sizing, 92 MiB and 16 MiB an endpoint, with room.
func accountDisk(endpoints int) int64 {
	return max(2<<30, int64(128+20*endpoints)<<20)
}

func userCreds(name string, account nkeys.KeyPair) ([]byte, error) {
	kp, err := nkeys.CreateUser()
	if err != nil {
		return nil, err
	}
	pub, err := kp.PublicKey()
	if err != nil {
		return nil, err
	}
	seed, err := kp.Seed()
	if err != nil {
		return nil, errors.New("no user seed")
	}
	claims := jwt.NewUserClaims(pub)
	claims.Name = name
	token, err := claims.Encode(account)
	if err != nil {
		return nil, fmt.Errorf("user %s: %w", name, err)
	}
	return jwt.FormatUserConfig(token, seed)
}

func newAuthority(endpoints int) (authority, error) {
	var a authority
	var errs []error
	pair := func(make func() (nkeys.KeyPair, error)) (nkeys.KeyPair, string, []byte) {
		kp, err := make()
		if err != nil {
			errs = append(errs, err)
			return nil, "", nil
		}
		pub, err1 := kp.PublicKey()
		seed, err2 := kp.Seed()
		errs = append(errs, err1, err2)
		return kp, pub, seed
	}
	opKP, opPub, opSeed := pair(nkeys.CreateOperator)
	sysKP, sysPub, _ := pair(nkeys.CreateAccount)
	accKP, accPub, accSeed := pair(nkeys.CreateAccount)
	if err := errors.Join(errs...); err != nil {
		return a, err
	}

	oc := jwt.NewOperatorClaims(opPub)
	oc.Name = "scale-operator"
	oc.SystemAccount = sysPub
	opJWT, err := oc.Encode(opKP)
	if err != nil {
		return a, fmt.Errorf("operator jwt: %w", err)
	}
	sc := jwt.NewAccountClaims(sysPub)
	sc.Name = "SYS"
	sysJWT, err := sc.Encode(opKP)
	if err != nil {
		return a, fmt.Errorf("system account jwt: %w", err)
	}
	ac := jwt.NewAccountClaims(accPub)
	ac.Name = "MASH"
	ac.Limits.JetStreamLimits = jwt.JetStreamLimits{DiskStorage: accountDisk(endpoints), Streams: int64(2*endpoints + 64), Consumer: int64(8*endpoints + 64)}
	accJWT, err := ac.Encode(opKP)
	if err != nil {
		return a, fmt.Errorf("account jwt: %w", err)
	}
	if a.adminCreds, err = userCreds("mashadmin", accKP); err != nil {
		return a, err
	}
	if a.systemCreds, err = userCreds("sys", sysKP); err != nil {
		return a, err
	}
	a.operatorJWT, a.operatorSeed, a.accountSeed = []byte(opJWT+"\n"), append(opSeed, '\n'), append(accSeed, '\n')
	a.systemAccount, a.sharedAccount = sysPub, accPub
	a.serverConf = []byte(serverConf(sysPub, sysJWT, accPub, accJWT, accountDisk(endpoints)))
	return a, nil
}

// serverConf is server.conf: TLS only, operator mode with a full resolver preloaded with the two accounts, and a
// JetStream store that stays when the server is stopped.
func serverConf(sysPub, sysJWT, accPub, accJWT string, disk int64) string {
	q := strconv.Quote
	var b strings.Builder
	fmt.Fprintf(&b, "server_name: mash-scale\nlisten: \"0.0.0.0:%d\"\n", serverPort)
	fmt.Fprintf(&b, "pid_file: %s\nlog_file: %s\n", q(serverDir+"/nats.pid"), q(serverDir+"/nats.log"))
	fmt.Fprintf(&b, "tls: {\n  cert_file: %s\n  key_file: %s\n  timeout: 5\n}\n", q(serverDir+"/cert.pem"), q(serverDir+"/key.pem"))
	fmt.Fprintf(&b, "operator: %s\nsystem_account: %s\n", q(serverDir+"/operator.jwt"), sysPub)
	fmt.Fprintf(&b, "resolver: {\n  type: full\n  dir: %s\n  allow_delete: true\n}\n", q(serverDir+"/resolver"))
	fmt.Fprintf(&b, "resolver_preload: {\n  %s: %s\n  %s: %s\n}\n", sysPub, q(sysJWT), accPub, q(accJWT))
	// Unset, the server takes 75% of the free disk and refuses an account whose limit is more.
	fmt.Fprintf(&b, "jetstream: {\n  store_dir: %s\n  max_file_store: %d\n}\n", q(serverDir+"/jetstream"), disk)
	return b.String()
}

// setupFile is the file of `mashctl init --config`: addresses and paths, no secret.
func setupFile(serverURL, owner string) []byte {
	return []byte(fmt.Sprintf("servers: [%q]\nca: %q\nowner: %q\nadmin_creds: %q\nsystem_creds: %q\noperator_key: %q\naccount_key: %q\n",
		serverURL, adminIn+"/ca.pem", owner, adminIn+"/mashadmin.creds", adminIn+"/sys.creds", adminIn+"/operator.seed", adminIn+"/account.seed"))
}
