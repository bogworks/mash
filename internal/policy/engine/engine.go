// Package engine is the one composed entry point of `mashctl policy apply`: it opens what the applied-policy gate needs
// (the policy ledger, the system-account cluster view, the issuer that signs, the trust and the key store) from the
// administrator's configuration, and runs policyapply.Apply with the live prober and witnesses.
//
// Policy is switched off (ADR 0129, REQ-017): this package is an engine package and no released binary links it. It is
// a subpackage of internal/policy, not internal/policy itself, because internal/policy holds the size limits that
// released packages import, and policyapply imports it.
package engine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"sync"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/bogworks/mash/internal/admin"
	"github.com/bogworks/mash/internal/apply"
	"github.com/bogworks/mash/internal/config"
	"github.com/bogworks/mash/internal/ctl"
	"github.com/bogworks/mash/internal/ctlkeys"
	"github.com/bogworks/mash/internal/listset"
	"github.com/bogworks/mash/internal/natsauth"
	"github.com/bogworks/mash/internal/policyapply"
	"github.com/bogworks/mash/internal/policyserve"
	"github.com/bogworks/mash/internal/storedmsg"
)

// The errors Apply returns, as policyapply defines them (use errors.Is and errors.As).
var (
	// ErrExpectGeneration: ApplyInput.ExpectGeneration is not the generation in force; nothing was pushed.
	ErrExpectGeneration = policyapply.ErrExpectGeneration
	// ErrGenerationMoved: the generation in force changed between the read and the lock; nothing was pushed.
	ErrGenerationMoved = policyapply.ErrGenerationMoved
	// ErrPending: the generation was pushed and not proved on every server; the Status comes with it.
	ErrPending = policyapply.ErrPending
	// ErrNothingPending: Finish found no pending generation.
	ErrNothingPending = policyapply.ErrNothingPending
	// ErrPendingNotStored: the pending generation's list set is not stored; resubmit the file with Apply.
	ErrPendingNotStored = policyapply.ErrPendingNotStored
)

// Refusals is the typed error of a refused list set (validate, check, size); List is every refusal.
type Refusals = policyapply.Refusals

// ApplyInput is one submission.
type ApplyInput struct {
	// ListSet is the lowered file. Its Base is set from the ledger; the file carries no generation.
	ListSet listset.ListSet
	// Received is the exact bytes of the file ListSet was decoded from (never empty).
	Received []byte
	// ExpectGeneration, when non-nil, is the generation the caller expects in force (0 for none).
	ExpectGeneration *uint64
	// DryRun plans and stops: no lock, no push, no witnesses (Status.State is "dry-run").
	DryRun bool
	// OnPlan, if set, gets the plan before the lock and the push.
	OnPlan func(listset.Plan)
}

// PolicyBucketPatternEnv is the variable that names the owner's policy bucket pattern (policyapply.PolicyBucketEnv).
const PolicyBucketPatternEnv = policyapply.PolicyBucketEnv

// Session is the open connections and keys of one `policy apply`. Close it when done.
type Session struct {
	cfg     config.Config
	ks      *ctlkeys.Authority
	trust   apply.Trust
	account string
	sys     *nats.Conn
	closers []func()
	adm     *admin.Admin
	ledger  *policyapply.KVLedger
	rec     *policyapply.AdminIssueRecord
	iss     *policyserve.Issuer
	cl      policyapply.NATSCluster
	mint    *policyapply.ProbeMinter
	inboxes policyserve.InboxChecker
	servers int // the declared server count: the entries of Config.URL
	urls    map[string]string
	limits  []listset.ServerLimits // every server's size limits, for the plan and the size check
	tls     []nats.Option
	mu      sync.Mutex
}

// Connect opens a Session from the administrator's configuration: the key store (ctlkeys), the system account and admin
// credentials, the owner's policy bucket (named by PolicyBucketPatternEnv; it is made by operations, never here) and
// the servers' client URLs. It needs a live operator-mode server.
func Connect(ctx context.Context, cfg config.Config) (*Session, error) {
	s := &Session{cfg: cfg}
	if err := s.open(ctx); err != nil {
		s.Close()
		return nil, err
	}
	return s, nil
}

func (s *Session) open(ctx context.Context) error {
	c := s.cfg
	keyDir, err := ctlkeys.DirFor(c, os.Getenv)
	if err != nil {
		return err
	}
	if s.ks, err = ctlkeys.Open(keyDir, c.SigningKeyPub); err != nil {
		return err
	}
	if _, s.account, err = s.ks.Account(); err != nil {
		return err
	}
	if s.trust, err = apply.LoadTrust(s.ks); err != nil {
		return err
	}
	tlsReq, _, err := natsauth.RequireTLS(c.URL, c.SkipEncryption)
	if err != nil {
		return err
	}
	s.tls = append(natsauth.TLSOptions(c.TLSCA, c.TLSCert, c.TLSKey), tlsReq...)
	bucket, err := policyapply.PolicyBucket(os.Getenv(PolicyBucketPatternEnv), c.Owner)
	if err != nil {
		return err
	}
	adm, _, closeAdmin, err := ctl.OpenAdminWith("mashctl policy", c, os.Getenv)
	if err != nil {
		return err
	}
	s.inboxes, s.adm = adm, adm
	if s.servers = config.ServerCount(c.URL); s.servers < 1 {
		return errors.New("policy: no server URL is configured")
	}
	s.closers = append(s.closers, closeAdmin)
	s.rec = policyapply.NewAdminIssueRecord(adm)

	if c.SysCreds == "" {
		return errors.New("policy: no system account credentials are configured (config.json \"system_creds\")")
	}
	sysRaw, err := config.ReadCredsFile(c.SysCreds)
	if err != nil {
		return err
	}
	if s.sys, err = nats.Connect(c.URL, s.connOpts(natsauth.UserCredentialBytes(sysRaw), "mashctl-policy-sys")...); err != nil {
		return fmt.Errorf("policy: connect the system account: %w", config.RedactErr(err, c.URL))
	}
	res := apply.NATS{Conn: s.sys, Inventory: s.servers}
	s.cl = policyapply.NATSCluster{Conn: s.sys, Inventory: s.servers}
	infos, err := policyserve.ReadServers(ctx, s.sys, s.servers)
	if err != nil {
		return err
	}
	if infos, err = policyserve.ResolveURLs(infos, c.URL, s.servers); err != nil {
		return err
	}
	s.urls = policyserve.URLs(infos)
	s.limits = policyserve.Limits(infos)

	admRaw, err := config.ReadCredsFile(c.AdminCreds)
	if err != nil {
		return err
	}
	anc, err := nats.Connect(c.URL, append(s.connOpts(natsauth.UserCredentialBytes(admRaw), "mashctl-policy-admin"), storedmsg.PrivateInboxes("_INBOX"))...)
	if err != nil {
		return fmt.Errorf("policy: connect the administrator: %w", config.RedactErr(err, c.URL))
	}
	s.closers = append(s.closers, anc.Close)
	js, err := jetstream.New(anc)
	if err != nil {
		return err
	}
	if s.ledger, err = policyapply.NewKVLedger(ctx, js, s.account, policyapply.KVLedgerOptions{Bucket: bucket}); err != nil {
		return err
	}
	s.iss = &policyserve.Issuer{Keys: s.ks, Cluster: s.cl, Resolver: res, Account: s.account, Owner: c.Owner, Trust: s.trust, Servers: s.servers}
	s.mint = &policyapply.ProbeMinter{Signer: policyserve.EndpointSigner{Keys: s.ks}, Account: s.account, Record: s.rec}
	return nil
}

func (s *Session) connOpts(cred nats.Option, name string) []nats.Option {
	return append(append([]nats.Option{}, s.tls...), cred, nats.Name(name), nats.Timeout(5*time.Second))
}

// FinishInput is `apply --finish`.
type FinishInput struct {
	// DryRun plans and stops, as ApplyInput.DryRun.
	DryRun bool
	// OnPlan, if set, gets the plan before the lock and the push.
	OnPlan func(listset.Plan)
}

// Close releases the connections. It is safe to call twice.
func (s *Session) Close() {
	if s.sys != nil {
		s.sys.Close()
		s.sys = nil
	}
	for i := len(s.closers) - 1; i >= 0; i-- {
		s.closers[i]()
	}
	s.closers = nil
}

// Apply runs policyapply.Apply with the live parts. The probes and witnesses are revoked when the gate ends, pass or
// fail. See policyapply.Apply for the order and the errors (ErrExpectGeneration, ErrGenerationMoved, *Refusals,
// ErrPending).
func (s *Session) Apply(ctx context.Context, in ApplyInput) (policyapply.Status, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	// A stale submission gets the generation refusal, not a key or inbox error: check it before the preflight.
	// policyapply.Apply checks it again under the lock, which is authoritative.
	if in.ExpectGeneration != nil {
		cur, err := s.ledger.InForce()
		if err != nil {
			return policyapply.Status{}, err
		}
		if *in.ExpectGeneration != cur.Generation {
			return policyapply.Status{}, &policyapply.ExpectGenerationError{Expected: *in.ExpectGeneration, InForce: cur.Generation}
		}
	}
	return s.run(ctx, in.ListSet, in.DryRun, func(deps policyapply.ApplyDeps) (policyapply.Status, error) {
		deps.BeforeWrite = listingFence(s.ledger, s.listed, in.ListSet)
		return policyapply.Apply(ctx, policyapply.ApplyRequest{
			ListSet: in.ListSet, Received: in.Received, ExpectGeneration: in.ExpectGeneration, DryRun: in.DryRun, OnPlan: in.OnPlan,
		}, deps)
	})
}

// Finish finishes the pending generation without its file (policyapply.Finish): it reads the list set stored with the
// pending generation and builds the same deps as Apply (witnesses, FailClosed, revoke). Errors: ErrNothingPending,
// ErrPendingNotStored, and Apply's.
func (s *Session) Finish(ctx context.Context, in FinishInput) (policyapply.Status, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ls, _, pend, err := policyapply.LoadPending(s.ledger)
	if err != nil {
		return policyapply.Status{}, err
	}
	return s.run(ctx, ls, in.DryRun, func(deps policyapply.ApplyDeps) (policyapply.Status, error) {
		return policyapply.Finish(ctx, policyapply.FinishRequest{Pending: &pend, DryRun: in.DryRun, OnPlan: in.OnPlan}, deps)
	})
}

// run builds the deps for lset, calls do with them, and revokes the probes and witnesses afterwards. The caller holds mu.
func (s *Session) run(ctx context.Context, lset listset.ListSet, dryRun bool, do func(policyapply.ApplyDeps) (policyapply.Status, error)) (policyapply.Status, error) {

	prober := &policyapply.LiveProber{URLs: s.urls, Mint: s.mint, Options: s.tls}
	wit := &policyapply.LiveWitnesses{Options: s.tls}
	defer wit.Close()

	// The expected signing key of every endpoint of the target. A list set that does not compile is refused by Apply
	// before the signers are used.
	var want map[string]string
	if c, err := listset.Compile(lset); err == nil && !dryRun {
		signers, err := s.ks.EndpointPublics()
		if err != nil {
			return policyapply.Status{}, err
		}
		// A delete is refused while a newer generation is pending, so it is not advised then.
		cur, err := s.ledger.InForce()
		if err != nil {
			return policyapply.Status{}, err
		}
		pend, isPending, err := s.ledger.Pending()
		if err != nil {
			return policyapply.Status{}, err
		}
		repair := "restore the file, or delete the endpoint, whose address cannot then be used again"
		if isPending && pend.Generation > cur.Generation {
			repair = "restore the file"
		}
		want = map[string]string{}
		for _, e := range c.Endpoints {
			pub, ok := signers[e.Sender]
			if !ok {
				return policyapply.Status{}, fmt.Errorf("no key file for %s (endpoints/%s.nk in the key store): %s; one that never had a key needs the migration first", e.Sender, e.Sender, repair)
			}
			want[e.Sender] = pub
		}
	}
	// The inbox check reads only, so it runs in a dry run too: a new address needs its endpoint made first.
	var prev *listset.Compiled
	if cur, err := s.ledger.InForce(); err != nil {
		return policyapply.Status{}, err
	} else if cur.Generation > 0 {
		pls, ok, err := s.ledger.InForceListSet()
		if err != nil {
			return policyapply.Status{}, err
		}
		if !ok {
			return policyapply.Status{}, fmt.Errorf("%w: generation %d", policyapply.ErrNoInForceListSet, cur.Generation)
		}
		if prev, err = listset.Compile(pls); err != nil {
			return policyapply.Status{}, fmt.Errorf("compile the list set in force (generation %d): %w", cur.Generation, err)
		}
	}
	var target *listset.Compiled
	if c, err := listset.Compile(lset); err == nil {
		target = c
		refs, err := policyserve.FailClosed(ctx, prev, target, s.inboxes, true)
		if err != nil {
			return policyapply.Status{}, err
		}
		if len(refs) > 0 {
			return policyapply.Status{State: policyapply.StateRefused, Refusals: refs}, &policyapply.Refusals{List: refs}
		}
	}
	s.iss.Ctx = ctx
	if err := s.iss.UsePartialFrom(s.ledger); err != nil {
		return policyapply.Status{}, err
	}
	deps := policyapply.ApplyDeps{
		Ledger: s.ledger, Cluster: s.cl, Prober: prober, Signer: s.iss, Trust: s.trust,
		Account: s.account, Inventory: s.servers, Signers: want, ServerLimits: s.limits,
		Issued:      s.adm,
		Provisioner: policyserve.Provisioner{Keys: s.ks, Sets: []*listset.Compiled{prev, target}, Inboxes: s.inboxes},
		// Witnesses are connections the endpoints' own credentials open before the push; the servers must close those
		// whose template changes. The first policy changes every template, so every sender has one.
		OpenWitnesses: func(ctx context.Context, prev, target *listset.Compiled, exp policyapply.Expect) (policyapply.Witnesses, error) {
			creds := WitnessCreds(prev, target, exp)
			// A sender the earlier push already settled gets no witness (ADR 0126, #2300). Any read that fails
			// settles nothing.
			var settled map[string]bool
			var servers []string
			if len(creds) > 0 {
				if jwts, err := s.cl.AccountJWTs(ctx, s.account); err == nil {
					in := policyserve.SettleInput{Servers: s.servers, Account: s.account, JWTs: jwts, Prev: prev, Target: target,
						Signers: want, Removed: exp.RemovedSenders}
					for _, r := range exp.Removed {
						if !slices.Contains(in.Reach, r.Sender) {
							in.Reach = append(in.Reach, r.Sender)
						}
					}
					// A read error of the issue record or of a key's issue history settles nothing; a key whose history cannot be shown
					// complete is not judged by revocation (ADR 0126), and the other senders still settle.
					if all, err := s.rec.AllHistory(ctx); err == nil {
						in.Issued = all
						settled = policyserve.SettledSenders(in)
						for n := range jwts {
							servers = append(servers, n)
						}
						slices.Sort(servers)
					}
				}
			}
			open := creds
			if len(settled) > 0 {
				open = slices.DeleteFunc(slices.Clone(creds), func(c policyapply.ProbeCred) bool { return settled[c.Sender] })
			}
			if err := wit.Open(ctx, s.urls, s.mint, open); err != nil {
				return nil, err
			}
			if len(settled) == 0 {
				return wit, nil
			}
			return policyserve.SettledWitnesses{Inner: wit, Servers: servers, Senders: settled}, nil
		},
	}
	// The key directory lock is held from the run's first read of the account until the probes are revoked, so that no
	// delete, reissue or revoke writes the account in between (#2667, #2666). It covers this key directory only (#199).
	hold := s.ks.ApplyHold()
	defer hold.Release()
	deps.LockAccount = func() error { return hold.Take(keyLockWait) }
	st, aerr := do(deps)
	// The probes and witnesses are revoked when the gate ends, pass or fail, with a context that outlives the gate's.
	rctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	return st, revokeAfterGate(rctx, heldRevoker{hold, s.iss}, s.rec, aerr, prober, wit)
}

// WitnessCreds is the witnesses the gate requires, as the credentials to open them with: every target endpoint when
// nothing is in force (the first policy changes every template), each target endpoint with a removed reach, and each
// sender removed by the change, under the identity it had in the generation in force.
func WitnessCreds(prev, target *listset.Compiled, exp policyapply.Expect) []policyapply.ProbeCred {
	var creds []policyapply.ProbeCred
	if target != nil {
		for _, e := range target.Endpoints {
			if prev == nil || slices.ContainsFunc(exp.Removed, func(r policyapply.RemovedReach) bool { return r.Sender == e.Sender }) {
				creds = append(creds, policyapply.ProbeCred{Sender: e.Sender, Name: e.Name})
			}
		}
	}
	if prev != nil {
		for _, sd := range exp.RemovedSenders {
			for _, e := range prev.Endpoints {
				if e.Sender == sd {
					creds = append(creds, policyapply.ProbeCred{Sender: e.Sender, Name: e.Name})
					break
				}
			}
		}
	}
	return creds
}
