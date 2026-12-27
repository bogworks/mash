// Package endpoint is one mash endpoint: its NATS connection, identity,
// lease, inbox and view of the directory. `mash serve` runs one per Claude
// session; the CLI opens one without a lease.
package endpoint

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nats-io/jwt/v2"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/nats-io/nuid"

	"github.com/bogworks/mash/internal/delivery"
	"github.com/bogworks/mash/internal/natsauth"

	"github.com/bogworks/mash/internal/config"
	"github.com/bogworks/mash/internal/sap"
	"github.com/bogworks/mash/internal/sapsdk"
	"github.com/bogworks/mash/internal/spool"
	"github.com/bogworks/mash/internal/store"
	"github.com/bogworks/mash/internal/storedmsg"
)

// LeaseRefresh is how often a held lease is renewed (it expires after store.LeaseTTL).
var LeaseRefresh = 30 * time.Second

// Endpoint is an open mash endpoint.
type Endpoint struct {
	// refusals routes the connection's publish permission violations to the sends waiting on them (refusal.go).
	refusals *refusals

	// connHook is called with a terminal authorization failure of the live connection, and with nil when it
	// (re)connects (see SetConnectionHook); nil when unset.
	connHook *atomic.Pointer[func(error)]
	ended    *connEnd
	// down is what the callbacks of a connection with IgnoreAuthErrorAbort said last (nil: nothing yet, so up); the
	// pointer is nil for any other. One value, so that no reader sees it up again and the reconnect not yet counted.
	down *atomic.Pointer[connState]
	// gone ends when that connection has closed, its cause the client's last error; nil for any other.
	gone context.Context

	// The last answered ping of serve's MCP client (unix seconds, 0 for none), written into the lease.
	mcpSeen atomic.Int64
	// started is when this serve's lease write succeeded (unix ns), 0 until it has: every later refresh carries it.
	started atomic.Int64

	// skew is the server's clock minus ours in ns, from the last consumer info (noteServerTime); skewSet is false until
	// there is one.
	skew    atomic.Int64
	skewSet atomic.Bool

	// traffic is the last hour of the connection's own counters (traffic.go); trafficSnap is the figures at the last sample,
	// which the hook record carries to a shell on this machine.
	traffic     trafficRing
	trafficSnap atomic.Pointer[delivery.Traffic]

	// delivery is how held mail reaches the session: the spool, the wakes and the hook state (ADR 0302).
	delivery deliveryState

	// relay traces relay-by-asking from signed headers and timing only (relay.go).
	relay *relayTracker

	// waking is the unread waking-mail count written into the lease (waking.go).
	waking *wakingTracker

	// duplicateWindow overrides store.InboxDuplicateWindow for the seen set (tests that shorten the stream's window).
	duplicateWindow time.Duration
	endDiscovery    bool   // ClientOptions.EndDiscoveryWithContext
	version, commit string // ClientOptions.Version and Commit; read with build

	cfg config.Config
	// leaseMayBeStored is set once a lease write may have been stored: a lease with this instance can then be its own.
	leaseMayBeStored bool
	// session is who takes and holds the lease, as TakeNameAs was told. A lease goroutine can outlive DropName, so
	// it is written by setSession and read by sessionIdent.
	session   SessionIdent
	sessionMu sync.Mutex
	// ident is the endpoint's address (cfg.Identity()) and key its directory, stream and lease key, ident.Flat():
	// owner_group_instance. Every key and subject of the endpoint derives from these.
	ident   sap.Address
	key     string
	nc      *nats.Conn
	js      jetstream.JetStream
	id      sap.Identity    // the legacy key, for the instance, in-reply-to, via and urgent proofs
	sid     sapsdk.Identity // the same key through the SDK: the sender header and the registration signature
	subj    sap.Subjects
	self    store.Record
	log     *log.Logger
	badSeen map[string]string // directory key -> the error last warned about (guarded by mu)
	badSay  []string          // warnBad's lines that unlockAndWarn has yet to write (guarded by mu)

	// noRecords is ClientOptions.NoRecords.
	noRecords bool

	instance string // this process's id (lease holder, SAP instance)
	// adopted: instance is the holder's (AdoptLaunchInstance).
	adopted     bool
	dirKV       jetstream.KeyValue
	leaseKV     jetstream.KeyValue
	hold        holdProbe // what Open read of the lease before taking it
	leaseRev    atomic.Uint64
	warnedToken bool // the shared-launch-token warning was printed
	leaseCancel context.CancelFunc
	leaseDone   chan struct{}
	hadName     atomic.Bool // set once the name has been held, also after it was given back (verdict)
	leaseLost   chan error
	// giveUpLease makes a loss that the current lease's goroutines report from now on count for nothing (keepLease).
	giveUpLease func()
	// leaseGone: this endpoint's own lease is lost (a failed refresh, or the watch saw another holder). From then on no
	// message of any stream is delivered or acknowledged by it (mayAck, dropUnleased, dropHeld): JetStream redelivers
	// it all to the new holder.
	// refusedStream is the identity of the inbox stream the refusal files are tied to (refuse.go); nil until bound.
	refusedStream atomic.Pointer[string]
	// inboxID is the identity of the inbox stream the last read of it saw (inbox); toMail checks recorded refusals against it.
	inboxID atomic.Pointer[string]
	// judging is serve's record of what it has judged (refuse.go), guarded by refusedMu.
	judging judging
	// refusedHook, when set (tests), runs in serve's handler after a refusal is recorded and before it is acknowledged.
	refusedHook func()
	// firstSeqFn, when set, stands for the inbox stream's first sequence (tests); nil reads it from the stream.
	firstSeqFn func(context.Context) (uint64, error)
	// failedLookups remembers a sender lookup (name, key) that installed nothing, so a flood of mail from one unknown
	// signer costs one directory read per poll interval (reloadSender). Guarded by mu.
	failedLookups map[string]failedLookup
	// loadStarted numbers the directory loads in the order they began; loadInstalled is the highest one installed, and
	// fullInstalled the highest full load installed. A load that began before loadInstalled installs nothing: a full
	// load is stale when a later full load was installed, and is made again when only one-message loads were.
	loadStarted, loadInstalled, fullInstalled uint64
	// fullLoads counts the full loads installed. A full load forgets the revision of a purged record, so a read of one
	// record that was begun before it cannot be judged by revision (readAgain). Guarded by mu.
	fullLoads uint64
	// loadPartial is the error of the last installed full load that could not read every record, else nil.
	loadPartial *partialLoadError
	// learnedOutside holds the keys reloadSender or learn installed or changed in dir outside the poll, each with the
	// generation markLearnedOutside gave it (learnGen, which every mark increments). loadDirectory snapshots the keys and
	// generations before its fetch and, only when it fully succeeded (a load that errors or is partial clears nothing),
	// deletes a key whose generation is still the snapshotted one; a key learned or marked again during the load keeps
	// its newer generation and stays marked. The one-message poll (loadDirectoryNewest) does not take a held key in this
	// set for a replaced message, since the poll never saw that key arrive; it asks for the full load. Guarded by mu.
	learnedOutside map[string]uint64
	learnGen       uint64
	leaseGone      atomic.Bool
	// givenUp holds the leaseDone of the lease stopLease gave up. Only Confirm reads it (givenUpLease): leaseGone would
	// also change what a Run still winding down does. A lease taken later has its own leaseDone, so nothing resets it.
	givenUp atomic.Pointer[chan struct{}]
	// confirms holds, under confirmMu, the context of each Confirm in progress, by the channel closed when it returns.
	// confirmMu also guards every write of leaseKV, leaseDone and loseOwn, and the reads of them that heldLease makes.
	confirmMu sync.Mutex
	confirms  map[chan struct{}]context.Context
	runCtx    atomic.Pointer[context.Context] // the Run in progress, see serveCtx
	// loseOwn marks the own lease lost, as the watch or a failed refresh does (set by keepLease).
	loseOwn func(error)
	// live is the cache of the ack-time lease check (lease_fence.go).
	live liveLease
	// renew asks for the renewal of the lease held now at once (set by keepLease). Only a Receiver reads it (receive.go).
	renew chan struct{}
	// receivable is the loss of the lease held now, for any number of readers, while a Receiver may be started for it
	// (set by keepLease), nil once stopLease has begun. receiveMu guards it, renew where StartReceiving reads it, and the
	// registering of a Receiver.
	receiveMu  sync.Mutex
	receivable *leaseLoss
	// receiver is the Receiver of the lease held now, if any. nameFree is set from when a refresh found the name free
	// until the receiver has seen that nobody else received meanwhile: nothing counts as held while it is set.
	receiver atomic.Pointer[Receiver]
	nameFree atomic.Bool
	// graceUntil: set when the lease was taken from a live same-session holder; consume waits for it (lease_fence.go).
	graceMu    sync.Mutex
	graceUntil time.Time

	mu         sync.RWMutex
	dir        map[string]store.Record                            // by name
	dirRev     map[string]uint64                                  // by name: the KV revision each record in dir was read at (0: unknown); an older read never replaces a newer one. It also holds the revision of the delete marker (or unusable value) of a key that is not in dir, so a read made before the delete is refused. The guard only stops a stale read that was in flight. Revisions are sequences of the directory stream, so they go back when it is restored or recreated: a full load reads a key again that it would refuse, and installs that fresh read even at a lower revision; installDirectoryAt empties dirRev when the stream was recreated
	dirCreated time.Time                                          // the creation time of the directory stream the revisions in dirRev were read from (zero: not known); a different one means the stream was recreated, and dirRev is reset at once
	byUser     map[string]string                                  // user key -> name
	freshRead  func(ctx context.Context, key string) recordResult // set only by tests: replaces the read of a key that is read again
	lastSeen   map[string]time.Time                               // by name: the last verified answer to a presence probe
	probeAt    time.Time                                          // start of the latest completed presence probe (zero: none yet)
	presence   PresenceCache                                      // when WhoFresh probes

	// fullDir: dir holds every directory record (loadDirectory ran); else only the ones a one-shot command read.
	fullDir bool
	// pre is what the first wave of a one-shot client read for the command that follows.
	pre prefetched

	dropped atomic.Int64
	// notVerified is the discovery answers that failed verification, over the endpoint's life (AnswersNotVerified).
	// It counts only while the S5 hook is set (s5hook.go).
	notVerified atomic.Int64
	service     *service
	takePrompts atomic.Pointer[func(PromptEvent)] // what TakePrompts was told last
	svcStops    uint64                            // the calls of StopService, under mu: a start that one of them overtook installs nothing

	// credReport and credLast: the credential delivery handler's notice callback and its last report (credential.go), under credMu.
	credMu     sync.Mutex
	credReport func(msg string)
	credLast   string

	// scanning is true while the one-time scan of the stored mail runs (malformed.go): nothing is delivered meanwhile.
	scanning atomic.Bool
	// scanSkipDir is the state directory the scan found not writable and so skipped (malformed.go): "" when the scan ran or
	// was not needed. serve records it for mash status and mash doctor (hookstate.go).
	scanSkipDir atomic.Pointer[string]
	// bindInfo is the inbox stream's info as the startup read it (refuse.go bindRefusals, hook.go SetSpool): the scan
	// reads the stream's range from it, so it costs startup no round trip of its own.
	bindInfo atomic.Pointer[jetstream.StreamInfo]
	// askedPruned is when the notes of what was asked were last cleaned (asked.go); the lease refresh alone uses it.
	askedPruned time.Time
	// askedPruning is true while such a cleaning runs.
	askedPruning atomic.Bool
	// scanStep, when set, is called before each message of the scan is read (tests): an error stands for a kill.
	scanStep func(seq uint64) error

	// The test-only before-ack failpoint (hook.go): nil outside the crash tests.
	failBeforeAck func(seq uint64)
	plainLog      *log.Logger // ClientOptions.PlainLog; never nil on an opened endpoint
	routineLog    *log.Logger // ClientOptions.RoutineLog; read it through routine
	s5            *s5Hooks    // ClientOptions.VerifyDiscovery; set at open and not changed
}

// deliveryState is the Endpoint's state of hook delivery: the spool, the wakes and the hook state. With holding
// (holding.go), which works on it, it is the part that is to move to internal/delivery (ADR 0302). Its zero value is
// ready but for spoolReq, which OpenClientWith makes, and rec, which it inits. It holds mutexes and atomics: never copy
// it.
type deliveryState struct {
	// The hook hand-over (hook.go): nil until SetSpool; since is when this session began, so only a hook run in this
	// session switches delivery to the spool.
	spool *spool.Spool
	since time.Time
	// onSpoolBound runs inside SetSpoolContext, under the spool lock, once the spool is bound to this session.
	onSpoolBound func()
	// fromStart: the session counts as hooked from the start (SpoolFromStart).
	fromStart bool
	// noChannel: the host takes no channel delivery, so mail is held, never channel-delivered (NoChannel).
	noChannel bool
	// fault and faultOn: the spool failure report of fail-closed delivery (spoolrequired.go); spoolReq carries a late BindSpool to the deliver loop.
	fault    delivery.SpoolFault
	faultOn  bool
	spoolReq chan spoolBind

	// hl is the hookless detector's state (delivery/hookless.go), guarded by its own mutex: tool calls and the read tool reach
	// it from other goroutines than Run's.
	hl delivery.HooklessDetector
	// rec writes the session record and counts the mail wakes (delivery/recorder.go).
	rec delivery.Recorder

	// wakeStart is when serve took the spool; lastWake when any wake (idle, urgent or backlog) last woke the session (zero: never). Neither
	// survives a restart (hook.go, wakeBacklog).
	wakeStart, lastWake time.Time
	// wakeNoAt is when the inbox count last found no backlog for the backlog wake (hook.go, wakeBacklog).
	wakeNoAt time.Time
	// wakeNo is the no kept for a held set while it stands (hook.go, wakeBacklog).
	wakeNo wakeNo
	// wakeMu guards the wake's cached reading of the inbox and its one in-flight read (hook.go, wakeReading).
	wakeMu       sync.Mutex
	wakeCached   wakeResult
	wakeInFlight bool
	wakeCtx      context.Context // cancelled by Close (wakeContext)
	wakeCancel   context.CancelFunc
	// wakeRead replaces the wake's read of the inbox (tests that stall or fake it); nil is the real read, waitingNow.
	wakeRead func(now time.Time) (waitingReading, bool)

	heldN  atomic.Int32 // held count as of the last settle pass; read by tests
	headMu sync.Mutex   // guards the stream-headroom cache (streamHasHeadroom)
	headAt time.Time
	headOK bool
}

// LeaseHeldError reports that another live session holds this endpoint name.
type LeaseHeldError struct {
	Name, Host, PID, Since string
	// SameSession: the holder is an earlier serve of this process's own session (same machine, and the same session
	// id or the same parent process); it was not taken over only because the compare-and-set lost to a write made
	// since it was read, so a retry is due at once (ADR 0092).
	SameSession bool
}

func (e *LeaseHeldError) Error() string {
	return fmt.Sprintf("mash: endpoint %s is already in use by another session (host %s, pid %s, since %s)",
		sap.Display(e.Name), e.Host, e.PID, e.Since)
}

type leaseValue struct {
	Instance string `json:"instance_id"`
	Host     string `json:"host"`
	PID      string `json:"pid"`
	Since    string `json:"since"`
	// Start is the serving process's start time (procStart), so a pid reused by another process is told from the
	// holder; absent before this field, or where the OS gives none.
	Start string `json:"start,omitempty"`
	// PPID, PStart and Session identify the session the serving process belongs to (SessionIdent): its parent pid, that
	// parent's start time and the host's session id. A new serve of the same session takes the lease from this one;
	// each is absent when unknown, and then no takeover is made on it (ADR 0092).
	PPID    string `json:"ppid,omitempty"`
	PStart  string `json:"pstart,omitempty"`
	Session string `json:"session,omitempty"`
	// Machine is machineID: the boot and pid namespace the holder runs in. Only a holder with the same Machine as the
	// taker can be judged gone by its pid; absent before this field, or where the OS gives none.
	Machine string `json:"machine,omitempty"`
	// LaunchToken names the launch of the agent this session serves (MASH_LAUNCH_TOKEN); absent when none was given.
	LaunchToken string `json:"launch_token,omitempty"`
	// Deprovisioned marks store.LeaseTombstone: the endpoint is gone and the name is fenced.
	Deprovisioned bool `json:"deprovisioned,omitempty"`
	// Version and Commit name the serve's own build, so a supervisor can name a stale serve; absent before mash v0.1.2.
	Version string `json:"version,omitempty"`
	Commit  string `json:"commit,omitempty"`
	// MCPSeen is when the session's MCP client last answered serve's ping: the client is alive and reading serve's
	// output. It is not a delivery signal: it does not show that the client takes channel events, and nothing a client
	// sends does (Claude Code 2.1.312 sends the same messages with and without --channels; codex H1 on #14). Absent
	// before mash v0.1.2, or before the first answered ping.
	MCPSeen string `json:"mcp_seen,omitempty"`
	// Started is when this serve first took the lease (RFC3339Nano UTC: the moment the winning write was made), kept across refreshes, unlike Since: status reads it
	// to tell a session that is still starting from one that is offline for good. Absent before this field.
	Started string `json:"started,omitempty"`
	// WakingPending is the number of unread mail that should wake the endpoint (kind blocker, question or task, or sent
	// urgent; see waking.go), as of WakingPendingAt. Omitted when zero: read it together with WakingPendingAt, which is
	// always set once serve knows the count, so zero with a fresh stamp is "none" and no stamp is "unknown". Fresh means
	// the stamp is within store.LeaseTTL (90 s). Absent before this field, and while serve is still receiving its backlog.
	WakingPending   int    `json:"waking_pending,omitempty"`
	WakingPendingAt string `json:"waking_pending_at,omitempty"` // RFC3339 UTC
}

// ErrDeprovisioned is the permanent failure of a session whose endpoint was deprovisioned.
var ErrDeprovisioned = errors.New("mash: this endpoint has been deprovisioned")

// afterLeaseHook runs in TakeName between taking the lease and re-checking the directory; a test barrier, nil in
// production.
var afterLeaseHook func()

// beforeLeaseWrite runs before each lease write attempt of takeLease, ahead of its start stamp; a test delay, nil in
// production.
var beforeLeaseWrite func()

// fenced reports whether a lease entry is Deprovision's tombstone.
func fenced(val []byte) bool {
	var lv leaseValue
	return json.Unmarshal(val, &lv) == nil && lv.Deprovisioned
}

// ourMachine is this process's machineID, computed once; empty when the OS gives none.
var ourMachine = sync.OnceValue(func() string { m, _ := machineID(); return m })

// lease is the value this session writes to its lease, on taking it and on every refresh.
func (e *Endpoint) lease() []byte {
	started := time.Now()
	if ns := e.started.Load(); ns != 0 {
		started = time.Unix(0, ns)
	}
	return e.leaseAt(started)
}

// leaseAt is lease with started as the time the serve took the lease: takeLease stamps each attempt with the time
// just before its write, and keeps the stamp of the attempt that wins.
func (e *Endpoint) leaseAt(started time.Time) []byte {
	host, _ := os.Hostname()
	start, _ := procStart(os.Getpid())
	id := e.sessionIdent()
	version, commit := e.build()
	lv := leaseValue{Instance: e.instance, Host: host, PID: fmt.Sprint(os.Getpid()), Start: start, Machine: ourMachine(),
		PPID: id.PPID, PStart: id.PStart, Session: id.Session,
		Since: time.Now().UTC().Format(time.RFC3339), Started: started.UTC().Format(time.RFC3339Nano), LaunchToken: e.cfg.LaunchToken,
		Version: version, Commit: commit, MCPSeen: unixRFC3339(e.mcpSeen.Load())}
	if n, ok := e.waking.snapshot(); ok {
		lv.WakingPending, lv.WakingPendingAt = n, wakingClock().UTC().Format(time.RFC3339)
	}
	val, _ := json.Marshal(lv)
	return val
}

// SetMCPSeen records that the MCP client answered a ping at t; the next lease refresh carries it.
func (e *Endpoint) SetMCPSeen(t time.Time) { e.mcpSeen.Store(t.Unix()) }

func unixRFC3339(sec int64) string {
	if sec == 0 {
		return ""
	}
	return time.Unix(sec, 0).UTC().Format(time.RFC3339)
}

// checkCredsFor refuses credentials minted for another endpoint before any
// network call: an endpoint user may only receive under its own inbox prefix.
// Unrestricted credentials (no subscribe list) are left to the directory check.
func checkCredsFor(path, name string) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return credsReadError(path, err)
	}
	if err := natsauth.CheckCreds(path, raw); err != nil {
		return err
	}
	tok, err := jwt.ParseDecoratedJWT(raw)
	if err != nil {
		return fmt.Errorf("mash: credentials: %w", err)
	}
	uc, err := jwt.DecodeUserClaims(tok)
	if err != nil {
		return fmt.Errorf("mash: credentials: %w", err)
	}
	allow := uc.Permissions.Sub.Allow
	if len(allow) == 0 {
		return nil
	}
	if addr, perr := sap.AddressFromFlat(name); perr == nil && allow.Contains(addr.InboxPrefix()+".>") {
		return nil
	}
	return &sentinelError{kind: ErrCredsMismatch, err: fmt.Errorf("mash: the credentials in %s do not match endpoint %s (they are for another endpoint)", path, sap.Display(name))}
}

// CredsMissingError is the failure to open an endpoint whose creds file is not there. Path is the file as it was asked
// for; the text is the usual one, and a caller words it for the person with Path.
type CredsMissingError struct {
	Path string
	Err  error
}

func (e *CredsMissingError) Error() string { return "mash: credentials: " + e.Err.Error() }
func (e *CredsMissingError) Unwrap() error { return e.Err }

// credsReadError is the failure of reading the creds file at path: a CredsMissingError for a file that is not there.
func credsReadError(path string, err error) error {
	if errors.Is(err, fs.ErrNotExist) {
		return &CredsMissingError{Path: path, Err: err}
	}
	return fmt.Errorf("mash: credentials: %w", err)
}

// readIdentities is the identity of the creds file at path in both forms: the legacy one and the SDK one.
func readIdentities(path string) (sap.Identity, sapsdk.Identity, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return sap.Identity{}, sapsdk.Identity{}, credsReadError(path, err)
	}
	id, err := sap.IdentityFromCredsAt(path, raw)
	if err != nil {
		return sap.Identity{}, sapsdk.Identity{}, err
	}
	sid, err := sapsdk.IdentityFromCredsAt(path, raw)
	if err != nil {
		return sap.Identity{}, sapsdk.Identity{}, err
	}
	return id, sid, nil
}

// connect is nats.Connect bounded by ctx: the dial's timeout is what is left of ctx's deadline, and a connect that
// outlasts ctx (a server that accepts the TCP connection and never speaks NATS) returns when ctx ends, the late
// connection closed (codex M1 on #121: open_timeout bounds the connect, not just the requests after it).
func connect(ctx context.Context, url string, opts ...nats.Option) (*nats.Conn, error) {
	if dl, ok := ctx.Deadline(); ok {
		left := time.Until(dl)
		if left <= 0 {
			return nil, context.DeadlineExceeded
		}
		opts = append(opts, nats.Timeout(left))
	}
	type result struct {
		nc  *nats.Conn
		err error
	}
	ch := make(chan result, 1)
	go func() {
		nc, err := nats.Connect(url, opts...)
		ch <- result{nc, err}
	}()
	select {
	case r := <-ch:
		return r.nc, r.err
	case <-ctx.Done():
		go func() {
			if r := <-ch; r.nc != nil {
				r.nc.Close()
			}
		}()
		return nil, ctx.Err()
	}
}

// ConnectError is an open that no server let in.
type ConnectError struct{ err error }

func (e *ConnectError) Error() string { return e.err.Error() }
func (e *ConnectError) Unwrap() error { return e.err }

// identityOf is the address, key and subjects an endpoint with cfg works under: cfg.Identity(), its flat key and its
// subjects. It is an error when the configuration names no valid address.
func identityOf(cfg config.Config) (sap.Address, string, sap.Subjects, error) {
	id, err := cfg.Identity()
	if err != nil {
		return sap.Address{}, "", sap.Subjects{}, err
	}
	subj, err := subjectsOf(id)
	if err != nil {
		return sap.Address{}, "", sap.Subjects{}, err
	}
	return id, id.Flat(), subj, nil
}

// subjectsOf is the subjects of the endpoint at id. A failure is the endpoint's start failing: nothing is started with
// empty subjects.
func subjectsOf(id sap.Address) (sap.Subjects, error) {
	subj, err := id.Subjects()
	if err != nil {
		return sap.Subjects{}, fmt.Errorf("the endpoint could not start: %w", err)
	}
	return subj, nil
}

// SpoolDir is delivery.SpoolDir.
func SpoolDir(cfg config.Config) (string, error) { return delivery.SpoolDir(cfg) }

// EndpointTLS is the extra connection options an endpoint connection under cfg needs, or the refusal: a plain URL is
// refused here, before anything is connected, unless MASH_DANGEROUSLY_SKIP_NATS_ENCRYPTION=1 is set (natsauth.RequireTLS, REQ-014). It prints
// nothing; PlainURL says whether a plain URL was let through.
func EndpointTLS(cfg config.Config) ([]nats.Option, error) {
	opts, _, err := natsauth.RequireTLSAsMash(cfg.URL, cfg.SkipEncryption)
	return opts, err
}

// PlainURL reports whether cfg's URL has a plain entry that the override let through (false when it is all TLS or is refused).
func PlainURL(cfg config.Config) bool {
	_, plain, err := natsauth.RequireTLSAsMash(cfg.URL, cfg.SkipEncryption)
	return err == nil && plain
}

// OpenClient connects as cfg.Name and checks the identity, without a lease. It loads the whole directory: serve and
// anything else that classifies mail from every sender wants that.
func OpenClient(ctx context.Context, cfg config.Config) (*Endpoint, error) {
	return OpenClientWith(ctx, cfg, ClientOptions{FullDirectory: true})
}

// OpenClientWith is OpenClient for a one-shot command that knows what it needs: the requests for it go out together
// with the identity check, so the command pays for one wave of round trips, not one per thing it reads.
func OpenClientWith(ctx context.Context, cfg config.Config, opts ClientOptions) (*Endpoint, error) {
	if cfg.Inert() {
		return nil, errors.New("mash: no endpoint (set MASH_ENDPOINT)")
	}
	// The plain-text warning is not printed here: the command prints it once on its own standard error before it
	// connects (cmd/mash run), and serve at start (reportSettings), not at every retry of its open.
	tlsReq, err := EndpointTLS(cfg)
	if err != nil {
		return nil, err
	}
	ident, key, subj, err := identityOf(cfg)
	if err != nil {
		return nil, err
	}
	// The name rule is applied to the endpoint's own identity before anything is connected or read.
	if cfg.NameRule != nil {
		if err := checkRule(cfg.NameRule, pointStart, ident); err != nil {
			return nil, err
		}
	}
	if err := config.CheckCredsMode(cfg.Creds); err != nil {
		return nil, err
	}
	id, sid, err := readIdentities(cfg.Creds)
	if err != nil {
		return nil, err
	}
	if err := checkCredsFor(cfg.Creds, key); err != nil {
		return nil, err
	}
	refs := newRefusals()
	hook := &atomic.Pointer[func(error)]{}
	call := func(err error) {
		if f := hook.Load(); f != nil {
			(*f)(err)
		}
	}
	elog := opts.Log
	if elog == nil {
		elog = log.New(io.Discard, "", 0)
	}
	plain := opts.PlainLog
	if plain == nil {
		plain = elog
	}
	var more []nats.Option
	var down *atomic.Pointer[connState] // nil: the commands' connection, which is asked for its state
	var gone context.Context
	creds := natsauth.UserCredentials(cfg.Creds)
	if opts.IgnoreAuthErrorAbort {
		more = append(more, nats.IgnoreAuthErrorAbort())
		creds = natsauth.UserCredentialsOf(cfg.Creds, id.User)
		down = &atomic.Pointer[connState]{}
		is := func(_ *nats.Conn, err error) {
			down.Store(&connState{down: true, reason: err, reconnects: read(down).reconnects})
		}
		// -1: nothing is kept while cut off, so a send that failed cannot go out later, after its retry window.
		more = append(more, nats.ReconnectBufSize(-1), nats.DisconnectErrHandler(is), nats.ReconnectErrHandler(is))
		// The client closes for good on a server error that it does not know, and calls no error handler then.
		ctx, end := context.WithCancelCause(context.Background())
		gone = ctx
		more = append(more, nats.ClosedHandler(func(nc *nats.Conn) {
			end(cmp.Or(nc.LastError(), nats.ErrConnectionClosed))
		}))
	}
	var refused refusalLog // used by the callbacks only, which run one at a time
	ended := &connEnd{}
	if opts.KeepTrying {
		// An error the client does not know still closes it for good; a program that runs on says so.
		more = append(more, nats.IgnoreAuthErrorAbort(), nats.ClosedHandler(func(*nats.Conn) {
			if !ended.ours.Load() {
				ended.closed.Store(true)
				plain.Print("nats: the connection is closed; restart this session")
			}
		}))
	}
	nc, err := connect(ctx, cfg.URL, append(append(append(more, natsauth.TLSOptions(cfg.TLSCA, cfg.TLSCert, cfg.TLSKey)...), tlsReq...),
		creds,
		nats.Name("mash "+ident.String()),
		storedmsg.PrivateInboxes(ident.InboxPrefix()), // what peers receive takes secretInbox
		nats.MaxReconnects(-1),
		nats.ReconnectWait(2*time.Second),
		nats.ReconnectJitter(5*time.Second, 5*time.Second),
		nats.ErrorHandler(func(_ *nats.Conn, _ *nats.Subscription, err error) {
			switch {
			case !opts.KeepTrying || !isAuthFailure(err):
				plain.Printf("nats: %v", err)
			case refused.due(time.Now()):
				plain.Printf("nats: %v (still trying)", err)
			}
			refs.note(err)
			if isAuthFailure(err) {
				call(err)
			}
		}),
		nats.ReconnectHandler(func(*nats.Conn) {
			if down != nil { // the callbacks run one at a time
				down.Store(&connState{reconnects: read(down).reconnects + 1})
			}
			if refused.over() {
				plain.Print("nats: the server accepts the sign-in again")
			}
			call(nil)
		}),
	)...)
	if err != nil {
		return nil, &ConnectError{fmt.Errorf("mash: connect %s: %w", config.ShownURL(cfg.URL),
			config.RedactErr(natsauth.TLSHint(err), cfg.URL))}
	}
	refs.flush = nc.FlushWithContext
	refs.publish = func(_ context.Context, subject string) error { return nc.Publish(subject, nil) }
	e := &Endpoint{cfg: cfg, ident: ident, key: key, nc: nc, id: id, sid: sid, subj: subj,
		log: elog, noRecords: opts.NoRecords, instance: nuid.Next(), waking: newWakingTracker(), relay: newRelayTracker(cfg.RelayWindow), refusals: refs, connHook: hook, down: down, gone: gone, ended: ended,
		plainLog: plain, routineLog: opts.RoutineLog, failBeforeAck: opts.BeforeAck, s5: newS5Hooks(opts.VerifyDiscovery), endDiscovery: opts.EndDiscoveryWithContext,
		version: opts.Version, commit: opts.Commit,
		delivery: deliveryState{spoolReq: make(chan spoolBind)},
		dir:      map[string]store.Record{}, byUser: map[string]string{}, lastSeen: map[string]time.Time{}}
	e.delivery.rec.Init()
	if opts.Presence {
		// Asked before anything else, so the answers arrive while the rest of the open is under way.
		e.pre.probe = e.startPresence()
	}
	if err := e.init(ctx, opts); err != nil {
		ended.ours.Store(true)
		nc.Close()
		return nil, err
	}
	return e, nil
}

// AdoptLaunchInstance makes a client (`mash send`) run inside a launched agent session sign as that session's
// serve: when MASH_LAUNCH_TOKEN is set and the endpoint's lease carries the same launch token, the client takes the
// lease's instance id instead of its own fresh one. A reader that binds a reply to the session's instance (the
// lease's) then accepts mail the agent sent from its shell exactly as mail sent through the channel. Without a token
// it does nothing. With a token it fails when the lease can't be read, is absent, or belongs to another launch: mail
// sent under a fresh instance would look delivered and still be rejected by such a reader. It holds the same
// endpoint key either way: this changes which instance the mail names, not who signs it.
// The error is advisory: `mash send` reports it and sends under its own instance (it never blocks a send).
func (e *Endpoint) AdoptLaunchInstance(ctx context.Context) error {
	if e.cfg.LaunchToken == "" {
		return nil
	}
	val, err := e.ownLease(ctx)
	if errors.Is(err, nats.ErrNoResponders) {
		return fmt.Errorf("mash: MASH_LAUNCH_TOKEN is set but the lease bucket can't be read: %w", err)
	}
	if err != nil {
		return fmt.Errorf("mash: MASH_LAUNCH_TOKEN is set but %s's lease can't be read (is its serve running?): %w", e.Display(), err)
	}
	var lv leaseValue
	if err := json.Unmarshal(val, &lv); err != nil || lv.Instance == "" {
		return fmt.Errorf("mash: MASH_LAUNCH_TOKEN is set but %s's lease names no instance", e.Display())
	}
	if lv.LaunchToken != e.cfg.LaunchToken {
		return fmt.Errorf("mash: MASH_LAUNCH_TOKEN does not match the launch holding %s's lease: this shell is not that session's", e.Display())
	}
	e.instance, e.adopted = lv.Instance, true
	return nil
}

// Open is OpenSession with no session identity: a held name is taken over only from a holder that is gone.
func Open(ctx context.Context, cfg config.Config) (*Endpoint, error) {
	return OpenSession(ctx, cfg, SessionIdent{})
}

// OpenSession connects, checks the identity and takes the endpoint's lease as the session who, which may take it over
// from an earlier serve of that same session (ADR 0092).
func OpenSession(ctx context.Context, cfg config.Config, who SessionIdent) (*Endpoint, error) {
	return OpenSessionWith(ctx, cfg, who, ClientOptions{})
}

// OpenSessionWith is OpenSession with the caller's options. It always loads the whole directory.
func OpenSessionWith(ctx context.Context, cfg config.Config, who SessionIdent, opts ClientOptions) (*Endpoint, error) {
	opts.FullDirectory, opts.holding = true, true
	e, err := OpenClientWith(ctx, cfg, opts)
	if err != nil {
		return nil, err
	}
	if err := e.TakeNameAs(ctx, who); err != nil {
		e.Close()
		return nil, err
	}
	return e, nil
}

// TakeName takes the lease on an endpoint that OpenClientWith opened, so that it holds its name. After an error it
// holds nothing, the connection stays up and can still send, and TakeName may be called again. A lease of its own that
// it could not delete then is taken back by that call. It is an error to call
// it while the name is held, or after the name was taken and lost.
//
// Sends and directory reads may run at the same time. Close, Run and another TakeName or TakeNameAs may not: the caller
// keeps them apart, and calls Run only after TakeName has returned.
//
// It gives no session identity: a held name is taken over only from a holder that is gone.
//
// It is refused after AdoptLaunchInstance: that endpoint carries the holder's instance, and would take the holder's
// lease for its own.
func (e *Endpoint) TakeName(ctx context.Context) error {
	return e.TakeNameAs(ctx, SessionIdent{})
}

// TakeNameAs is TakeName as the session who, which may take the name over from an earlier serve of that same session
// (ADR 0092). After an error the endpoint keeps no identity: each call gives its own.
func (e *Endpoint) TakeNameAs(ctx context.Context, who SessionIdent) error {
	if e.adopted { // before anything is written
		return fmt.Errorf("mash: %s signs as the session that holds its name, so it cannot take the name", e.Display())
	}
	if e.leaseKV != nil {
		if e.leaseGone.Load() {
			return fmt.Errorf("mash: %s's name was lost; the endpoint must be opened again", e.Display())
		}
		return fmt.Errorf("mash: %s already holds its name", e.Display())
	}
	e.setSession(who)
	err := e.takeLease(ctx)
	e.hold = holdProbe{} // what the open read is used once
	if err != nil {
		e.setLeaseKV(nil)
		e.setSession(SessionIdent{})
		return err
	}
	e.pre.forgetLease() // what was read ahead is from before the name was taken
	if afterLeaseHook != nil {
		afterLeaseHook()
	}
	// The directory record was read before the lease was taken: a deprovision in between would leave this session
	// online for an endpoint that no longer exists, and a change of key would leave it holding the name with a key the
	// record no longer has. Read it again now that the name is held.
	rec, err := e.getRecordChecked(ctx, e.key)
	if err != nil {
		e.dropLease()
		if errors.Is(err, jetstream.ErrKeyNotFound) || errors.Is(err, jetstream.ErrKeyDeleted) {
			return fmt.Errorf("%w: %s's directory record is gone", ErrDeprovisioned, e.Display())
		}
		return fmt.Errorf("mash: directory: %w", err)
	}
	if rec.User != e.id.User {
		e.dropLease()
		// Also natsauth.ErrOtherUser: the key changed under an open connection.
		return &sentinelError{kind: ErrCredsMismatch, err: fmt.Errorf(
			"mash: %s has another key now than this connection was opened with: %w", e.Display(), natsauth.ErrOtherUser)}
	}
	return nil
}

// DropName gives the name back and leaves the connection up, so that TakeName may be called again. It stops the service
// if there is one. Close, KeepName, Run, TakeName and TakeNameAs may not run at the same time.
func (e *Endpoint) DropName() {
	e.StopService()
	e.dropLease()
}

// dropLease gives the lease back and forgets it, with the identity it was taken as.
func (e *Endpoint) dropLease() {
	e.stopLease()
	if e.giveUpLease != nil {
		e.giveUpLease() // stopLease may have left a goroutine in a log line: what it saw is not about the next lease
	}
	e.setLeaseKV(nil)
	e.setLeaseCancel(nil)
	e.leaseLost = nil
	e.setSession(SessionIdent{})
	e.pre.forgetLease()
	e.leaseGone.Store(false) // a loss seen while it was held does not count against the next
}

func (e *Endpoint) setLeaseKV(kv jetstream.KeyValue) {
	e.confirmMu.Lock()
	defer e.confirmMu.Unlock()
	e.leaseKV = kv
}

// setLeaseCancel writes leaseCancel: a Receiver reads it (startedFor).
func (e *Endpoint) setLeaseCancel(cancel context.CancelFunc) {
	e.confirmMu.Lock()
	defer e.confirmMu.Unlock()
	e.leaseCancel = cancel
}

// holdProbe is what Open read of the lease bucket in the first wave, before the lease is taken: the bucket, and the
// lease key as it stood. Neither is trusted: taking the lease is a compare-and-set that fails if the key has changed
// since, and then the full path below runs as if nothing had been read.
type holdProbe struct {
	kv  jetstream.KeyValue
	err error  // reading the key: ErrKeyNotFound or ErrKeyDeleted for one that is free
	rev uint64 // the revision of the delete or purge marker when err is ErrKeyDeleted
}

func (e *Endpoint) takeLease(ctx context.Context) (err error) {
	// A write follows ctx and, once ctx ends, gets leaseCleanupTimeout more to settle: a cancelled write would return
	// at once but the request may already be on its way, and the server could apply it after the cleanup below has
	// looked. A write that settles after ctx ended is deleted at the revision it returned. The deferred dropOwnLease
	// stays as the fallback for a write that failed, among them one that ran out its extra time, and takes a write whose
	// outcome is unknown whether or not ctx ended.
	earlier, unknown := e.leaseMayBeStored, false
	write := func(do func(wctx context.Context) (uint64, error)) (uint64, error) {
		wctx, wcancel := context.WithCancel(context.WithoutCancel(ctx))
		defer wcancel()
		stop := context.AfterFunc(ctx, func() { time.AfterFunc(leaseCleanupTimeout, wcancel) })
		defer stop()
		rev, werr := do(wctx)
		if werr != nil && !e.writeRefused(werr) {
			unknown = true
		}
		if werr == nil || unknown {
			e.leaseMayBeStored = true
		}
		if werr == nil && ctx.Err() != nil {
			dctx, dcancel := context.WithTimeout(context.Background(), leaseCleanupTimeout)
			defer dcancel()
			_ = e.leaseKV.Delete(dctx, e.key, jetstream.LastRevision(rev))
			return 0, ctx.Err()
		}
		return rev, werr
	}
	defer func() {
		if err != nil && (ctx.Err() != nil || unknown) && e.leaseKV != nil {
			e.dropOwnLease(nil)
		}
	}()
	kv := e.hold.kv
	if kv == nil {
		var err error
		if kv, err = e.js.KeyValue(ctx, store.LeaseBucket); err != nil {
			return fmt.Errorf("mash: lease bucket: %w", err)
		}
	}
	e.setLeaseKV(kv)
	// Each attempt is stamped with the time just before its write; the stamp of the write that wins is kept as the
	// serve's start (started), so a slow or retried write does not use up the start window before the lease is held.
	stamped := func(do func(wctx context.Context, val []byte) (uint64, error)) func(wctx context.Context) (uint64, error) {
		return func(wctx context.Context) (uint64, error) {
			if beforeLeaseWrite != nil {
				beforeLeaseWrite()
			}
			t := time.Now()
			rev, err := do(wctx, e.leaseAt(t))
			if err == nil {
				e.started.Store(t.UnixNano())
			}
			return rev, err
		}
	}
	// A released lease leaves a delete marker, which a plain Create refuses, so the Create, the read that finds the
	// marker and the update over it were three round trips. The update over the marker the open saw is one: it takes
	// the key only if nothing has been written to it since.
	if e.hold.err != nil && errors.Is(e.hold.err, jetstream.ErrKeyDeleted) && e.hold.rev > 0 {
		rev, err := write(stamped(func(wctx context.Context, val []byte) (uint64, error) { return kv.Update(wctx, e.key, val, e.hold.rev) }))
		if err == nil {
			e.leaseRev.Store(rev)
			e.keepLease()
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
	}
	rev, err := write(stamped(func(wctx context.Context, val []byte) (uint64, error) { return kv.Create(wctx, e.key, val) }))
	if errors.Is(err, jetstream.ErrKeyExists) {
		var ownErr error // why the endpoint's own lease could not be taken back: it is not held by another
		held := &LeaseHeldError{Name: e.key, Host: "?", PID: "?", Since: "?"}
		// The compare-and-set loses to any write made since the lease was read, a refresh by the holder among them. It
		// is then read once more and the takeover decided again, so a holder that refreshed in between is not mistaken
		// for one that cannot be taken over from.
		for attempt := 0; attempt < 2; attempt++ {
			cur, gerr := kv.Get(ctx, e.key)
			if gerr != nil {
				if ownErr != nil {
					ownErr = gerr
				}
				break
			}
			ownErr = nil // what this read finds decides anew
			if fenced(cur.Value()) {
				return fmt.Errorf("%w: %s", ErrDeprovisioned, e.Display())
			}
			var lv leaseValue
			if json.Unmarshal(cur.Value(), &lv) != nil {
				break
			}
			// The endpoint's own leftover lease carries its token too, and shares it with no other session.
			if e.cfg.LaunchToken != "" && lv.LaunchToken == e.cfg.LaunchToken && lv.Instance != e.instance && !e.warnedToken {
				e.warnedToken = true
				e.plainLog.Print("MASH_LAUNCH_TOKEN is shared with the session holding the lease; hooks cannot tell the two sessions apart (use a fresh value per launch)")
			}
			held.Host, held.PID, held.Since = lv.Host, lv.PID, lv.Since
			held.SameSession = e.sameSession(lv)
			// G270: a restarted session need not wait out the TTL for its dead predecessor. Only a holder on this
			// machine whose process is gone (holderGone: no such pid, or a pid whose start time is not the one
			// the lease recorded) is taken over. "This machine" is the lease's Machine equal to ours (boot and
			// pid namespace), not the hostname: hosts and containers can share a hostname, and a live remote
			// holder's pid is absent here (codex H1 on #44). A lease with no Machine, or a taker with none, is
			// never judged and expires normally. The same applies to an earlier serve of this same session, which
			// is alive but superseded (ADR 0092).
			reason := e.takeoverReason(lv)
			// The endpoint's own lease, left by a failed earlier call, is taken back with no grace and no log line. So is one
			// left by a write of this call whose reply was lost, unless the session is known: the reason is then "same",
			// and it is treated as a takeover from the same session, with the grace and the log line.
			mine := e.leaseMayBeStored && lv.Instance == e.instance
			if mine && (earlier || reason == "") {
				reason = "own"
			}
			if reason == "" {
				break
			}
			rev, uerr := write(stamped(func(wctx context.Context, val []byte) (uint64, error) {
				return kv.Update(wctx, e.key, val, cur.Revision())
			}))
			if uerr == nil {
				if reason != "own" {
					e.log.Print(e.tookOverLine(reason, lv))
				}
				if reason == "same" {
					e.startGrace()
				}
				e.leaseRev.Store(rev)
				e.keepLease()
				return nil
			}
			if mine { // whatever the reason: the holder read is this process, not another
				ownErr = uerr
			}
			if ctx.Err() != nil {
				break
			}
		}
		if ctx.Err() != nil {
			return ctx.Err() // cancelled while looking up the holder: not "held"
		}
		if ownErr != nil {
			return fmt.Errorf("mash: lease: %w", ownErr)
		}
		return held
	}
	if err != nil {
		return fmt.Errorf("mash: lease: %w", err)
	}
	e.leaseRev.Store(rev)
	e.keepLease()
	return nil
}

// leaseCleanupTimeout is how long a lease write of takeLease gets to settle once its ctx has ended, and how long the
// read and delete of the cleanup get; a write follows ctx until then.
var leaseCleanupTimeout = 2 * time.Second

// writeRefused reports whether a failed lease write was certainly not stored: the server answered no, nothing answered
// for the stream, or the server does not let this user publish to the key (that write gets no reply, only an error on
// the connection).
func (e *Endpoint) writeRefused(err error) bool {
	var apiErr *jetstream.APIError
	if errors.As(err, &apiErr) || errors.Is(err, jetstream.ErrNoStreamResponse) {
		return true
	}
	last := e.nc.LastError()
	if !errors.Is(last, nats.ErrPermissionViolation) {
		return false
	}
	subject, ok := parseViolation(last)
	return ok && subject == "$KV."+store.LeaseBucket+"."+e.key
}

// dropOwnLease is for a takeLease whose context ended or whose write has an unknown outcome: the server may have stored
// the lease write before the reply was lost, and Close is not called on a failed Open. The key is read again and, if it
// holds this process's lease, deleted at that revision, so the name is free at once instead of after the TTL. Errors are
// ignored: the lease then expires.
// still, unless nil, is asked after the read: while it is true, the revision read is of no later lease.
func (e *Endpoint) dropOwnLease(still func() bool) {
	ctx, cancel := context.WithTimeout(context.Background(), leaseCleanupTimeout)
	defer cancel()
	kv, _, _ := e.heldLease() // a Receiver calls this too
	if kv == nil {
		return
	}
	cur, err := kv.Get(ctx, e.key)
	if err != nil || cur == nil {
		return
	}
	var lv leaseValue
	if json.Unmarshal(cur.Value(), &lv) != nil || lv.Instance != e.instance || still != nil && !still() {
		return
	}
	_ = kv.Delete(ctx, e.key, jetstream.LastRevision(cur.Revision()))
}

// keepLease refreshes the lease from the moment it is taken until Close, so a
// slow start (the MCP handshake) cannot let it expire. A loss is reported on
// leaseLost, which Run watches.
func (e *Endpoint) keepLease() {
	ctx, cancel := context.WithCancel(context.Background())
	// Held here, not read from the fields: a goroutine of this lease may wake when the next one is held.
	done, lost := make(chan struct{}), make(chan error, 1)
	kv := e.leaseKV // DropName sets the field to nil
	e.hadName.Store(true)
	e.setLeaseCancel(cancel)
	e.leaseLost = lost
	var mu sync.Mutex // so that no loss is stored once givenUp is set
	givenUp := false
	e.giveUpLease = func() {
		mu.Lock()
		defer mu.Unlock()
		givenUp = true
	}
	var watching sync.WaitGroup
	told := &leaseLoss{done: make(chan struct{})}
	// lose marks the lease lost once, whoever saw it first: no more delivery or acks from this instant, the refresh and
	// the watch stop, and Run is told.
	lose := func(err error) {
		mu.Lock()
		defer mu.Unlock()
		if !givenUp {
			told.set(err) // first: who sees leaseGone finds why
			e.leaseGone.Store(true)
			select {
			case lost <- err:
			default:
			}
		}
		cancel()
	}
	e.confirmMu.Lock()
	e.leaseDone, e.loseOwn = done, lose
	e.confirmMu.Unlock()
	renew := make(chan struct{}, 1)
	e.receiveMu.Lock()
	e.renew, e.receivable = renew, told
	e.receiver.Store(nil)
	e.receiveMu.Unlock()
	e.nameFree.Store(false)
	watching.Add(1)
	go func() {
		defer watching.Done()
		e.watchLease(ctx, kv, e.key, lose)
	}()
	go func() {
		defer close(done)
		defer watching.Wait()
		defer cancel()
		t := time.NewTicker(LeaseRefresh)
		defer t.Stop()
		lastWrite := wakingClock() // the lease was just written
		var later *time.Timer      // a change in the waking count waiting to be written
		var laterC <-chan time.Time
		stopLater := func() {
			if later != nil {
				later.Stop()
				later, laterC = nil, nil
			}
		}
		defer stopLater()
		write := func() bool {
			if ctx.Err() != nil { // the lease may have been given up, and the next one taken
				return false
			}
			stopLater()
			lastWrite = wakingClock()
			if err := e.refreshLease(ctx, kv); err != nil {
				lose(err) // before the line, as in watchLease
				e.log.Print(err)
				return false
			}
			return true
		}
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				if !write() {
					return
				}
			case <-renew:
				if !write() {
					return
				}
			case <-e.waking.notify:
				// A change: write once the burst has settled, and no sooner than WakingWriteMin after the last write.
				if later == nil {
					later = time.NewTimer(max(WakingWriteMin-wakingClock().Sub(lastWrite), wakingCoalesce))
					laterC = later.C
				}
			case <-laterC:
				if !write() {
					return
				}
			}
		}
	}()
}

// leaseLoss is why one lease was lost: err is set before done is closed.
type leaseLoss struct {
	once sync.Once
	done chan struct{}
	err  error
}

func (l *leaseLoss) set(err error) { l.once.Do(func() { l.err = err; close(l.done) }) }

// LeaseWatchEvery is how often the lease key is read to see whether another session now holds it (watchLease). It is a
// variable so tests can shorten it, like LeaseRefresh. It is 5 s: a takeover is noticed within 5 s and takeoverGrace, 2x this, is 10 s, while delivery and ack stay fenced by a
// live lease read. A KV watch would be free but endpoint credentials lack the grants for one (issue #2046).
var LeaseWatchEvery = 5 * time.Second

// watchLease reads the lease named key every LeaseWatchEvery until ctx ends. An entry that is another instance's, or a
// deprovision's tombstone, means the lease is lost: lost is called once with the error a failed refresh would give (a
// LeaseLostError naming the new holder), and the watch ends. So a takeover is known within about a second, not at the
// next refresh (up to LeaseRefresh later), during which this endpoint would keep pulling the shared consumer and could
// acknowledge mail written to a client that no longer processes it.
//
// This is a read, not a JetStream KV Watch: a Watch creates an ordered consumer on the lease bucket's stream, which no
// endpoint's credentials allow (fixedPubKeyed grants a direct get of the endpoint's own lease key only). A key that is
// absent or deleted is not a loss: the refresh re-takes a free lease, or finds who took it. A failed read is retried at
// the next look.
func (e *Endpoint) watchLease(ctx context.Context, kv jetstream.KeyValue, key string, lost func(error)) {
	t := time.NewTicker(LeaseWatchEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		if ctx.Err() != nil { // both may have been ready, and the lease may be given up
			return
		}
		gctx, cancel := context.WithTimeout(ctx, LeaseWatchEvery*3)
		cur, err := kv.Get(gctx, key)
		cancel()
		if err != nil {
			continue
		}
		if fenced(cur.Value()) {
			lost(fmt.Errorf("%w: %s", ErrDeprovisioned, key))
			return
		}
		var lv leaseValue
		if json.Unmarshal(cur.Value(), &lv) != nil || lv.Instance == e.instance {
			continue
		}
		l := &LeaseLostError{Key: key, Host: lv.Host, PID: lv.PID, Since: lv.Since, SameSession: e.sameSession(lv)}
		lost(l) // before the line: a log that blocks must not keep the loss from being told
		e.log.Printf("lease: a newer session took %s (host %s, pid %s)", sap.Display(key), lv.Host, lv.PID)
		return
	}
}

// refreshLease renews the lease. A conflict means another session took the
// name (ours expired); that is fatal. Transport errors are retried next tick.
func (e *Endpoint) refreshLease(ctx context.Context, kv jetstream.KeyValue) error {
	e.waking.reconcile(ctx)
	if ctx.Err() != nil {
		return nil // the lease was given up meanwhile
	}
	e.startPruneAsked(time.Now())
	return e.refreshKey(ctx, kv, e.key, &e.leaseRev)
}

// refreshKey is refreshLease for the lease named key, whose last known revision is *revp.
func (e *Endpoint) refreshKey(ctx context.Context, kv jetstream.KeyValue, key string, revp *atomic.Uint64) error {
	val := e.lease()
	rev, err := kv.Update(ctx, key, val, revp.Load())
	if err == nil {
		revp.Store(rev)
		return nil
	}
	var apiErr *jetstream.APIError
	if !errors.As(err, &apiErr) || apiErr.ErrorCode != jetstream.JSErrCodeStreamWrongLastSequence {
		e.log.Printf("lease refresh: %v (will retry)", err)
		return nil
	}
	// Our revision is stale. Either an earlier refresh landed but its reply was
	// lost (the entry is still ours: adopt it), the entry expired during an
	// outage (re-take it if free), or another session holds the name.
	if cur, gerr := kv.Get(ctx, key); gerr == nil {
		if fenced(cur.Value()) {
			return fmt.Errorf("%w: %s", ErrDeprovisioned, e.Display())
		}
		var lv leaseValue
		if json.Unmarshal(cur.Value(), &lv) == nil && lv.Instance == e.instance {
			revp.Store(cur.Revision())
			if rev, uerr := kv.Update(ctx, key, val, cur.Revision()); uerr == nil {
				revp.Store(rev)
			} else {
				e.log.Printf("lease refresh: %v (will retry)", uerr)
			}
			return nil
		}
	} else if !errors.Is(gerr, jetstream.ErrKeyNotFound) && !errors.Is(gerr, jetstream.ErrKeyDeleted) {
		e.log.Printf("lease check: %v (will retry)", gerr)
		return nil
	}
	// Before the Create, also after another's value, whose holder may let go first: somebody else may have held it.
	e.markNameFree(key)
	rev, cerr := kv.Create(ctx, key, val)
	if cerr == nil {
		revp.Store(rev)
		return nil
	}
	if !errors.Is(cerr, jetstream.ErrKeyExists) {
		e.log.Printf("lease re-take: %v (will retry)", cerr) // e.g. a lost reply: next tick adopts it
		return nil
	}
	lost := &LeaseLostError{Key: key}
	if cur, gerr := kv.Get(ctx, key); gerr == nil {
		var lv leaseValue
		if json.Unmarshal(cur.Value(), &lv) == nil {
			if lv.Instance == e.instance {
				revp.Store(cur.Revision())
				return nil
			}
			lost.Host, lost.PID, lost.Since, lost.SameSession = lv.Host, lv.PID, lv.Since, e.sameSession(lv)
		}
	}
	return lost
}

// Run consumes mail and keeps the directory and lease current (presence is asked for on demand, ADR 0066)
// until ctx ends or the lease is lost.
func (e *Endpoint) Run(ctx context.Context, deliver Deliverer) error {
	// This serve's relay counters go to the state directory for `mash status` (another process).
	e.relay.persistTo(e.relayCountersPath(), e.Instance, e.log.Printf)
	defer e.relay.stop()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	e.runCtx.Store(&ctx)
	// The three goroutines below are joined before Run returns. The poller's interval is read here: a poller outliving
	// Run raced a test that changes DirectoryPoll after it (TestDirectoryLiveUpdate under -race).
	polled := make(chan struct{})
	every := DirectoryPoll
	go func() { e.pollDirectory(ctx, every); close(polled) }()
	sampled := make(chan struct{})
	go func() { e.sampleTraffic(ctx); close(sampled) }()
	recorded := make(chan struct{})
	go func() { e.recordHookStates(ctx); close(recorded) }()
	// Each of the three may be stuck in a log line on a terminal that blocks: they are not waited for without limit,
	// and one limit covers all three, so that Close is reached and releases the lease.
	defer func() {
		cancel()
		late := time.After(leaseStopWait)
		for _, done := range []chan struct{}{recorded, sampled, polled} {
			select {
			case <-done:
			case <-late:
				return
			}
		}
	}()
	stop, err := e.consume(ctx, deliver)
	if err != nil {
		return err
	}
	defer stop()
	select {
	case <-ctx.Done():
		return nil
	case err := <-e.leaseLost: // nil channel (no lease) never fires
		return err
	}
}

// connEnd is how a connection with KeepTrying ended.
type connEnd struct {
	ours   atomic.Bool // the endpoint closes it itself
	closed atomic.Bool // the client closed it for good
}

// Closed reports, for a connection with KeepTrying, that the NATS client closed it for good: only a new endpoint
// connects again.
func (e *Endpoint) Closed() bool { return e.ended != nil && e.ended.closed.Load() }

// connState is a connection as its callbacks last gave it.
type connState struct {
	down       bool
	reason     error // the newest, while down
	reconnects uint64
}

func read(p *atomic.Pointer[connState]) connState {
	if p != nil {
		if s := p.Load(); s != nil {
			return *s
		}
	}
	return connState{}
}

// Down reports, for a connection with IgnoreAuthErrorAbort, that it is down. It never waits for the NATS client.
func (e *Endpoint) Down() bool { return read(e.down).down }

// ConnState is Down and, from the same moment, how often the connection was made anew. It never waits either.
func (e *Endpoint) ConnState() (down bool, reconnects uint64) {
	s := read(e.down)
	return s.down, s.reconnects
}

// NameLost reports that the name TakeName took is lost; KeepName returns why, once.
func (e *Endpoint) NameLost() bool { return e.leaseGone.Load() }

// Gone ends once a connection with IgnoreAuthErrorAbort has closed, by Close too; context.Cause says why. It is nil for
// any other connection. It never waits for the NATS client.
func (e *Endpoint) Gone() context.Context { return e.gone }

// ClientState asks the NATS client whether the connection is up and how often it was made anew. Unlike ConnState it
// does not lag behind the callbacks, but it can wait for the client, which holds its lock while it connects.
func (e *Endpoint) ClientState() (up bool, reconnects uint64) {
	up = e.nc.Status() == nats.CONNECTED // first: a connection made anew after it is then counted
	return up, e.nc.Stats().Reconnects
}

// KeepName is for a holder of the name that does not Run: it keeps the directory current until ctx ends (nil) or the name
// is lost (why, as Run returns it). Call it after TakeName has returned. Only one of Run and KeepName may be used, one
// call at a time; DropName may not run beside it. A loss is returned at once, while the directory poller, told to end,
// may still be running.
func (e *Endpoint) KeepName(ctx context.Context) error {
	lost := e.leaseLost
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	polled := make(chan struct{})
	every := DirectoryPoll // read here, as in Run
	go func() { e.pollDirectory(ctx, every); close(polled) }()
	select {
	case <-ctx.Done():
		// The poller may be stuck in a log line on a terminal that blocks: it is not waited for without limit.
		select {
		case <-polled:
		case <-time.After(leaseStopWait):
		}
		return nil
	case err := <-lost:
		return err // not waited for: the caller stops answering for the name
	}
}

// Disconnected is why the connection is down: nil while it is up or no reason is known. With IgnoreAuthErrorAbort it
// is what the callbacks said last; the NATS client is not asked, as it holds its lock while it connects again.
func (e *Endpoint) Disconnected() error {
	if e.down != nil {
		return read(e.down).reason
	}
	if e.nc.IsConnected() {
		return nil
	}
	return e.nc.LastError()
}

// Close releases the lease and closes the connection. While connected, the empty messages still due after an error
// (endBeside) have until ackTimeout after the start of Close; a release that takes that long leaves them no more.
func (e *Endpoint) Close() {
	until := time.Now().Add(ackTimeout)
	e.delivery.stopWake()
	e.StopService()
	e.stopLease()
	if e.ended != nil {
		e.ended.ours.Store(true)
	}
	s := e.svc()
	if s == nil {
		e.nc.Close()
		return
	}
	s.barEndWaits() // before the Wait, so that no Add runs beside it
	ended := make(chan struct{})
	go func() {
		s.ending.Wait()
		close(ended)
	}()
	if e.nc.Status() == nats.CONNECTED {
		select {
		case <-ended:
		case <-time.After(time.Until(until)):
		}
	}
	e.nc.Close()
	<-ended // the close ends their wait for the server
}

// stopLease stops the lease's refresh and releases the lease, where there is one.
func (e *Endpoint) stopLease() {
	e.receiveMu.Lock()
	e.receivable = nil // a StartReceiving still under way registers nothing
	r := e.receiver.Load()
	e.receiveMu.Unlock()
	if r != nil {
		r.Stop() // first: the unconfirmed mail goes back before the name does
	}
	done := e.leaseDone
	e.givenUp.Store(&done) // before the release: a verdict kept from before it no longer counts for Confirm
	e.awaitConfirms()      // the ones already past their check acknowledge while the lease is still held
	if e.leaseCancel != nil {
		e.leaseCancel()
		// The lease's own goroutines may be stuck in a log line on a terminal that blocks: they are not waited for
		// without limit, and the lease is released either way.
		select {
		case <-e.leaseDone:
		case <-time.After(leaseStopWait):
		}
	}
	// Always attempt the release (ADR 0013), so a brief disconnect that reconnects still frees the name. A connection
	// that cannot come back costs at most disconnectedReleaseTimeout, then the lease expires.
	if e.leaseKV != nil {
		limit := releaseTimeout
		if !e.nc.IsConnected() {
			limit = disconnectedReleaseTimeout
		}
		ctx, cancel := context.WithTimeout(context.Background(), limit)
		if err := e.releaseLease(ctx); err != nil {
			// The same terminal must not hold up the end of the program here.
			said := make(chan struct{})
			go func() {
				e.log.Printf("lease release: %v; the next session waits up to %s for it to expire", err, store.LeaseTTL)
				close(said)
			}()
			select {
			case <-said:
			case <-time.After(leaseStopWait):
			}
		}
		cancel()
	}
}

// leaseStopWait bounds Run's, Close's and TakeName's waits on things that can stick in a log line.
const leaseStopWait = 2 * time.Second

// releaseTimeout bounds Close's lease release, retries included.
var releaseTimeout = 3 * time.Second

// disconnectedReleaseTimeout bounds the release when the connection is down, reconnecting or revoked.
var disconnectedReleaseTimeout = time.Second

// releaseLease deletes this session's lease, so the next session can take the name at once instead of waiting out
// the TTL (G270). The last known revision may be stale (a refresh landed but its reply was lost): on a revision
// conflict the entry is re-read and deleted at its current revision if it is still this instance's; another
// instance's lease is never touched. Transport errors are retried until ctx ends.
func (e *Endpoint) releaseLease(ctx context.Context) error {
	return e.releaseKey(ctx, e.key, &e.leaseRev)
}

// releaseKey is releaseLease for the lease named key (see refreshKey).
func (e *Endpoint) releaseKey(ctx context.Context, key string, revp *atomic.Uint64) error {
	rev := revp.Load()
	for {
		err := e.leaseKV.Delete(ctx, key, jetstream.LastRevision(rev))
		if err == nil {
			return nil
		}
		var apiErr *jetstream.APIError
		if errors.As(err, &apiErr) && apiErr.ErrorCode == jetstream.JSErrCodeStreamWrongLastSequence {
			cur, gerr := e.leaseKV.Get(ctx, key)
			switch {
			case errors.Is(gerr, jetstream.ErrKeyNotFound) || errors.Is(gerr, jetstream.ErrKeyDeleted):
				return nil // already gone
			case gerr == nil:
				var lv leaseValue
				if json.Unmarshal(cur.Value(), &lv) != nil || lv.Instance != e.instance {
					return nil // another session holds it now: not ours to release
				}
				rev = cur.Revision()
				continue
			default:
				err = gerr
			}
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("%w (last: %v)", ctx.Err(), err)
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// Name is this endpoint's instance token.
func (e *Endpoint) Name() string { return e.ident.Instance }

// Key is this endpoint's directory key (the flat key, owner_group_instance). It is what the endpoint signs as, what its
// stream, lease and directory record are keyed by, and what who and the mail labels carry.
func (e *Endpoint) Key() string { return e.key }

// Display is this endpoint as people read it: owner.group.instance. Key stays the storage and signing form.
func (e *Endpoint) Display() string { return e.ident.String() }

// Address is this endpoint's address.
func (e *Endpoint) Address() sap.Address { return e.ident }

// Dropped counts forged or malformed mail that was discarded.
func (e *Endpoint) Dropped() int64 { return e.dropped.Load() }

// Conn exposes the connection (for the CLI's live prompts).
func (e *Endpoint) Conn() *nats.Conn { return e.nc }

// Identity is this endpoint's signing identity.
func (e *Endpoint) Identity() sapsdk.Identity { return e.sid }

// skewOf is the server's clock minus the local one, the server's time being taken as read at the midpoint of the
// request (t0 to t1). A zero server time (an old server that sends none) is no reading.
func skewOf(server, t0, t1 time.Time) (time.Duration, bool) {
	if server.IsZero() {
		return 0, false
	}
	return server.Sub(t0.Add(t1.Sub(t0) / 2)), true
}

// noteServerTime records the skew from a server timestamp that came back on a call made anyway (the consumer info at
// each lease refresh), so measuring the clock adds no traffic.
func (e *Endpoint) noteServerTime(server, t0, t1 time.Time) {
	if d, ok := skewOf(server, t0, t1); ok {
		e.skew.Store(int64(d))
		e.skewSet.Store(true)
	}
}

// ClockSkew is the server's clock minus this machine's as of the last lease refresh; ok is false before the first
// reading. A skew beyond sap.LiveSkew makes peers look offline (live signatures are refused) and mail [stale].
func (e *Endpoint) ClockSkew() (time.Duration, bool) {
	return time.Duration(e.skew.Load()), e.skewSet.Load()
}
