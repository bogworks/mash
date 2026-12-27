package apply

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"time"

	"github.com/nats-io/nats.go"

	"github.com/bogworks/mash/internal/config"
	"github.com/bogworks/mash/internal/policy"
)

// ErrServerSetRefused is wrapped by Servers when more than maxServers distinct servers answered or a server or
// cluster name is over maxNameBytes. The set it returns is partial; a caller must refuse and not act on it.
var ErrServerSetRefused = errors.New("server set refused")

// Caps on what a system-account peer can make mashctl hold or wait for. A server is not trusted to be small.
const (
	// maxServers is the most distinct server names Servers records.
	maxServers = 1024
	// maxReplies is the most replies LookupAll or Push collects.
	maxReplies = 4096
	// maxNameBytes is the longest server or cluster name taken as an identity. A longer one is refused, never cut:
	// a cut name would make two distinct servers one.
	maxNameBytes = 4096
)

var errTooManyReplies = fmt.Errorf("more than %d replies: refusing", maxReplies)

// checkClaimsReply refuses a claims reply larger than the account JWT limit; it is never truncated.
func checkClaimsReply(b []byte) error {
	if len(b) > policy.AccountJWTLimit {
		return fmt.Errorf("reply of %d bytes over the limit of %d bytes", len(b), policy.AccountJWTLimit)
	}
	return nil
}

// The subjects of a full resolver's system-account API, and the waits of the transport.
const (
	lookupSubject = "$SYS.REQ.ACCOUNT.%s.CLAIMS.LOOKUP"
	infoSubject   = "$SYS.REQ.ACCOUNT.%s.INFO"
	updateSubject = "$SYS.REQ.CLAIMS.UPDATE"
	pingSubject   = "$SYS.REQ.SERVER.PING"

	// pingFirst bounds the first server's answer to the ping; pingSettle ends the collection when no new server
	// answered for that long. ackWait bounds how long a known server has to acknowledge the push.
	pingFirst  = time.Second
	pingSettle = 300 * time.Millisecond
	// pingTotal is the longest the ping waits for the rest of a cluster that has not all replied yet.
	pingTotal = 3 * time.Second
	// pingFlush is the longest the ping's flush takes, as nats.Conn.Flush.
	pingFlush = 10 * time.Second
	ackWait   = 5 * time.Second // as lookupTimeout and pushTimeout: a loaded resolver can take longer than 2 s (#1522)

	lookupTimeout = 5 * time.Second
	// pushTimeout bounds the first answer; after it, further servers have settleTimeout each to add theirs.
	pushTimeout   = 5 * time.Second
	settleTimeout = 300 * time.Millisecond
)

// NATS is a Resolver over a connection authenticated as a system account user.
type NATS struct {
	Conn *nats.Conn
	// Inventory is the operator's server count (--servers; 0 none): the ping stops waiting once that many replied.
	Inventory int
	// AckWait overrides how long a known server has to acknowledge a push; 0 means ackWait. Tests on a loaded runner
	// raise it; production leaves it zero.
	AckWait time.Duration
	// ReadWait ends the two full-window collections (AppliedAll, and LookupAll with LookupFullWindow) once at least one
	// reply has arrived and ReadWait has passed since the request; with no reply yet they wait to the end of the window.
	// 0 means the whole window. Tests with one local server set it; production leaves it zero.
	ReadWait time.Duration
	// Late is how much longer Push collects once every server of a known set has answered, so that the answer of a
	// server outside the set is seen too. 0 ends the collection there.
	Late time.Duration
}

// readEnd is when a full-window collection that started at start and ends at end stops waiting, given whether a reply
// has arrived (see NATS.ReadWait).
func (n NATS) readEnd(start, end time.Time, replied bool) time.Time {
	if n.ReadWait > 0 && replied {
		if early := start.Add(n.ReadWait); early.Before(end) {
			return early
		}
	}
	return end
}

// Lookup asks the resolver for the account's JWT; an empty answer is "none".
func (n NATS) Lookup(ctx context.Context, account string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, lookupTimeout)
	defer cancel()
	msg, err := n.Conn.RequestWithContext(ctx, fmt.Sprintf(lookupSubject, account), nil)
	if err != nil {
		return "", hintNoAnswer(err)
	}
	if err := checkClaimsReply(msg.Data); err != nil {
		return "", err
	}
	return string(msg.Data), nil
}

// LookupFullWindow, as the expect of LookupAll, collects every reply that arrives within lookupFullWindow (the longer
// of appliedWindow and lookupTimeout) of the request and never stops earlier, whatever number have arrived (as
// AppliedAll does). The stored-record proof uses it: it counts the replies against the servers judged, so it must not
// stop at a count and let a fast reply stand in for a slow server.
const LookupFullWindow = -1

// lookupFullWindow is the collection window of LookupFullWindow: a loaded resolver can take longer than appliedWindow
// to answer a lookup (#1522), so it is no shorter than lookupTimeout.
const lookupFullWindow = max(appliedWindow, lookupTimeout)

// RevokeWorstCase is the longest RevokeUsers can take, from the key-store lock to the end of the read-back, when every
// reply arrives at the end of its window. A caller's deadline (it starts before RevokeUsers) must be no shorter. The
// terms, in the order the code runs them:
//
//   - defaultLockWait: p.Keys.Lock in RevokeUsers.
//   - pingTotal: NATS.Servers, the system account ping (the longest it waits for the rest of a cluster).
//   - 2 attempts x 2 lookupBase (the read, then the read before the push), each AppliedAll and LookupAll with
//     LookupFullWindow at the same time, so lookupFullWindow (never shorter than appliedWindow).
//   - ackWait: NATS.Push through pushAndCheck, with a known server set.
//   - defaultVerifyTries x Prove in readBack (verifyRevoked), each AppliedAll then LookupAll with LookupFullWindow,
//     and defaultVerifyWait between the tries (one fewer than the tries).
const RevokeWorstCase = defaultLockWait + pingTotal +
	2*2*lookupFullWindow +
	ackWait +
	time.Duration(defaultVerifyTries)*(appliedWindow+lookupFullWindow) + time.Duration(defaultVerifyTries-1)*defaultVerifyWait

// LookupAll asks every server's resolver for the account's JWT and collects the replies on a fresh inbox. It waits up
// to lookupTimeout for the first; then, with expect > 0, until expect replies arrived or ackWait has passed since the
// first; with expect == 0 until settleTimeout passes without a new reply; with LookupFullWindow until lookupFullWindow
// (the longer of appliedWindow and lookupTimeout) has passed since the request (no reply in that window is the
// no-answer error).
func (n NATS) LookupAll(ctx context.Context, account string, expect int) ([]string, error) {
	inbox := n.Conn.NewRespInbox()
	sub, err := n.Conn.SubscribeSync(inbox)
	if err != nil {
		return nil, err
	}
	defer sub.Unsubscribe()
	if err := n.Conn.PublishMsg(&nats.Msg{Subject: fmt.Sprintf(lookupSubject, account), Reply: inbox}); err != nil {
		return nil, err
	}
	if err := n.flush(ctx); err != nil {
		return nil, err
	}
	var out []string
	if expect < 0 {
		start := time.Now()
		end := start.Add(lookupFullWindow)
		for ctx.Err() == nil {
			left := time.Until(n.readEnd(start, end, len(out) > 0))
			if left <= 0 {
				break
			}
			msg, err := sub.NextMsg(left)
			if err != nil {
				if errors.Is(err, nats.ErrTimeout) && len(out) > 0 {
					break
				}
				if errors.Is(err, nats.ErrTimeout) {
					return nil, hintNoAnswer(err)
				}
				return out, err
			}
			if err := checkClaimsReply(msg.Data); err != nil {
				return out, err
			}
			out = append(out, string(msg.Data))
			if len(out) >= maxReplies {
				return out, errTooManyReplies
			}
		}
		return out, ctx.Err()
	}
	wait := lookupTimeout
	var deadline time.Time
	for ctx.Err() == nil && (expect <= 0 || len(out) < expect) {
		msg, err := sub.NextMsg(wait)
		if err != nil {
			if errors.Is(err, nats.ErrTimeout) && len(out) > 0 {
				break
			}
			if errors.Is(err, nats.ErrTimeout) {
				return nil, hintNoAnswer(err)
			}
			return out, err
		}
		if err := checkClaimsReply(msg.Data); err != nil {
			return out, err
		}
		out = append(out, string(msg.Data))
		if len(out) >= maxReplies {
			return out, errTooManyReplies
		}
		if expect > 0 {
			if deadline.IsZero() {
				deadline = time.Now().Add(ackWait)
			}
			wait = max(time.Until(deadline), time.Millisecond)
		} else {
			wait = settleTimeout
		}
	}
	return out, ctx.Err()
}

// maxInfoReply bounds a raw INFO reply. It carries the account record plus its decoded claims and server fields, so it
// is larger than the record; the record itself is held to policy.AccountJWTLimit separately.
const maxInfoReply = 4 * policy.AccountJWTLimit

// appliedWindow is how long AppliedAll collects replies, counted from the request: a cluster member that is slow to
// answer is still judged, and the wait does not depend on how many servers are listed.
const appliedWindow = 2 * time.Second

// AppliedAll asks every server for the account record it applies ($SYS.REQ.ACCOUNT.<account>.INFO, answered by every
// server from its running state) and collects the replies on a fresh inbox, keyed by server ID. It collects until
// appliedWindow has passed since the request, never earlier: a quiet period after the first replies does not end
// it, so a slow server outside the list is still judged. No reply within the window is the no-answer error. A server that has not loaded the account (no
// user of it has connected since the server started) answers with an error, "Account <account> does not exist": that
// is Applied.NotLoaded, not a failure. Any other error is Applied.Err. A repeat from a server already seen, a reply
// that is not readable and one that names no server ID are ignored. A reply over maxInfoReply, a record over the
// account JWT limit, a server ID or name over maxNameBytes or more than maxReplies replies is refused with an error
// and nothing is returned: no reply is ever cut.
func (n NATS) AppliedAll(ctx context.Context, account string) (map[string]Applied, error) {
	inbox := n.Conn.NewRespInbox()
	sub, err := n.Conn.SubscribeSync(inbox)
	if err != nil {
		return nil, err
	}
	defer sub.Unsubscribe()
	if err := n.Conn.PublishMsg(&nats.Msg{Subject: fmt.Sprintf(infoSubject, account), Reply: inbox}); err != nil {
		return nil, err
	}
	if err := n.flush(ctx); err != nil {
		return nil, err
	}
	start := time.Now()
	deadline := start.Add(appliedWindow)
	out := map[string]Applied{}
	replies := 0
	for ctx.Err() == nil {
		wait := time.Until(n.readEnd(start, deadline, len(out) > 0))
		if wait <= 0 {
			break
		}
		msg, err := sub.NextMsg(wait)
		if err != nil {
			if errors.Is(err, nats.ErrTimeout) && len(out) > 0 {
				break
			}
			if errors.Is(err, nats.ErrTimeout) {
				return nil, hintNoAnswer(err)
			}
			return nil, err
		}
		if replies++; replies > maxReplies {
			return nil, errTooManyReplies
		}
		if err := foldInfo(out, account, msg.Data); err != nil {
			return nil, err
		}
	}
	if len(out) == 0 && ctx.Err() == nil {
		return nil, hintNoAnswer(nats.ErrTimeout)
	}
	return out, ctx.Err()
}

// foldInfo adds one INFO reply to out (see AppliedAll for what is ignored and what is refused).
func foldInfo(out map[string]Applied, account string, data []byte) error {
	if len(data) > maxInfoReply {
		return fmt.Errorf("reply of %d bytes over the limit of %d bytes: refusing", len(data), maxInfoReply)
	}
	var r struct {
		Server struct {
			Name string `json:"name"`
			ID   string `json:"id"`
		} `json:"server"`
		Data *struct {
			JWT string `json:"jwt"`
		} `json:"data"`
		Error *struct {
			Code        int    `json:"code"`
			Description string `json:"description"`
		} `json:"error"`
	}
	if json.Unmarshal(data, &r) != nil {
		return nil
	}
	id, name := r.Server.ID, r.Server.Name
	if len(id) > maxNameBytes || len(name) > maxNameBytes {
		return fmt.Errorf("a server ID or name over %d bytes: refusing", maxNameBytes)
	}
	if id == "" {
		return nil
	}
	if _, seen := out[id]; seen {
		return nil
	}
	if len(out) >= maxServers {
		return fmt.Errorf("more than %d servers answered: refusing", maxServers)
	}
	switch {
	case r.Error != nil && r.Error.Description == fmt.Sprintf("Account %s does not exist", account):
		out[id] = Applied{Name: name, NotLoaded: true}
	case r.Error != nil:
		out[id] = Applied{Name: name, Err: fmt.Sprintf("code %d %s", r.Error.Code, config.Clean(r.Error.Description))}
	case r.Data == nil || r.Data.JWT == "":
		out[id] = Applied{Name: name, Err: "no record in the answer"}
	case len(r.Data.JWT) > policy.AccountJWTLimit:
		return fmt.Errorf("account record of %d bytes over the limit of %d bytes: refusing", len(r.Data.JWT), policy.AccountJWTLimit)
	default:
		out[id] = Applied{Name: name, JWT: r.Data.JWT}
	}
	return nil
}

// Servers pings the system account and collects the replies: it waits up to pingFirst for the first one and then
// until pingSettle passes without a new one. If the set is still not complete (see ServerSet.Complete) it keeps
// listening until pingTotal has passed since the ping, so a slow server is not left out of the expected set.
// The flush and the reads end when ctx does: a set that is complete by then is returned, and any other comes with
// ctx's error.
func (n NATS) Servers(ctx context.Context) (ServerSet, error) {
	var set ServerSet
	inbox := n.Conn.NewRespInbox()
	sub, err := n.Conn.SubscribeSync(inbox)
	if err != nil {
		return set, err
	}
	defer sub.Unsubscribe()
	if err := n.Conn.PublishMsg(&nats.Msg{Subject: pingSubject, Reply: inbox}); err != nil {
		return set, err
	}
	fctx, fcancel := context.WithTimeout(ctx, pingFlush) // FlushWithContext needs a deadline, and ctx may have none
	defer fcancel()
	if err := n.Conn.FlushWithContext(fctx); err != nil {
		return set, err
	}
	start := time.Now()
	seen := map[string]bool{}
	wait := pingFirst
	for {
		if err := ctx.Err(); err != nil {
			if set.Complete(n.Inventory) {
				break
			}
			sort.Strings(set.Names)
			return set, err
		}
		rctx, rcancel := context.WithTimeout(ctx, wait)
		msg, err := sub.NextMsgWithContext(rctx)
		rcancel()
		if err != nil {
			if ctx.Err() != nil {
				continue // cut short, not quiet: decided above
			}
			// quiet for the settle window: done when complete, or when the total wait is used up.
			left := pingTotal - time.Since(start)
			if set.Complete(n.Inventory) || set.Gateways || set.ClusterConflict || left <= 0 || len(set.Names) == 0 {
				break
			}
			wait = min(pingSettle, left)
			continue
		}
		wait = pingSettle
		if addPingReply(&set, seen, msg.Data) {
			sort.Strings(set.Names)
			return set, fmt.Errorf("%w: more than %d servers answered, or a server or cluster name is over %d bytes", ErrServerSetRefused, maxServers, maxNameBytes)
		}
	}
	sort.Strings(set.Names)
	return set, nil
}

// Push sends the claims update and collects the answers. With a known server set it waits until every one of them
// has answered, and Late longer, or until ackWait has passed; with none it takes the first answer within pushTimeout
// and then every one that follows within settleTimeout of the last. The flush and the waits end when ctx does, with
// ctx's error; the update may have reached the servers by then.
func (n NATS) Push(ctx context.Context, token string, expect []string) ([]ServerAck, error) {
	inbox := n.Conn.NewRespInbox()
	sub, err := n.Conn.SubscribeSync(inbox)
	if err != nil {
		return nil, err
	}
	defer sub.Unsubscribe()
	if err := ctx.Err(); err != nil { // the last look: a lock lost since the caller's check sends nothing
		return nil, err
	}
	if err := n.Conn.PublishMsg(&nats.Msg{Subject: updateSubject, Reply: inbox, Data: []byte(token)}); err != nil {
		return nil, err
	}
	if err := n.flush(ctx); err != nil {
		return nil, err
	}
	var acks []ServerAck
	if len(expect) > 0 {
		pending := map[string]bool{}
		for _, e := range expect {
			pending[e] = true
		}
		wait := ackWait
		if n.AckWait > 0 {
			wait = n.AckWait
		}
		deadline := time.Now().Add(wait)
		for (len(pending) > 0 || n.Late > 0) && ctx.Err() == nil {
			left := time.Until(deadline)
			if left <= 0 {
				break
			}
			msg, err := nextMsg(ctx, sub, left)
			if errors.Is(err, nats.ErrTimeout) {
				break
			}
			if err != nil {
				return acks, err // not the end of the wait: more servers may have answered
			}
			a := parseAck(msg.Data)
			acks = append(acks, a)
			if len(pending) > 0 {
				if delete(pending, a.Server); len(pending) == 0 {
					deadline = time.Now().Add(n.Late)
				}
			}
			if len(acks) >= maxReplies {
				return acks, errTooManyReplies
			}
		}
		return acks, ctx.Err()
	}
	wait := pushTimeout
	for {
		msg, err := nextMsg(ctx, sub, wait)
		if err != nil {
			if errors.Is(err, nats.ErrTimeout) && len(acks) > 0 {
				return acks, nil
			}
			if errors.Is(err, nats.ErrTimeout) {
				return nil, errors.New("no server answered the claims update in time")
			}
			return acks, err
		}
		acks = append(acks, parseAck(msg.Data))
		if len(acks) >= maxReplies {
			return acks, errTooManyReplies
		}
		wait = settleTimeout
		if ctx.Err() != nil {
			return acks, ctx.Err()
		}
	}
}

// nextMsg is sub.NextMsg(wait) that also ends when ctx does, with ctx's error.
func nextMsg(ctx context.Context, sub *nats.Subscription, wait time.Duration) (*nats.Msg, error) {
	rctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	msg, err := sub.NextMsgWithContext(rctx)
	return msg, plainTimeout(ctx, err)
}

// flush is Conn.Flush that also ends when ctx does. FlushWithContext needs a deadline, and ctx may have none.
func (n NATS) flush(ctx context.Context) error {
	fctx, cancel := context.WithTimeout(ctx, pingFlush)
	defer cancel()
	return plainTimeout(ctx, n.Conn.FlushWithContext(fctx))
}

// plainTimeout is err, or nats.ErrTimeout when a wait within ctx ran out and ctx itself did not end.
func plainTimeout(ctx context.Context, err error) error {
	if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
		return nats.ErrTimeout
	}
	return err
}

func parseAck(b []byte) ServerAck {
	var r struct {
		Server struct {
			Name string `json:"name"`
			ID   string `json:"id"`
		} `json:"server"`
		Data *struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"data"`
		Error *struct {
			Code        int    `json:"code"`
			Description string `json:"description"`
		} `json:"error"`
	}
	if err := json.Unmarshal(b, &r); err != nil {
		return ServerAck{Message: "unreadable answer"}
	}
	name := r.Server.Name
	if name == "" {
		name = r.Server.ID
	}
	if len(name) > maxNameBytes {
		name = "" // never cut: an over-long name matches no known server, so the push stays unconfirmed
	}
	id := r.Server.ID
	if len(id) > maxNameBytes {
		id = ""
	}
	switch {
	case r.Error != nil:
		return ServerAck{Server: name, ID: id, Code: r.Error.Code, Message: config.Clean(r.Error.Description)}
	case r.Data != nil:
		return ServerAck{Server: name, ID: id, Code: r.Data.Code, Message: config.Clean(r.Data.Message)}
	}
	return ServerAck{Server: name, ID: id, Message: "empty answer"}
}

func hintNoAnswer(err error) error {
	if errors.Is(err, nats.ErrNoResponders) || errors.Is(err, nats.ErrTimeout) || errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("%w: the system account answered nothing; are these the system account's credentials, and does the server run an operator-mode full resolver?", err)
	}
	return err
}

// addPingReply folds one $SYS.REQ.SERVER.PING reply into the set. seen holds the server names already counted;
// an unparsable reply, one naming no server, or a repeat is ignored. The cluster name is the first non-empty one
// seen; a reply naming a different cluster marks the set ClusterConflict, which keeps it from being complete.
//
// Names are kept raw: they are the identity that acknowledgements are matched on, and config.Clean (which cuts and
// escapes) is applied only where one is printed. A server or cluster name over maxNameBytes, or a name beyond
// maxServers distinct ones, is not recorded and the result is true: the caller must stop and refuse.
func addPingReply(set *ServerSet, seen map[string]bool, data []byte) (overflow bool) {
	var r struct {
		Server struct {
			Name    string `json:"name"`
			ID      string `json:"id"`
			Cluster string `json:"cluster"`
		} `json:"server"`
		Stats struct {
			Routes []struct {
				Name string `json:"name"`
			} `json:"routes"`
			Gateways []json.RawMessage `json:"gateways"`
		} `json:"statsz"`
	}
	if json.Unmarshal(data, &r) != nil {
		return false
	}
	name := r.Server.Name
	if name == "" {
		name = r.Server.ID
	}
	if len(name) > maxNameBytes || len(r.Server.Cluster) > maxNameBytes {
		return true
	}
	if name == "" {
		return false
	}
	newName := !seen[name]
	newID := r.Server.ID != "" && !slices.ContainsFunc(set.Servers, func(s ServerRef) bool { return s.ID == r.Server.ID })
	if !newName && !newID {
		return false
	}
	if (newName && len(seen) >= maxServers) || (newID && len(set.Servers) >= maxServers) {
		return true
	}
	if newID {
		set.Servers = append(set.Servers, ServerRef{ID: r.Server.ID, Name: r.Server.Name})
	}
	if !newName {
		return false
	}
	seen[name] = true
	set.Names = append(set.Names, name)
	switch {
	case r.Server.Cluster == "":
	case set.Cluster == "":
		set.Cluster = r.Server.Cluster
	case set.Cluster != r.Server.Cluster:
		set.ClusterConflict = true
	}
	// One route connection per peer, but a pool holds several: count distinct peer names when they are
	// reported (an unnamed route counts for itself, which can only over-count and so can only say UNCONFIRMED).
	peers := map[string]bool{}
	unnamed := 0
	for _, rt := range r.Stats.Routes {
		if rt.Name == "" {
			unnamed++
		} else {
			peers[rt.Name] = true
		}
	}
	set.Expected = max(set.Expected, 1+len(peers)+unnamed)
	if len(r.Stats.Gateways) > 0 {
		set.Gateways = true
	}
	return false
}
