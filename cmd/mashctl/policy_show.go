//go:build policy

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	madmin "github.com/bogworks/mash/internal/admin"
	"github.com/bogworks/mash/internal/cellwidth"
	"github.com/bogworks/mash/internal/cliframe"
	"github.com/bogworks/mash/internal/config"
	"github.com/bogworks/mash/internal/ctl"
	"github.com/bogworks/mash/internal/listset"
	"github.com/bogworks/mash/internal/policy"
	"github.com/bogworks/mash/internal/policy/engine"
	"github.com/bogworks/mash/internal/policyapply"
	"github.com/bogworks/mash/internal/policydoc"
	"github.com/bogworks/mash/internal/policyserve"
)

// showWidth is the longest line show prints (REQ-012: context lines are under 80 columns).
const showWidth = 79

// policyServer is one server that answered, by the ID it reports. Two servers may share a name, so the ID is the
// identity; the name is only what is printed.
type policyServer struct {
	ID, Name string
	// JWT is the account JWT the server applies; "" when it answered without one (it has not loaded the account, or
	// its record could not be taken), so its generation is not proved.
	JWT string
	// NotLoaded is true when the server answered that it does not have the account.
	NotLoaded bool
}

// policyServerRecords is what the servers say about the account when they were asked: those that answer now, each
// with the account JWT it applies (REQ-014).
type policyServerRecords struct {
	Servers []policyServer
	// Complete says the set of servers is authoritative (apply.ServerSet.Complete): the ping was answered by as many
	// servers as the routes and the configuration say the cluster has, with no gateways and no second cluster. A
	// member that answered neither the ping nor ACCOUNTZ is then not hiding: without this, a silent server that the
	// status never recorded would leave every server shown "in force".
	Complete bool
	// Limits are the size limits the servers report, read as the engine reads them (policyserve.ReadServers);
	// LimitsErr says why they are not known, when the servers did not all report.
	Limits    []listset.ServerLimits
	LimitsErr error
}

// policyServersAnswering asks each server, through the system account, which account record it applies
// ($SYS.REQ.SERVER.PING.ACCOUNTZ) and joins the replies on the server ID. A test replaces it. It fails when the
// system account credentials are not configured or the servers cannot be asked: show then says so and falls back on
// the ledger's last status. The request is made here, not through policyapply.NATSCluster.AccountJWTs, because that
// one keys its answer by server name and drops a second server of the same name.
var policyServersAnswering = func(ctx context.Context, cfg config.Config, env func(string) string, account string) (policyServerRecords, error) {
	nc, err := connectSys(cfg, "", env)
	if err != nil {
		return policyServerRecords{}, err
	}
	defer nc.Close()
	cl := policyapply.NATSCluster{Conn: nc, Inventory: serverCount(cfg)}
	set, err := cl.Servers(ctx)
	if err != nil {
		return policyServerRecords{}, err
	}
	byID := map[string]*policyServer{}
	var order []string
	complete := set.Complete(cl.Inventory)
	for _, r := range set.Servers {
		if r.ID != "" && byID[r.ID] == nil {
			byID[r.ID] = &policyServer{ID: r.ID, Name: r.Name}
			order = append(order, r.ID)
		}
	}
	replies, err := accountzReplies(ctx, nc, account, len(order))
	if err != nil {
		return policyServerRecords{}, err
	}
	for _, r := range replies {
		sv := byID[r.ID]
		if sv == nil {
			sv = &policyServer{ID: r.ID}
			byID[r.ID] = sv
			order = append(order, r.ID)
		}
		if r.Name != "" {
			sv.Name = r.Name
		}
		sv.JWT, sv.NotLoaded = r.JWT, r.NotLoaded
	}
	out := policyServerRecords{Complete: complete}
	infos, lerr := policyserve.ReadServers(ctx, nc, max(serverCount(cfg), len(order), 1))
	// ReadServers returns the servers that did report with the error when others are silent: both are kept.
	out.Limits = policyserve.Limits(infos)
	out.LimitsErr = lerr
	for _, id := range order {
		out.Servers = append(out.Servers, *byID[id])
	}
	return out, nil
}

// accountzReplies sends the ACCOUNTZ request and collects one reply per server ID until want have answered, or the
// servers go quiet. A reply with no server ID is ignored, a repeat of an ID is ignored, and a JWT over the account
// limit is taken as no record (so the server's generation is not proved).
func accountzReplies(ctx context.Context, nc *nats.Conn, account string, want int) ([]policyServer, error) {
	body, err := json.Marshal(struct {
		Account string `json:"account"`
	}{account})
	if err != nil {
		return nil, err
	}
	inbox := nc.NewRespInbox()
	sub, err := nc.SubscribeSync(inbox)
	if err != nil {
		return nil, err
	}
	defer func() { _ = sub.Unsubscribe() }()
	if err := nc.PublishMsg(&nats.Msg{Subject: "$SYS.REQ.SERVER.PING.ACCOUNTZ", Reply: inbox, Data: body}); err != nil {
		return nil, err
	}
	if err := nc.Flush(); err != nil {
		return nil, err
	}
	const first, settle, total = 2 * time.Second, 500 * time.Millisecond, 4 * time.Second
	var out []policyServer
	seen := map[string]bool{}
	start, wait := time.Now(), first
	for ctx.Err() == nil && len(seen) < max(want, 1) && len(seen) < 4096 {
		left := total - time.Since(start)
		if left <= 0 {
			break
		}
		msg, err := sub.NextMsg(min(wait, left))
		if err != nil {
			if errors.Is(err, nats.ErrTimeout) {
				break
			}
			return nil, err
		}
		wait = settle
		var r struct {
			Server struct {
				Name string `json:"name"`
				ID   string `json:"id"`
			} `json:"server"`
			Data *struct {
				Account *struct {
					JWT string `json:"jwt"`
				} `json:"account_detail"`
			} `json:"data"`
			Error *struct {
				Description string `json:"description"`
			} `json:"error"`
		}
		if len(msg.Data) > 4*policy.AccountJWTLimit || json.Unmarshal(msg.Data, &r) != nil || r.Server.ID == "" || seen[r.Server.ID] {
			continue
		}
		seen[r.Server.ID] = true
		sv := policyServer{ID: r.Server.ID, Name: r.Server.Name}
		if r.Error == nil && r.Data != nil && r.Data.Account != nil && len(r.Data.Account.JWT) <= policy.AccountJWTLimit {
			sv.JWT = r.Data.Account.JWT
		}
		if r.Error != nil && r.Error.Description == "Account "+account+" does not exist" {
			sv.NotLoaded = true
		}
		out = append(out, sv)
	}
	return out, ctx.Err()
}

// policyShowServer is one server's row: the generation it holds, or, for a server that did not answer, the last one seen.
type policyShowServer struct {
	Server string `json:"server"`
	// ID is the server's own ID, for a server that answered. The ledger's status records servers by name only, so a
	// row made from the status alone has none.
	ID string `json:"id,omitempty"`
	// Reachable is nil when the servers were not asked (no system account credentials): the generation is then the
	// one the last apply recorded.
	Reachable *bool `json:"reachable"`
	// Gen is proved: set only for a server that answered with an account record the ledger knows. When the servers
	// were not asked it is the generation the last apply recorded, and counts for nothing.
	Gen      *uint64 `json:"generation"`
	LastSeen *uint64 `json:"last_seen_generation,omitempty"`
}

// policyShowEntry is a rule between groups or an exception between two endpoints, with the verbs it allows or denies.
type policyShowEntry struct {
	Kind  string   `json:"kind"`
	From  string   `json:"from"`
	To    string   `json:"to"`
	Reach string   `json:"reach"` // allowed or denied
	Verbs []string `json:"verbs"`
}

type policyShowSize struct {
	Bytes      int `json:"bytes"`
	LimitBytes int `json:"limit_bytes"`
	Endpoints  int `json:"endpoints"`
	Room       int `json:"room_endpoints"`
	// Estimate is true when Bytes is measured from this owner's endpoints with no revocations, because no applied
	// account JWT was read; false when Bytes is the length of the account JWT the ledger holds for the generation in force.
	Estimate bool `json:"estimate"`
}

type policyShowWarning struct {
	Group     string   `json:"group"`
	Endpoints []string `json:"endpoints"`
}

type policyShowLatest struct {
	Generation uint64 `json:"generation"`
	State      string `json:"state"`
}

// policyShowJSON is the --json answer of show. Sizes are bytes. The detail fields are present only with --detail.
type policyShowJSON struct {
	Owner             string              `json:"owner"`
	InForce           bool                `json:"in_force"` // the servers were asked, the set is complete and every one is proved on the generation
	ServersAsked      bool                `json:"servers_asked"`
	ServersComplete   bool                `json:"servers_complete"` // the servers asked are all the cluster has (the ping set was authoritative)
	Generation        uint64              `json:"generation"`
	PendingGeneration *uint64             `json:"pending_generation"`
	ServersOnTarget   int                 `json:"servers_on_generation"` // proved by the server's own record; 0 when not asked
	ServersTotal      int                 `json:"servers_total"`
	ServersFrom       string              `json:"servers_from"`
	Servers           []policyShowServer  `json:"servers"`
	Defaults          map[string]string   `json:"defaults"`
	Rules             []policyShowEntry   `json:"rules"`
	Exceptions        []policyShowEntry   `json:"exceptions"`
	Size              *policyShowSize     `json:"size"`
	Warnings          []policyShowWarning `json:"warnings"`
	// Unbound names the endpoints issued before the policy that it does not bind (REQ-010); absent when there are none.
	Unbound []string `json:"unbound,omitempty"`
	// UnboundError says why the endpoints could not be checked, so a reader of the JSON can tell that from none.
	UnboundError string              `json:"unbound_error,omitempty"`
	Endpoints    map[string][]string `json:"endpoints,omitempty"`
	Latest       *policyShowLatest   `json:"latest_attempt,omitempty"`
	// PendingFileSHA256 is "sha256:<hex>" of the file the pending generation was made from; absent with none pending.
	PendingFileSHA256 string `json:"pending_file_sha256,omitempty"`
}

// ledgerCapture is the Reader of policydoc with a copy of what it read, so one read of the ledger feeds both
// policydoc.Show and the parts show needs beyond it (the list set itself and the pending record).
type ledgerCapture struct {
	*policyapply.KVLedger
	account    string
	rec        listset.Record
	ls         listset.ListSet
	pending    listset.Record
	hasPending bool
	// own says which revocations are mash's (policyapply.HoldsCommitted).
	own policyapply.OwnKeys
}

// appliedJWTs are the account JWTs the ledger holds for the generation in force and for the pending one, each "" when
// none was stored or when the ledger moved while they were read (so they cannot be taken to belong to the record
// that was captured).
type appliedJWTs struct {
	InForce, Pending string
}

// readAppliedJWTs reads the JWTs that belong to the captured records. The ledger keeps them beside the records but
// they are read after the snapshot, so a concurrent apply could pair a new JWT with the old record. The records are
// read again after the JWTs: if either changed, no JWT is taken and the generations are unproved.
func readAppliedJWTs(l *policyapply.KVLedger, c *ledgerCapture) (appliedJWTs, error) {
	var out appliedJWTs
	var err error
	if c.rec.Generation != 0 {
		if out.InForce, err = l.InForceJWT(); err != nil {
			return appliedJWTs{}, err
		}
	}
	if c.hasPending {
		if out.Pending, err = l.PendingJWT(); err != nil {
			return appliedJWTs{}, err
		}
	}
	rec, err := l.InForce()
	if err != nil {
		return appliedJWTs{}, err
	}
	pend, has, err := l.Pending()
	if err != nil {
		return appliedJWTs{}, err
	}
	if rec != c.rec || has != c.hasPending || (has && pend != c.pending) {
		return appliedJWTs{}, nil
	}
	return out, nil
}

// Account is the account the ledger is for (policydoc.Reader).
func (c *ledgerCapture) Account() string { return c.account }

func (c *ledgerCapture) InForceViewAndStatus(ctx context.Context) (listset.Record, listset.ListSet, bool, listset.Record, bool, policyapply.Status, bool, error) {
	rec, ls, ok, pending, hasPending, st, statusOK, err := c.KVLedger.InForceViewAndStatus(ctx)
	c.rec, c.ls, c.pending, c.hasPending = rec, ls, pending, hasPending
	return rec, ls, ok, pending, hasPending, st, statusOK, err
}

// policyState is what the policy commands read before they say anything: the configuration, the admin connection, the
// ledger of the account's policy and what it holds, which servers answer and the JWTs the ledger keeps.
type policyState struct {
	cfg     config.Config
	adm     *madmin.Admin
	ctx     context.Context
	close   func()
	account string
	ledger  *policyapply.KVLedger
	capt    *ledgerCapture
	res     policydoc.ShowResult
	jwts    appliedJWTs
	// probed is what the servers said; nil when they were not asked, and probeErr says why.
	probed   *policyServerRecords
	probeErr error
}

// openPolicyState reads the state of the policy for the configured owner, over the connection the admin credentials
// open, so mashctl may run on another machine than the servers. A failure comes back as the error to report. openFail
// makes that error when the admin connection cannot be opened; the caller must call close when it is done.
func openPolicyState(env func(string) string, lookup config.Lookup, openFail func(config.Config, error) error) (*policyState, error) {
	cfg, err := loadCtlConfig(env, lookup, true)
	if err != nil {
		return nil, failErr(err)
	}
	if err := policyReadStop(cfg, env); err != nil {
		return nil, err
	}
	cant := func(err error) error {
		return cliframe.Failf("cannot read the policy state: %s", config.Clean(err.Error()))
	}
	bucket, err := policyapply.PolicyBucket(env(policyapply.PolicyBucketEnv), cfg.Owner)
	if err != nil {
		return nil, cliframe.Failf("cannot read the policy state: %s", config.Clean(err.Error())).
			WithHint("export " + policyapply.PolicyBucketEnv + "=<prefix>_{owner}_policy")
	}
	adm, ctx, closeAdmin, err := ctl.OpenAdminWith("mashctl policy", cfg, env, nats.NoReconnect(), nats.IgnoreDiscoveredServers(), nats.Timeout(statusDeadline))
	if err != nil {
		if f := serverAddrErr(err); f != nil {
			return nil, f
		}
		return nil, openFail(cfg, err)
	}
	fail := func(err error) (*policyState, error) {
		closeAdmin()
		return nil, err
	}
	account, err := credsAccountKey(cfg.AdminCreds)
	if err != nil {
		return fail(cliframe.Failf("cannot read the policy state: the admin credentials: %s", config.Clean(err.Error())))
	}
	js, err := jetstream.New(adm.Conn())
	if err != nil {
		return fail(cant(err))
	}
	ledger, err := policyapply.NewKVLedger(ctx, js, account, policyapply.KVLedgerOptions{Bucket: bucket})
	if err != nil {
		return fail(cant(err))
	}
	capt := &ledgerCapture{KVLedger: ledger, account: account}
	res, err := policydoc.Show(ctx, capt)
	if err != nil {
		return fail(cant(err))
	}
	recs, probeErr := policyServersAnswering(ctx, cfg, env, account)
	jwts, err := readAppliedJWTs(ledger, capt)
	if err != nil {
		return fail(cant(err))
	}
	if capt.own, err = policyapply.ReadOwnKeys(ctx, adm); err != nil {
		return fail(cant(err))
	}
	st := &policyState{cfg: cfg, adm: adm, ctx: ctx, close: closeAdmin, account: account, ledger: ledger, capt: capt, res: res, jwts: jwts, probeErr: probeErr}
	if probeErr == nil {
		st.probed = &recs
	}
	return st, nil
}

// runPolicyShow is `mashctl policy show`: the policy in force, read from the account's ledger over the connection
// the admin credentials open, so mashctl may run on another machine than the servers. Exit 0 whenever the state could be
// read, partial or not; 1 when it could not; 2 for a wrong command line.
func runPolicyShow(args []string, g cliframe.Global, env func(string) string, lookup config.Lookup, stdout, stderr io.Writer) int {
	jsonOut, detail := g.JSON, g.Detail
	for _, a := range args {
		switch {
		case a == "-h" || a == "--help":
			fmt.Fprint(stdout, policyUsage)
			return 0
		case strings.HasPrefix(a, "-") && a != "-":
			return cliframe.ReportFold(stdout, stderr, unknownFlag(a).WithHint(policyHint("show")), jsonOut)
		default:
			return cliframe.ReportFold(stdout, stderr, unknownArgument(a).WithHint(policyHint("show")), jsonOut)
		}
	}
	st, err := openPolicyState(env, lookup, func(_ config.Config, err error) error {
		if f := serverFailErr(err); f != nil {
			return f
		}
		return cliframe.Failf("cannot read the policy state: %s", config.Clean(strings.TrimPrefix(err.Error(), "mashctl policy: ")))
	})
	if err != nil {
		return cliframe.ReportFold(stdout, stderr, err, jsonOut)
	}
	defer st.close()
	cfg, res, capt, jwts, probeErr := st.cfg, st.res, st.capt, st.jwts, st.probeErr
	probed := st.probed
	v, warns, err := buildPolicyShow(cfg, res, capt, probed, jwts, detail)
	if err != nil {
		return cliframe.ReportFold(stdout, stderr, cliframe.Failf("cannot read the policy state: %s", config.Clean(err.Error())), jsonOut)
	}
	v.ServersFrom = serversSource(cfg)
	if probed != nil && !probed.Complete {
		warns = append(warns, "warning: the servers that answered may not be all the cluster has, so in force is not claimed; a server that never answered is not shown")
	}
	if probeErr != nil && len(v.Servers) > 0 {
		warns = append(warns, "warning: the servers were not asked, so a silent one is not shown as such; the generations are those the last apply recorded")
	} else if probeErr != nil {
		warns = append(warns, "warning: the servers were not asked and the ledger records no server generations, so none are shown; this does not say the policy is not in force")
	}
	if h := res.Header.InForceGeneration; h > 0 {
		ub, bad, uerr := engine.Unbound(st.ctx, newUnboundSource(st), cfg.Owner)
		for _, b := range bad {
			warns = append(warns, cliframe.Fold("warning: "+badRecordText(b)))
		}
		if uerr != nil {
			v.UnboundError = config.Clean(uerr.Error())
			warns = append(warns, unboundCouldNotLine(unboundCouldNot(uerr)))
		} else {
			v.Unbound = ub
			warns = append(warns, unboundWarning(ub, detail, true, true, runAgain(g, false)...)...)
		}
	}
	if jsonOut {
		writeJSON(stdout, v)
		for _, w := range warns {
			fmt.Fprintln(stderr, w)
		}
		return 0
	}
	fmt.Fprint(stdout, renderPolicyShow(v, detail))
	if probeErr == nil {
		fmt.Fprintln(stderr, "info: asked the servers of "+v.ServersFrom)
	}
	for _, w := range warns {
		fmt.Fprintln(stderr, w)
	}
	return 0
}

// serversSource says where the servers asked came from: "config.json", "--server", or the variable.
func serversSource(cfg config.Config) string {
	src := cfg.Source["servers"]
	switch {
	case strings.HasPrefix(src, "flag:"):
		return strings.TrimPrefix(src, "flag:")
	case src == "":
		return "config.json"
	}
	return src
}

// buildPolicyShow turns what the ledger holds into the view. recs is what the servers said when they were asked (nil
// when they were not: the generations are then those the last status recorded). pendingJWT is the account JWT pushed
// for the pending generation, when there is one, and the one the ledger holds for the generation in force (applied;
// readAppliedJWTs). warns are the stderr lines, in order.
func buildPolicyShow(cfg config.Config, res policydoc.ShowResult, c *ledgerCapture, recs *policyServerRecords, applied appliedJWTs, detail bool) (policyShowJSON, []string, error) {
	h := res.Header
	v := policyShowJSON{Owner: cfg.Owner, Generation: h.InForceGeneration, Servers: []policyShowServer{}, Defaults: map[string]string{},
		Rules: []policyShowEntry{}, Exceptions: []policyShowEntry{}, Warnings: []policyShowWarning{}}
	target := h.InForceGeneration
	if c.hasPending && c.pending.Generation > target {
		p := c.pending.Generation
		v.PendingGeneration, target = &p, p
		if !c.pending.Received.IsZero() {
			v.PendingFileSHA256 = c.pending.Received.String()
		}
	}
	var comp *listset.Compiled
	if res.ListSetInForce {
		var err error
		if comp, err = listset.Compile(c.ls); err != nil {
			return v, nil, err
		}
	}
	// Rows. A server that answered is a row by its ID, whatever the status recorded; its generation is what its own
	// applied record proves, and nil (unknown, never counted) when the record is not one the ledger knows. The status
	// records servers by name only, so it is joined on name where no ID exists: a recorded server is taken to be one
	// that answered when its name matches an answering one (one for one, in the status's order), and what is left over
	// is a server that did not answer, shown with the generation last seen.
	if recs == nil {
		for _, s := range h.Servers {
			v.Servers = append(v.Servers, policyShowServer{Server: s.Server, Gen: s.Generation})
		}
	} else {
		recGen := serverGenerations(recs, h.InForceGeneration, applied.InForce, v.PendingGeneration, applied.Pending, c.own)
		up := true
		for _, sv := range recs.Servers {
			name := sv.Name
			if name == "" {
				name = sv.ID
			}
			v.Servers = append(v.Servers, policyShowServer{Server: name, ID: sv.ID, Reachable: &up, Gen: recGen[sv.ID]})
		}
		down := false
		for _, s := range unansweredServers(h.Servers, recs) {
			v.Servers = append(v.Servers, policyShowServer{Server: s.Server, Reachable: &down, LastSeen: s.Generation})
		}
		for _, s := range v.Servers {
			if s.Gen != nil && *s.Gen == target && target != 0 {
				v.ServersOnTarget++
			}
		}
	}
	sort.SliceStable(v.Servers, func(i, j int) bool {
		a, b := v.Servers[i], v.Servers[j]
		if a.Server != b.Server {
			return a.Server < b.Server
		}
		return a.ID < b.ID
	})
	v.ServersAsked = recs != nil
	v.ServersComplete = recs != nil && recs.Complete
	v.ServersTotal = len(v.Servers)
	// In force only when the servers were asked, the set of servers is complete, none is unreachable, and every one is
	// proved on the generation in force by its own applied record.
	v.InForce = v.ServersComplete && v.PendingGeneration == nil && h.InForceGeneration != 0 && v.ServersTotal > 0 && v.ServersOnTarget == v.ServersTotal
	if detail && h.Latest != nil {
		v.Latest = &policyShowLatest{Generation: h.Latest.Generation, State: h.Latest.State}
	}
	if !res.ListSetInForce {
		return v, nil, nil
	}
	v.Owner = res.View.Owner
	v.Defaults = map[string]string{"mail": "denied", "prompt": "denied", "status": "allowed", "heartbeat": "allowed"}
	v.Rules, v.Exceptions = policyShowEntries(res.View)
	sz, err := listset.MeasureEndpoints(comp, 0, 0)
	if err != nil {
		return v, nil, err
	}
	v.Size = &policyShowSize{Bytes: sz.AccountBytes, LimitBytes: sz.Limit, Endpoints: sz.Endpoints, Room: max(sz.Ceiling-sz.Endpoints, 0), Estimate: true}
	if n := len(applied.InForce); n > 0 && sz.AvgPerEndpoint > 0 {
		// The account JWT the ledger holds for the generation in force is the size, revocations included.
		v.Size.Bytes, v.Size.Estimate = n, false
		v.Size.Room = max((sz.Limit-n)/int(sz.AvgPerEndpoint), 0)
	}
	var warns []string
	var addrs []string
	groups := map[string][]string{}
	for _, s := range res.View.Senders {
		addrs = append(addrs, s.Sender)
		parts := strings.Split(s.Sender, ".")
		if len(parts) == 3 {
			groups[parts[1]] = append(groups[parts[1]], parts[2])
		}
	}
	for _, u := range listset.UncoveredGroups(fileOfView(res.View), addrs) {
		v.Warnings = append(v.Warnings, policyShowWarning{Group: u.Group, Endpoints: u.Endpoints})
		warns = append(warns, u.Warning())
		if detail {
			warns = append(warns, u.Detail()...)
		}
	}
	if detail {
		v.Endpoints = groups
	}
	return v, warns, nil
}

// unansweredServers are the servers the status records that are not among those that answered. The status records
// names only, so a recorded server answered when its name matches an answering one's name (its ID when it has none),
// one for one, in the status's order.
func unansweredServers(recorded []policyapply.ServerGeneration, recs *policyServerRecords) []policyapply.ServerGeneration {
	answering := map[string]int{}
	for _, sv := range recs.Servers {
		name := sv.Name
		if name == "" {
			name = sv.ID
		}
		answering[name]++
	}
	var out []policyapply.ServerGeneration
	for _, s := range recorded {
		if answering[s.Server] > 0 {
			answering[s.Server]--
			continue
		}
		out = append(out, s)
	}
	return out
}

// serverGenerations maps the account JWT each server applies to a generation, by server ID. A server is on the
// generation in force when policyapply.HoldsCommitted(its JWT, the committed JWT) is true: it holds the committed
// JWT, or the committed JWT with revocations added since (the apply gate's probe revocations re-sign the account JWT
// after the commit). That is every claim equal but the claims ID, the issued-at time and the revocations, with every
// committed revocation of mash's (own) kept at no earlier time; extra revocations are allowed, any other changed claim
// (a limit, a signing key, its scope or permissions) is not the generation (ADR 0234, amending ADR 0117). The pending generation
// is matched exactly: the server's JWT is the pushed one, whole. A server whose JWT is neither, or that holds none or
// one that does not decode, is absent: its generation is not proved.
func serverGenerations(recs *policyServerRecords, inForceGen uint64, inForceJWT string, pending *uint64, pendingJWT string, own policyapply.OwnKeys) map[string]*uint64 {
	out := map[string]*uint64{}
	for _, sv := range recs.Servers {
		if sv.JWT == "" {
			continue
		}
		var g uint64
		switch {
		case pending != nil && pendingJWT != "" && sv.JWT == pendingJWT:
			g = *pending
		default:
			if ok, _ := policyapply.HoldsCommitted(sv.JWT, inForceJWT, own); !ok {
				continue
			}
			g = inForceGen
		}
		out[sv.ID] = &g
	}
	return out
}

// groupRuleOne is one verb of one group rule with bare group names ("*" for every group).
type groupRuleOne struct {
	From, To string
	Verb     listset.Verb
	Effect   listset.RuleEffect
}

// collapseStarRules writes a file rule from "*" back as one rule. Lower expands it onto every group that has an
// endpoint and the list set keeps no marker of it, so a rule is taken as from "*" when a rule with the same To, verb
// and effect exists for every one of groups (two at least: with one group the two readings are the same rule). The
// expanded copies are dropped and one From "*" rule stands where the first was. A rule written out by hand for every
// group reads the same. Order is kept.
func collapseStarRules(rules []groupRuleOne, groups []string) []groupRuleOne {
	if len(groups) < 2 {
		return rules
	}
	type key struct {
		to     string
		verb   listset.Verb
		effect listset.RuleEffect
	}
	norm := func(e listset.RuleEffect) listset.RuleEffect {
		if e == "" {
			return listset.Allow
		}
		return e
	}
	from := map[key]map[string]bool{}
	for _, r := range rules {
		k := key{r.To, r.Verb, norm(r.Effect)}
		if from[k] == nil {
			from[k] = map[string]bool{}
		}
		from[k][r.From] = true
	}
	star := func(k key) bool {
		for _, g := range groups {
			if !from[k][g] {
				return false
			}
		}
		return true
	}
	var out []groupRuleOne
	done := map[key]bool{}
	for _, r := range rules {
		k := key{r.To, r.Verb, norm(r.Effect)}
		switch {
		case r.From == "*" || !star(k):
			out = append(out, r)
		case !done[k]:
			done[k] = true
			out = append(out, groupRuleOne{From: "*", To: r.To, Verb: r.Verb, Effect: r.Effect})
		}
	}
	return out
}

// groupsOfSenders is the groups of the sender addresses (owner.group.name), sorted and without repeats.
func groupsOfSenders(senders []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range senders {
		if parts := strings.Split(s, "."); len(parts) == 3 && !seen[parts[1]] {
			seen[parts[1]] = true
			out = append(out, parts[1])
		}
	}
	sort.Strings(out)
	return out
}

// fileOfView is the group file the list set in force says, enough for the coverage check: its rules with bare group
// names, and its exceptions.
func fileOfView(view *listset.View) listset.GroupFile {
	g := listset.GroupFile{Owner: view.Owner}
	bare := func(s string) string { return strings.TrimPrefix(s, view.Owner+".") }
	for _, r := range view.Rules {
		g.Rules = append(g.Rules, listset.FileRule{Verbs: []listset.Verb{r.Verb}, From: bare(r.From), To: bare(r.To), Effect: r.Effect})
	}
	for _, s := range view.Senders {
		for _, t := range s.Allow {
			g.Exceptions = append(g.Exceptions, listset.FileException{From: s.Sender, To: t, Effect: listset.ExceptionAllow})
		}
		for _, t := range s.Deny {
			g.Exceptions = append(g.Exceptions, listset.FileException{From: s.Sender, To: t, Effect: listset.ExceptionDeny})
		}
	}
	return g
}

// policyShowEntries is the rules (bare group names) and the exceptions of the view, one entry per pair and effect with its
// verbs. An allow of status or heartbeat is the default and is not an entry.
func policyShowEntries(view *listset.View) (rules, exceptions []policyShowEntry) {
	rules, exceptions = []policyShowEntry{}, []policyShowEntry{}
	type key struct{ from, to, effect string }
	verbs := map[key][]string{}
	var order []key
	var one []groupRuleOne
	for _, r := range view.Rules {
		if r.Effect != listset.Deny && r.Verb != listset.Mail && r.Verb != listset.Prompt {
			continue // an allow of status or heartbeat is the default
		}
		one = append(one, groupRuleOne{strings.TrimPrefix(r.From, view.Owner+"."), strings.TrimPrefix(r.To, view.Owner+"."), r.Verb, r.Effect})
	}
	var addrs []string
	for _, s := range view.Senders {
		addrs = append(addrs, s.Sender)
	}
	for _, r := range collapseStarRules(one, groupsOfSenders(addrs)) {
		eff := "allowed"
		if r.Effect == listset.Deny {
			eff = "denied"
		}
		k := key{r.From, r.To, eff}
		if _, ok := verbs[k]; !ok {
			order = append(order, k)
		}
		verbs[k] = append(verbs[k], string(r.Verb))
	}
	sort.SliceStable(order, func(i, j int) bool {
		a, b := order[i], order[j]
		if a.from != b.from {
			return a.from < b.from
		}
		if a.to != b.to {
			return a.to < b.to
		}
		return a.effect < b.effect
	})
	for _, k := range order {
		rules = append(rules, policyShowEntry{Kind: "rule", From: k.from, To: k.to, Reach: k.effect, Verbs: verbs[k]})
	}
	for _, s := range view.Senders {
		for _, t := range s.Allow {
			exceptions = append(exceptions, policyShowEntry{Kind: "exception", From: s.Sender, To: t, Reach: "allowed", Verbs: []string{"mail", "prompt"}})
		}
		for _, t := range s.Deny {
			exceptions = append(exceptions, policyShowEntry{Kind: "exception", From: s.Sender, To: t, Reach: "denied", Verbs: []string{"mail", "prompt"}})
		}
	}
	return rules, exceptions
}

// headline is the first line, built from the same numbers as the server table.
func (v policyShowJSON) headline() string {
	n := count(v.ServersTotal, "server")
	switch {
	case !v.ServersAsked && v.PendingGeneration != nil:
		return fmt.Sprintf("policy for owner %s: generation %d recorded pending; the servers were not asked", v.Owner, *v.PendingGeneration)
	case !v.ServersAsked && v.Generation != 0:
		return fmt.Sprintf("policy for owner %s: generation %d recorded in force; the servers were not asked", v.Owner, v.Generation)
	case v.PendingGeneration != nil:
		was := "was none"
		if v.Generation != 0 {
			was = fmt.Sprintf("was generation %d", v.Generation)
		}
		return fmt.Sprintf("policy for owner %s: generation %d pending on %d of %s (%s)", v.Owner, *v.PendingGeneration, v.ServersOnTarget, n, was)
	case v.Generation == 0:
		return fmt.Sprintf("no policy in force for owner %s", v.Owner)
	case v.ServersTotal == 0:
		return fmt.Sprintf("policy for owner %s: generation %d; no server answered", v.Owner, v.Generation)
	case !v.ServersComplete:
		return fmt.Sprintf("policy for owner %s: generation %d, on %d of %s answering; the server list is unverified", v.Owner, v.Generation, v.ServersOnTarget, n)
	case v.InForce:
		return fmt.Sprintf("policy for owner %s: generation %d, in force on %d of %s", v.Owner, v.Generation, v.ServersTotal, n)
	}
	return fmt.Sprintf("policy for owner %s: generation %d, on %d of %s; not in force on every server", v.Owner, v.Generation, v.ServersOnTarget, n)
}

// renderPolicyShow is the plain text of the view; every line is under 80 columns.
func renderPolicyShow(v policyShowJSON, detail bool) string {
	var b strings.Builder
	line := func(s string) { b.WriteString(wrapLine(s) + "\n") }
	b.WriteString(v.headline() + "\n") // a headline is one line (REQ-012)
	if v.Generation == 0 && v.PendingGeneration == nil && len(v.Servers) == 0 {
		return b.String()
	}
	dup := map[string]int{}
	for _, s := range v.Servers {
		dup[s.Server]++
	}
	for _, s := range v.Servers {
		line("  " + serverText(s, v, dup[s.Server] > 1))
	}
	if hex, ok := strings.CutPrefix(v.PendingFileSHA256, "sha256:"); ok && hex != "" {
		if !detail && len(hex) > 8 {
			hex = hex[:8] + "..."
		}
		line("  made from a file with sha256 " + hex)
	}
	if v.Size == nil {
		return b.String()
	}
	if v.PendingGeneration != nil {
		line(fmt.Sprintf("rules of generation %d (in force; generation %d is pending):", v.Generation, *v.PendingGeneration))
	}
	line("defaults: mail and prompt denied unless allowed")
	line("          status and heartbeat allowed unless a rule denies them")
	entries := append(append([]policyShowEntry{}, v.Rules...), v.Exceptions...)
	w := 0
	for _, e := range entries {
		w = max(w, len(e.From)+len(" -> ")+len(e.To))
	}
	for _, e := range entries {
		pair := e.From + " -> " + e.To
		verb := "allows"
		if e.Reach == "denied" {
			verb = "denies"
		}
		text := verb + " " + strings.Join(e.Verbs, ", ")
		if full := fmt.Sprintf("  %-10s %-*s   %s", e.Kind, w, pair, text); len(full) <= showWidth {
			b.WriteString(full + "\n")
			continue
		}
		line(fmt.Sprintf("  %-10s %s", e.Kind, pair))
		line("             " + text)
	}
	kib, limit, room := thousands((v.Size.Bytes+1023)/1024), thousands(v.Size.LimitBytes/1024), thousands(v.Size.Room)
	if v.Size.Estimate {
		line(fmt.Sprintf("size: about %s KiB of %s KiB, estimated from this owner's endpoints", kib, limit))
		line(fmt.Sprintf("      room for about %s more endpoints", room))
	} else {
		line(fmt.Sprintf("size: %s KiB of %s KiB; room for about %s more endpoints", kib, limit, room))
	}
	if detail {
		if v.Latest != nil {
			line(fmt.Sprintf("latest attempt: generation %d, %s", v.Latest.Generation, v.Latest.State))
		}
		groups := make([]string, 0, len(v.Endpoints))
		for gname := range v.Endpoints {
			groups = append(groups, gname)
		}
		sort.Strings(groups)
		line(fmt.Sprintf("endpoints: %d in %s", v.Size.Endpoints, count(len(groups), "group")))
		for _, gname := range groups {
			names := append([]string{}, v.Endpoints[gname]...)
			sort.Strings(names)
			line("  " + gname + ": " + strings.Join(names, ", "))
		}
	}
	return b.String()
}

// serverText is one row of the table: the generation the server holds, or the last seen of one that did not answer.
func serverText(s policyShowServer, v policyShowJSON, shared bool) string {
	gen := func(g *uint64) string {
		if g == nil {
			return "unknown"
		}
		return strconv.FormatUint(*g, 10)
	}
	name := maskURL(s.Server)
	if shared && s.ID != "" {
		name += " (" + s.ID + ")" // two servers of one name: the ID tells them apart
	}
	switch {
	case s.Reachable == nil && v.PendingGeneration != nil && s.Gen != nil:
		return fmt.Sprintf("%s  generation %d  as recorded", name, *s.Gen)
	case s.Reachable != nil && !*s.Reachable && s.LastSeen == nil:
		return name + "  unreachable (no generation seen)"
	case s.Reachable != nil && !*s.Reachable:
		return fmt.Sprintf("%s  unreachable (last seen at generation %s)", name, gen(s.LastSeen))
	case s.Gen == nil:
		return name + "  generation unknown"
	case v.PendingGeneration != nil && *s.Gen == *v.PendingGeneration:
		return fmt.Sprintf("%s  generation %d  enforces the new rules", name, *s.Gen)
	case v.PendingGeneration != nil:
		return fmt.Sprintf("%s  generation %d  still enforces the older rules", name, *s.Gen)
	}
	return fmt.Sprintf("%s  generation %d", name, *s.Gen)
}

// wider reports whether s takes more than n terminal cells; it reads no further than it must.
func wider(s string, n int) bool {
	cells := 0
	for _, r := range s {
		if cells += cellwidth.Rune(r); cells > n {
			return true
		}
	}
	return false
}

// wrapLine breaks a line longer than showWidth at a space, the rest indented under it. It never breaks inside the
// leading indent. A word that does not fit is left whole, and the line breaks at the first space after it.
func wrapLine(s string) string {
	var out []string
	for wider(s, showWidth) {
		limit, cells := len(s), 0 // limit: the bytes of s that fit in showWidth terminal cells
		for n, r := range s {
			if cells += cellwidth.Rune(r); cells > showWidth {
				limit = n
				break
			}
		}
		indent := len(s) - len(strings.TrimLeft(s, " "))
		i := -1
		if indent < limit {
			if j := strings.LastIndex(s[indent:limit], " "); j >= 0 {
				i = indent + j
			}
		}
		if i < 0 {
			from := max(indent, limit)
			if j := strings.Index(s[from:], " "); j >= 0 {
				i = from + j
			}
		}
		if i < 0 {
			break
		}
		rest := strings.TrimLeft(s[i:], " ")
		if rest == "" {
			break
		}
		out = append(out, s[:i])
		s = "    " + rest
	}
	return strings.Join(append(out, s), "\n")
}

// thousands writes n with commas: 1,024.
func thousands(n int) string {
	s := strconv.Itoa(n)
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return s
}
