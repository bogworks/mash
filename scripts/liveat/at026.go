package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/nats-io/jwt/v2"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nkeys"

	"github.com/bogworks/mash/internal/sap"
)

// AT-026, ongoing delivery (REQ-020): `mashctl endpoint renew` gives an endpoint a new user JWT for the key it already
// has, by mail, and cancels the old one only once the endpoint is seen using the new one. The scenario runs on its own
// (`liveat at026`), on the setup script's server as it is (the revocation needs no operator conversion, as AT-4's
// delete check shows), and with no policy file. Its negative cases are crafted deliveries published with the account's
// admin creds: they must replace nothing on every path (a running serve, a serve that connects later, `mash inbox`).

const (
	// credentialHeader and credentialVersion are the header of a credential delivery (ADR 0218), spelled here so the
	// harness does not take them from the code it tests.
	credentialHeader  = "Mash-Credential"
	credentialVersion = "1"

	// notProvedText is the part of renew's refusal that says the endpoint was not seen using the new credential.
	notProvedText = "has not been seen using the new credential"
	// tookText is the report line of an endpoint that took a delivery; the JWT is never in it.
	tookText = "mash took a new credential for this endpoint"
	// refusedMark ends every report line of a refused delivery.
	refusedMark = "nothing was replaced"
	// heldText and lockedText are both in the line serve logs for a delivery it could not swap in because another
	// writer holds the creds lock.
	heldText   = "a credential delivery could not be handled and will be retried"
	lockedText = "locked by another writer"

	// renewAllowance is what a run of renew may take besides its --wait: the 30 s that each of the two steps before the
	// wait has (the first read; the read, signing and send under the lock), and the 90 s that each of the revocation and
	// the read-back has (cmd/mashctl).
	renewAllowance = 2*30*time.Second + 2*90*time.Second

	// heldWindow is how long the old credential must stay accepted while the delivery waits for bob's held-off swap. A
	// revocation is not at once: on this server a whole run of one takes about 25 s, so one look right after the delivery
	// would pass a renew that revoked before the proof.
	heldWindow = 40 * time.Second
)

// forgedCredential is one crafted delivery of AT-023's wrong and forged cases: a JWT that is otherwise as good as a real
// renewal, so the one protection it breaks is the only reason to refuse it.
type forgedCredential struct {
	Case string // the AT-023 case
	JWT  string
	Want string // the text of the refusal the receiver reports
}

// credTarget is the endpoint a forged delivery is sent to, and another endpoint's identity to borrow.
type credTarget struct {
	Address string // owner.group.name
	Pub     string // the public key of the endpoint's seed
}

// forgedCredentials makes the four crafted deliveries for the endpoint self: a credential for another endpoint (other's
// name, self's key), one for another account (signed by an account key of its own), one whose signature is bad, and one
// whose public key does not match self's seed. Each is signed by acct, the account key that signs the endpoint's real
// credentials, except the other-account one. The iat is the time of the call.
func forgedCredentials(acct nkeys.KeyPair, self, other credTarget) ([]forgedCredential, error) {
	mint := func(signer nkeys.KeyPair, name, pub string) (string, error) {
		uc := jwt.NewUserClaims(pub)
		uc.Name = name
		return uc.Encode(signer)
	}
	foreign, err := nkeys.CreateAccount()
	if err != nil {
		return nil, err
	}
	var out []forgedCredential
	add := func(c, want string, signer nkeys.KeyPair, name, pub string, edit func(string) string) error {
		tok, err := mint(signer, name, pub)
		if err != nil {
			return fmt.Errorf("%s: %w", c, err)
		}
		if edit != nil {
			tok = edit(tok)
		}
		out = append(out, forgedCredential{Case: c, JWT: tok, Want: want})
		return nil
	}
	for _, f := range []struct {
		c, want string
		signer  nkeys.KeyPair
		name    string
		pub     string
		edit    func(string) string
	}{
		{"another endpoint", "is not named for this endpoint's address", acct, other.Address, self.Pub, nil},
		{"another account", "is for a different account", foreign, self.Address, self.Pub, nil},
		{"bad signature", "signature or issuer is not valid", acct, self.Address, self.Pub, corruptSignature},
		{"key not the local seed's", "is for a different key than this endpoint's seed", acct, self.Address, other.Pub, nil},
	} {
		if err := add(f.c, f.want, f.signer, f.name, f.pub, f.edit); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// corruptSignature changes one character in the middle of the signature of a JWT, to another character of the same
// alphabet, so the token is still well formed and no longer verifies.
func corruptSignature(tok string) string {
	i := strings.LastIndexByte(tok, '.')
	if i < 0 || len(tok)-i < 10 {
		return tok
	}
	b := []byte(tok)
	p := i + 1 + (len(tok)-i-1)/2
	if b[p] == 'A' {
		b[p] = 'B'
	} else {
		b[p] = 'A'
	}
	return string(b)
}

// credsState is what the harness reads of a creds file without printing any of it.
type credsState struct {
	Sum  string // sha256 of the file's bytes
	Key  string // the user JWT's subject
	Seed string // the public key of the seed in the file
	Iat  int64
	Name string
}

// readCredsState reads a creds file: the JWT's subject, issued-at and name, the key of its seed, and a digest of the file.
func readCredsState(path string) (credsState, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return credsState{}, err
	}
	tok, err := jwt.ParseDecoratedJWT(b)
	if err != nil {
		return credsState{}, fmt.Errorf("no JWT in %s", filepath.Base(path))
	}
	uc, err := jwt.DecodeUserClaims(tok)
	if err != nil {
		return credsState{}, fmt.Errorf("the JWT in %s does not decode", filepath.Base(path))
	}
	kp, err := nkeys.ParseDecoratedNKey(b)
	if err != nil {
		return credsState{}, fmt.Errorf("no seed in %s", filepath.Base(path))
	}
	defer kp.Wipe()
	pub, err := kp.PublicKey()
	if err != nil {
		return credsState{}, err
	}
	sum := sha256.Sum256(b)
	return credsState{Sum: hex.EncodeToString(sum[:]), Key: uc.Subject, Seed: pub, Iat: uc.IssuedAt, Name: uc.Name}, nil
}

// sameKeyNewer says whether after is the same endpoint credential renewed: the same key, the key of the same seed, the
// same name, and issued later than before.
func sameKeyNewer(before, after credsState) bool {
	return after.Key == before.Key && after.Seed == before.Seed && after.Key == after.Seed && after.Name == before.Name && after.Iat > before.Iat
}

// installedFirstRuns says whether after is before renewed with the credential issued at iat, the first run's, and not
// with one signed later.
func installedFirstRuns(before, after credsState, iat int64) bool {
	return sameKeyNewer(before, after) && after.Iat == iat
}

// policyFiles lists, relative to root, every regular file or directory whose name has "policy" in it. An error means
// the tree was not all read, so an empty list proves nothing.
func policyFiles(root string) ([]string, error) {
	var out []string
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if strings.Contains(strings.ToLower(d.Name()), "policy") {
			rel, _ := filepath.Rel(root, p)
			out = append(out, rel)
		}
		return nil
	})
	return out, err
}

// holdCredsLock takes the lock a swap of the creds file at creds takes ("<creds>.lock", internal/credswap), so a serve
// that has a delivery cannot install it until release is called. release may be called more than once.
func holdCredsLock(creds string) (release func(), err error) {
	f, err := os.OpenFile(creds+".lock", os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, err
	}
	return sync.OnceFunc(func() { f.Close() }), nil // closing drops the lock
}

// heldOff says whether a serve's log shows a delivery it could not swap in because the creds lock is held.
func heldOff(log string) bool {
	for _, l := range strings.Split(log, "\n") {
		if strings.Contains(l, heldText) && strings.Contains(l, lockedText) {
			return true
		}
	}
	return false
}

// finishedFirst says whether out, the --json answer of a run of renew, finishes the renewal whose credential was issued
// at iat: nothing was signed again, it is proved, and the old credential is cancelled as of one second before iat.
func finishedFirst(out string, iat int64) bool {
	var j struct {
		Iat       *int64  `json:"iat"`
		Signed    *bool   `json:"signed"`
		Proved    bool    `json:"proved"`
		RevokedAt *string `json:"revoked_at"`
	}
	if json.Unmarshal([]byte(out), &j) != nil || j.Signed == nil || *j.Signed || j.Iat == nil || *j.Iat != iat || !j.Proved || j.RevokedAt == nil {
		return false
	}
	at, err := time.Parse(time.RFC3339, *j.RevokedAt)
	return err == nil && at.Equal(time.Unix(iat-1, 0))
}

// unprovedRun says whether out, the --json answer of a run of renew, proved and cancelled nothing and signed a
// credential or not as signed says, and returns the issue time of the credential it waited for.
func unprovedRun(out string, signed bool) (int64, bool) {
	var j struct {
		Iat       *int64          `json:"iat"`
		Signed    *bool           `json:"signed"`
		Proved    *bool           `json:"proved"`
		RevokedAt json.RawMessage `json:"revoked_at"`
	}
	if json.Unmarshal([]byte(out), &j) != nil || j.Iat == nil || j.Signed == nil || *j.Signed != signed || j.Proved == nil || *j.Proved || string(j.RevokedAt) != "null" {
		return 0, false
	}
	return *j.Iat, true
}

// span is the time one command ran.
type span struct{ start, end time.Time }

// overlapping is how many of the spans overlap the time between from and to. A time not seen (zero) counts nothing.
func overlapping(spans []span, from, to time.Time) (n int) {
	if from.IsZero() || to.IsZero() {
		return 0
	}
	for _, s := range spans {
		if s.start.Before(to) && s.end.After(from) {
			n++
		}
	}
	return n
}

// firstAfter is the first of times later than t, or zero; also zero when t is.
func firstAfter(times []time.Time, t time.Time) time.Time {
	for _, x := range times {
		if !t.IsZero() && x.After(t) {
			return x
		}
	}
	return time.Time{}
}

// isAuthViolation says whether err is the server refusing the credentials, not a failure to reach it.
func isAuthViolation(err error) bool {
	return err != nil && strings.Contains(strings.ToLower(err.Error()), "authorization violation")
}

// refusalReports is how many report lines of a refused delivery a session or command output holds.
func refusalReports(text string) int { return strings.Count(text, refusedMark) }

// channelText is what a serve session was told: the content of each channel notification on its standard output. A log
// line on standard error is not a notice to the session.
func channelText(stdout string) string {
	var out []string
	for _, l := range strings.Split(stdout, "\n") {
		var m struct {
			JSONRPC string          `json:"jsonrpc"`
			ID      json.RawMessage `json:"id"`
			Method  string          `json:"method"`
			Params  struct {
				Content string `json:"content"`
			} `json:"params"`
		}
		if json.Unmarshal([]byte(l), &m) == nil && m.JSONRPC == "2.0" && m.ID == nil && m.Method == "notifications/claude/channel" {
			out = append(out, m.Params.Content)
		}
	}
	return strings.Join(out, "\n")
}

// told waits up to d for a channel notification of the session p that holds text.
func told(p *Proc, d time.Duration, text string) bool {
	return p.WaitFor(d, func(o, _ string) bool { return strings.Contains(channelText(o), text) })
}

// ---- the live part ----------------------------------------------------------------------------------------------

// at26 is the state of one AT-026 run.
type at26 struct {
	a          *AT
	ha, he     Home
	acct       nkeys.KeyPair
	adminCreds string
	rnd        string
	seq        int
}

// connect opens one connection with the creds file and closes it again. The error is the server's answer.
func (s *at26) connect(creds string) error {
	nc, err := nats.Connect(s.a.tlsURL(), nats.RootCAs(s.a.caPath()), nats.UserCredentials(creds), nats.MaxReconnects(0), nats.Timeout(5*time.Second))
	if err == nil {
		err = nc.Flush()
		nc.Close()
	}
	return err
}

// refusedWithin polls a connection with creds until the server refuses it with an authorization violation, for at most d.
func (s *at26) refusedWithin(creds string, d time.Duration) (bool, string) {
	var err error
	for end := time.Now().Add(d); ; time.Sleep(time.Second) {
		if err = s.connect(creds); isAuthViolation(err) {
			return true, ""
		}
		if time.Now().After(end) {
			return false, "last answer: " + errDetail(err) + "(nil means accepted)"
		}
	}
}

// acceptedFor connects with creds once a second for d and says whether the server accepted every connection.
func (s *at26) acceptedFor(creds string, d time.Duration) (bool, string) {
	start := time.Now()
	for {
		if err := s.connect(creds); err != nil {
			return false, "after " + time.Since(start).Round(time.Second).String() + ": " + errDetail(err)
		}
		if time.Since(start) >= d {
			return true, ""
		}
		time.Sleep(time.Second)
	}
}

// keep copies a creds file to a private path of the run, registered for the scans, and returns the path.
func (s *at26) keep(name, from string) (string, error) {
	b, err := os.ReadFile(from)
	if err != nil {
		return "", err
	}
	to := filepath.Join(s.a.Dir, name)
	if err := os.WriteFile(to, b, 0o600); err != nil {
		return "", err
	}
	s.a.watchFile(name, to)
	return to, nil
}

// publish sends one crafted credential delivery to addr's mail subject with the admin creds and waits for the stream's
// acknowledgement.
func (s *at26) publish(nc *nats.Conn, addr, tok string) error {
	to, err := sap.ParseAddress(addr)
	if err != nil {
		return err
	}
	s.seq++
	msg := nats.NewMsg(to.MailSubject())
	msg.Data = []byte(tok)
	msg.Header.Set(credentialHeader, credentialVersion)
	msg.Header.Set("Mash-Kind", "fyi")
	msg.Header.Set("Nats-Msg-Id", "at026-forged-"+s.rnd+"-"+strconv.Itoa(s.seq))
	rep, err := nc.RequestMsg(msg, 5*time.Second)
	if err != nil {
		return err
	}
	var ack struct {
		Seq   uint64 `json:"seq"`
		Error *struct {
			Description string `json:"description"`
		} `json:"error"`
	}
	if json.Unmarshal(rep.Data, &ack) != nil || ack.Error != nil || ack.Seq == 0 {
		return fmt.Errorf("no stored acknowledgement: %s", redact(string(rep.Data)))
	}
	return nil
}

// forge publishes the four forged deliveries of AT-023 to the endpoint self and says which were stored. other is the
// identity they borrow. It waits a little first, so that every forged iat is later than the endpoint's current one:
// the only reason left to refuse each is the one it breaks.
func (s *at26) forge(self, other credTarget) ([]forgedCredential, bool) {
	a := s.a
	time.Sleep(1200 * time.Millisecond)
	fc, err := forgedCredentials(s.acct, self, other)
	if !a.C.Check("forged: the four crafted deliveries for "+self.Address+" are made", err == nil && len(fc) == 4, errDetail(err)) {
		return nil, false
	}
	nc, err := nats.Connect(a.tlsURL(), nats.RootCAs(a.caPath()), nats.UserCredentials(s.adminCreds), nats.MaxReconnects(0), nats.Timeout(5*time.Second))
	if !a.C.Check("forged: the harness connects with the account's admin creds", err == nil, errDetail(err)) {
		return nil, false
	}
	defer nc.Close()
	ok := true
	for _, f := range fc {
		registerSecrets(a.secrets, "forged "+f.Case, []byte(f.JWT))
		perr := s.publish(nc, self.Address, f.JWT)
		ok = a.C.Check("forged: the "+f.Case+" delivery to "+self.Address+" is stored in its inbox with "+credentialHeader+": "+credentialVersion, perr == nil, errDetail(perr)) && ok
	}
	return fc, ok
}

// replacedNothing records the checks every forged-delivery path shares: the creds file is byte-identical, the old
// credential is still accepted, and the endpoint's own sign-in still works.
func (s *at26) replacedNothing(path, where string, before credsState, old string) {
	a := s.a
	after, err := readCredsState(path)
	a.C.Check("forged ("+where+"): the creds file is byte-identical after all four deliveries", err == nil && after.Sum == before.Sum, errDetail(err))
	a.C.Check("forged ("+where+"): the endpoint still connects with its current credential", s.connect(path) == nil, "")
	a.C.Check("forged ("+where+"): the old credential is not revoked: a connection with it is accepted", s.connect(old) == nil, "")
}

// reportsAll checks that text holds a refusal report for every forged case, each with its own reason.
func (s *at26) reportsAll(where, text string, fc []forgedCredential) {
	for _, f := range fc {
		s.a.C.Check("forged ("+where+"): the "+f.Case+" delivery is refused, reason \""+f.Want+"\"", strings.Contains(text, f.Want), "")
	}
	s.a.C.Check("forged ("+where+"): every refusal says nothing was replaced", refusalReports(text) >= len(fc), strconv.Itoa(refusalReports(text))+" report lines")
}

// sessionRefusals waits for a serve session to be told of every forged delivery, and returns what it was told.
func (s *at26) sessionRefusals(p *Proc, n int) string {
	p.WaitFor(40*time.Second, func(o, _ string) bool { return refusalReports(channelText(o)) >= n })
	return channelText(p.Stdout())
}

// watchProofWait notes, until stop is called, when renew waits for proof for the endpoint addr, as the server sees it.
// The wait starts with renew's first read of the connections (a CONNZ request of the system account). It ends with the
// next write of the endpoint's name lock, which the revocation takes; a run that signs nothing takes it for nothing
// else. Each time is zero when it was not seen.
func (s *at26) watchProofWait(addr string) (stop func() (from, to time.Time), err error) {
	a := s.a
	who, err := sap.ParseAddress(addr)
	if err != nil {
		return nil, err
	}
	var mu sync.Mutex
	var reads, locks []time.Time
	var conns []*nats.Conn
	closeAll := func() {
		for _, nc := range conns {
			nc.Close()
		}
	}
	watch := func(creds, subject string, to *[]time.Time) error {
		nc, err := nats.Connect(a.tlsURL(), nats.RootCAs(a.caPath()), nats.UserCredentials(creds), nats.MaxReconnects(0), nats.Timeout(5*time.Second))
		if err != nil {
			return err
		}
		conns = append(conns, nc)
		if _, err := nc.Subscribe(subject, func(*nats.Msg) {
			mu.Lock()
			defer mu.Unlock()
			*to = append(*to, time.Now())
		}); err != nil {
			return err
		}
		return nc.Flush()
	}
	err = watch(filepath.Join(a.srvDir, fileSysCreds), "$SYS.REQ.SERVER.PING.CONNZ", &reads)
	if err == nil {
		err = watch(s.adminCreds, "$KV.mash-leases.limits-lock."+who.Flat(), &locks)
	}
	if err != nil {
		closeAll()
		return nil, err
	}
	return func() (from, to time.Time) {
		closeAll()
		mu.Lock()
		defer mu.Unlock()
		if len(reads) > 0 {
			from = reads[0]
		}
		return from, firstAfter(locks, from)
	}, nil
}

// renew runs mashctl endpoint renew for who from the mashctl host, with a command limit above its --wait.
func (s *at26) renew(label, who string, wait time.Duration, more ...string) Result {
	args := append([]string{"endpoint", "renew", who, "--wait", strconv.Itoa(int(wait/time.Second)) + "s"}, more...)
	return s.a.CtlWithin(wait+renewAllowance, label, s.ha, s.a.Conn(), args...)
}

// renewDone records the checks of a renewal that finished: exit 0, "Renewed".
func (s *at26) renewDone(name string, r Result) bool {
	return s.a.C.Check(name+": mashctl endpoint renew exits 0 and says Renewed", r.Code == 0 && strings.Contains(r.Stdout, "Renewed"), exitDetail(r)+"; "+snip(grepLine(r.Text(), "Renewed")))
}

// renewFinished records the checks of a second run that finished the first one: taken is the creds file at path as the
// endpoint left it after taking the first run's credential. r ran with --json.
func (s *at26) renewFinished(name string, r Result, path string, taken credsState) {
	s.a.C.Check(name+": mashctl endpoint renew exits 0 and finishes the first run (--json: signed=false, the first run's iat, proved, the old credential cancelled)",
		r.Code == 0 && finishedFirst(r.Stdout, taken.Iat), exitDetail(r)+"; "+snip(r.Stdout))
	now, err := readCredsState(path)
	s.a.C.Check(name+": the second run leaves the installed credential unchanged (same digest)", err == nil && now.Sum == taken.Sum, errDetail(err))
}

// renewNotProved records the checks of a renewal that waited and did not see the endpoint use the new credential.
func (s *at26) renewNotProved(name string, r Result) bool {
	return s.a.C.Check(name+": mashctl endpoint renew exits 1 saying the endpoint was not seen using the new credential, and cancels nothing",
		r.Code == 1 && strings.Contains(r.Text(), notProvedText) && strings.Contains(r.Text(), "nothing was cancelled") && !strings.Contains(r.Stdout, "Renewed"), exitDetail(r))
}

func (s *at26) env(name string, creds string, more ...string) []string {
	return s.a.SessionEnv(s.he, "dev", name, append([]string{"MASH_CREDS=" + creds}, more...)...)
}

// AT026 is ongoing delivery.
var AT026 = Scenario{
	ID: "at026",
	Scenario: "AT-026, ongoing delivery (REQ-020): one local server from the setup script as it is, no policy file; endpoints alice.dev.alice (the sender), alice.dev.bob (runs mash serve), " +
		"alice.dev.carol (offline) and alice.dev.dave (runs only mash inbox), each made the contract's way on an endpoint machine apart from the mashctl host. " +
		"AT-023's wrong and forged cases are published to each path with the admin creds (a credential for another endpoint, for another account, with a bad signature, and for a key that is not the local seed's): " +
		"the creds file stays byte-identical, the endpoint still connects, the old credential is still accepted. " +
		"Then mashctl endpoint renew: online, with the serve's swap held off the delivered credential is not in use and the old one is still accepted; let go, the serve swaps and reconnects, the old credential is refused after the proof, and the endpoint's next message is still [verified] at alice; " +
		"offline, a short wait is not proved and cancels nothing, the credential is taken at the endpoint's next connect, and a second run signs nothing, proves and cancels; " +
		"inbox only, the same through mash inbox.",
	Body: func(a *AT) { a.at026() },
}

func (a *AT) at026() {
	he, e1 := a.Home("home-e") // the endpoint machine
	ha, e2 := a.Home("home-a") // the mashctl host
	if !a.C.Check("two scratch homes are made", e1 == nil && e2 == nil, "") || !a.StartServer(ha) {
		return
	}
	s := &at26{a: a, ha: ha, he: he, adminCreds: filepath.Join(a.srvDir, fileAdminCreds), rnd: strconv.FormatInt(time.Now().UnixNano()%1_000_000_000, 36)}
	acct, err := readSeedFile(filepath.Join(a.srvDir, fileAccountNK))
	if !a.C.Check("the account key of the server directory is read, to sign the crafted deliveries", err == nil, errDetail(err)) {
		return
	}
	s.acct = acct

	eps := map[string]ep{}
	for _, name := range []string{"alice", "bob", "carol", "dave"} {
		e, ok := a.provision(ha, he, "alice", "dev", name, false)
		if !ok {
			return
		}
		a.C.Check("the scan is armed: "+name+"'s creds file is registered", a.watchFile(name+" creds", e.creds), "")
		eps[name] = e
	}
	// no policy file anywhere in the run's configuration (the contract: AT-026 runs with no policy file)
	var found []string
	var walkErr error
	for _, h := range []Home{ha, he} {
		f, err := policyFiles(h.Config)
		found, walkErr = append(found, f...), errors.Join(walkErr, err)
	}
	a.C.Check("no policy file exists in the run's configuration (the mashctl host or the endpoint machine)", walkErr == nil && len(found) == 0, strings.Join(found, ", ")+" "+errDetail(walkErr))

	self := func(name string) credTarget { return credTarget{Address: "alice.dev." + name, Pub: s.keyOf(eps[name])} }
	s.online(eps, self("bob"), self("carol"))
	s.offline(eps, self("carol"), self("dave"))
	s.inboxOnly(eps, self("dave"), self("bob"))
}

// keyOf is the public key of an endpoint's seed (from its creds file).
func (s *at26) keyOf(e ep) string {
	st, err := readCredsState(e.creds)
	if err != nil {
		return ""
	}
	return st.Seed
}

// online is case 1: the endpoint runs mash serve.
func (s *at26) online(eps map[string]ep, bob, other credTarget) {
	a := s.a
	bobEnv := s.env("bob", eps["bob"].creds)
	aliceEnv := s.env("alice", eps["alice"].creds)
	before, err := readCredsState(eps["bob"].creds)
	if !a.C.Check("online: bob's creds file is read", err == nil, errDetail(err)) {
		return
	}
	old, err := s.keep("bob-old.creds", eps["bob"].creds)
	if !a.C.Check("online: bob's creds file is kept as the old credential", err == nil, errDetail(err)) {
		return
	}
	p, _, err := a.StartSession(s.he, "dev", "bob", "MASH_CREDS="+eps["bob"].creds)
	if !a.C.Check("online: bob's mash serve starts and completes the MCP handshake", err == nil, errDetail(err)) {
		return
	}
	defer p.Stop()
	m1 := "at026-before-" + s.rnd
	r := a.Mash("alice-sends-before", s.he, aliceEnv, "send", "alice.dev.bob", m1)
	a.C.Check("online: alice mails bob before the renewal", r.Code == 0, exitDetail(r))
	a.C.Check("online: bob's serve shows that mail", p.WaitFor(30*time.Second, func(o, _ string) bool { return strings.Contains(o, m1) }), "")
	a.C.Check("order: before the renewal, the old credential is accepted by the server", s.connect(old) == nil, "")

	fc, ok := s.forge(bob, other)
	if ok {
		text := s.sessionRefusals(p, len(fc))
		s.reportsAll("serve", text, fc)
		s.replacedNothing(eps["bob"].creds, "serve", before, old)
		a.C.Check("forged (serve): the serve is still running", !p.Exited(), "")
	}

	// bob's swap is held off while renew runs: the delivery is there and the endpoint does not use it yet
	release, err := holdCredsLock(eps["bob"].creds)
	if !a.C.Check("online: the harness holds the lock bob's serve takes to swap its creds file", err == nil, errDetail(err)) {
		return
	}
	defer release()
	done := make(chan Result, 1)
	go func() { done <- s.renew("renew-bob", "alice.dev.bob", 90*time.Second) }()
	held := p.WaitFor(40*time.Second, func(o, e string) bool { return heldOff(o) || heldOff(e) })
	accepted, why := s.acceptedFor(old, heldWindow)
	st, err := readCredsState(eps["bob"].creds)
	waiting := len(done) == 0
	a.C.Check("order: the new credential is delivered to bob's serve and not in use: the swap is held off, the creds file is unchanged, renew is still waiting",
		held && err == nil && st.Sum == before.Sum && waiting, fmt.Sprintf("held off %t, renew waiting %t, err %s", held, waiting, errDetail(err)))
	a.C.Check("order: delivered and not in use, the old credential is still accepted by every new connection for "+heldWindow.String(), accepted, why)
	release()
	rr := <-done
	s.renewDone("online", rr)
	after, err := readCredsState(eps["bob"].creds)
	a.C.Check("online: bob's creds file holds a JWT for the same key (and the same seed) with a newer iat", err == nil && sameKeyNewer(before, after), fmt.Sprintf("iat %d -> %d, err %s", before.Iat, after.Iat, errDetail(err)))
	a.C.Check("online: bob's serve reported taking the credential", told(p, 10*time.Second, tookText), "")
	a.C.Check("online: the serve process is still running after the swap", !p.Exited(), "")
	a.C.Check("order: after the proof, a connection with the new credential is accepted", s.connect(eps["bob"].creds) == nil, "")
	refused, d := s.refusedWithin(old, 30*time.Second)
	a.C.Check("order: after the proof, the old credential is refused by the server (authorization violation)", refused, d)

	// bob's mail after the swap is signed by the same key: alice sees it as verified
	on := false
	for end := time.Now().Add(30 * time.Second); time.Now().Before(end); time.Sleep(time.Second) {
		who, _ := a.who(s.he, aliceEnv)
		for _, w := range who {
			if w.Address == "alice.dev.bob" && w.Online {
				on = true
			}
		}
		if on {
			break
		}
	}
	a.C.Check("online: after the swap bob is online again (mash who as alice)", on, "")
	m2 := "at026-after-" + s.rnd
	r = a.Mash("bob-sends-after", s.he, bobEnv, "send", "alice.dev.alice", m2)
	a.C.Check("online: bob sends alice a message after the swap", r.Code == 0, exitDetail(r))
	var labels []string
	for end := time.Now().Add(30 * time.Second); time.Now().Before(end); time.Sleep(time.Second) {
		li := a.Mash("alice-inbox-after", s.he, aliceEnv, "inbox", "--limit", "100")
		n, ok := inboxNumberOf(li.Stdout, m2)
		if !ok {
			continue
		}
		rd := a.Mash("alice-read-after", s.he, aliceEnv, "read", strconv.Itoa(n))
		if strings.Contains(rd.Stdout, m2) {
			if t := readTrust(rd.Stdout); t != "" {
				labels = []string{t}
				break
			}
		}
	}
	a.C.Check("online: the message bob sent after the swap is [verified] at alice (trust line of mash read; the signature is unchanged: same key)", len(labels) == 1 && labels[0] == "verified", strings.Join(labels, ","))
}

var readTrustRE = regexp.MustCompile(`(?m)^trust:[ \t]+(\S+)`)

// readTrust is the trust label on the "trust:" line of `mash read`, or "".
func readTrust(text string) string {
	if m := readTrustRE.FindStringSubmatch(text); m != nil {
		return m[1]
	}
	return ""
}

// inboxNumberOf is the message number of the row of a mash inbox listing whose text holds marker: the first field of
// the line, when it is a number.
func inboxNumberOf(listing, marker string) (int, bool) {
	for _, l := range strings.Split(listing, "\n") {
		if !strings.Contains(l, marker) {
			continue
		}
		f := strings.Fields(strings.TrimPrefix(strings.TrimSpace(l), "#"))
		if len(f) == 0 {
			continue
		}
		if n, err := strconv.Atoi(f[0]); err == nil {
			return n, true
		}
	}
	return 0, false
}

// offline is case 2: the endpoint is not running.
func (s *at26) offline(eps map[string]ep, carol, other credTarget) {
	a := s.a
	path := eps["carol"].creds
	before, err := readCredsState(path)
	if !a.C.Check("offline: carol's creds file is read", err == nil, errDetail(err)) {
		return
	}
	old, err := s.keep("carol-old.creds", path)
	if !a.C.Check("offline: carol's creds file is kept as the old credential", err == nil, errDetail(err)) {
		return
	}
	// forged deliveries wait in her inbox; her next connect handles them
	fc, ok := s.forge(carol, other)
	if ok {
		p, _, err := a.StartSession(s.he, "dev", "carol", "MASH_CREDS="+path)
		if a.C.Check("forged (offline, next connect): carol's mash serve connects and completes the MCP handshake", err == nil, errDetail(err)) {
			text := s.sessionRefusals(p, len(fc))
			s.reportsAll("offline, next connect", text, fc)
			s.replacedNothing(path, "offline, next connect", before, old)
		}
		if p != nil {
			p.Stop()
		}
	}
	rr := s.renew("renew-carol-short", "alice.dev.carol", 3*time.Second)
	s.renewNotProved("offline", rr)
	st, err := readCredsState(path)
	a.C.Check("offline: carol's creds file is unchanged while she is offline", err == nil && st.Sum == before.Sum, errDetail(err))
	a.C.Check("order: not proved, the old credential is still accepted", s.connect(old) == nil, "")

	p, _, err := a.StartSession(s.he, "dev", "carol", "MASH_CREDS="+path)
	if !a.C.Check("offline: carol's mash serve starts again", err == nil, errDetail(err)) {
		return
	}
	defer p.Stop()
	a.C.Check("offline: at its next connect carol's serve takes the credential", told(p, 40*time.Second, tookText), "")
	after, err := readCredsState(path)
	a.C.Check("offline: carol's creds file holds a JWT for the same key with a newer iat", err == nil && sameKeyNewer(before, after), fmt.Sprintf("iat %d -> %d, err %s", before.Iat, after.Iat, errDetail(err)))
	a.C.Check("order: the endpoint uses the new credential and nothing is proved yet: the old credential is still accepted", s.connect(old) == nil, "")
	rr = s.renew("renew-carol-again", "alice.dev.carol", 60*time.Second, "--json")
	s.renewFinished("offline, second run", rr, path, after)
	refused, d := s.refusedWithin(old, 30*time.Second)
	a.C.Check("order: after the proof, the old credential is refused", refused, d)
	a.C.Check("offline: after the proof a connection with the new credential is accepted", s.connect(path) == nil, "")
}

// inboxOnly is case 3: the endpoint only ever runs mash inbox.
func (s *at26) inboxOnly(eps map[string]ep, dave, other credTarget) {
	a := s.a
	path := eps["dave"].creds
	env := s.env("dave", path)
	before, err := readCredsState(path)
	if !a.C.Check("inbox: dave's creds file is read", err == nil, errDetail(err)) {
		return
	}
	old, err := s.keep("dave-old.creds", path)
	if !a.C.Check("inbox: dave's creds file is kept as the old credential", err == nil, errDetail(err)) {
		return
	}
	fc, ok := s.forge(dave, other)
	if ok {
		r := a.Mash("dave-inbox-forged", s.he, env, "inbox")
		a.C.Check("forged (inbox): mash inbox still exits 0", r.Code == 0, exitDetail(r))
		s.reportsAll("inbox", r.Text(), fc)
		s.replacedNothing(path, "inbox", before, old)
	}
	rr := s.renew("renew-dave-short", "alice.dev.dave", 3*time.Second, "--json")
	s.renewNotProved("inbox only", rr)
	iat, ok := unprovedRun(rr.Stdout, true)
	a.C.Check("inbox only: --json: signed, proved=false, revoked_at=null", ok, snip(rr.Stdout))
	// dave has run nothing since: a second run resumes the first and must stay unproved
	rr = s.renew("renew-dave-resume", "alice.dev.dave", 3*time.Second, "--json")
	s.renewNotProved("inbox only, run again before dave connects", rr)
	resumed, ok := unprovedRun(rr.Stdout, false)
	a.C.Check("inbox only, run again before dave connects: --json: signed=false, the first run's iat, proved=false, revoked_at=null",
		ok && resumed == iat, fmt.Sprintf("first iat %d; ", iat)+snip(rr.Stdout))
	st, err := readCredsState(path)
	a.C.Check("inbox: dave's creds file is unchanged until he runs a command", err == nil && st.Sum == before.Sum, errDetail(err))
	a.C.Check("order: not proved, the old credential is still accepted", s.connect(old) == nil, "")

	r := a.Mash("dave-inbox-takes", s.he, env, "inbox")
	a.C.Check("inbox: mash inbox exits 0", r.Code == 0, exitDetail(r))
	a.C.Check("inbox: mash inbox takes the credential and says so", strings.Contains(r.Text(), tookText), snip(grepLine(r.Text(), "credential")))
	after, err := readCredsState(path)
	a.C.Check("inbox: dave's creds file holds a JWT for the same key with a newer iat, the first run's", err == nil && installedFirstRuns(before, after, iat), fmt.Sprintf("iat %d -> %d, first run's iat %d, err %s", before.Iat, after.Iat, iat, errDetail(err)))
	a.C.Check("order: taken, not proved yet: the old credential is still accepted", s.connect(old) == nil, "")

	// An endpoint that runs only mash inbox is seen when a command of it is connected: the commands run back to back
	// while renew waits.
	proofWait, err := s.watchProofWait("alice.dev.dave")
	if !a.C.Check("inbox: the harness watches for renew's wait for proof", err == nil, errDetail(err)) {
		return
	}
	stop := make(chan struct{})
	var succeeded []span // the goroutine's until wg.Wait returns
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			start := time.Now()
			if a.Mash("dave-inbox-loop", s.he, env, "inbox").Code == 0 {
				succeeded = append(succeeded, span{start, time.Now()})
			}
		}
	}()
	rr = s.renew("renew-dave-again", "alice.dev.dave", 90*time.Second, "--json")
	close(stop)
	wg.Wait()
	from, to := proofWait()
	during := overlapping(succeeded, from, to)
	a.C.Check("inbox: at least one mash inbox of dave's succeeds while renew waits for proof (not only before or after)", during > 0,
		fmt.Sprintf("%d of %d successes overlap the wait; wait seen to start %t, to end %t", during, len(succeeded), !from.IsZero(), !to.IsZero()))
	s.renewFinished("inbox only, second run", rr, path, after)
	refused, d := s.refusedWithin(old, 30*time.Second)
	a.C.Check("order: after the proof, the old credential is refused", refused, d)
	a.C.Check("inbox: after the proof a connection with the new credential is accepted", s.connect(path) == nil, "")
}
