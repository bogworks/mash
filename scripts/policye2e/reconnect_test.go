//go:build e2e

package policye2e

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bogworks/mash/internal/listset"
)

// connIDs records the connection ids of each address now.
func connIDs(ctx context.Context, t *testing.T, d *deployment, addrs ...string) map[string][]uint64 {
	t.Helper()
	conns := d.connz(ctx, t)
	m := map[string][]uint64{}
	for _, a := range addrs {
		m[a] = cidsOf(conns, a)
	}
	return m
}

func sameIDs(a, b []uint64) bool {
	a, b = slices.Clone(a), slices.Clone(b)
	slices.Sort(a)
	slices.Sort(b)
	return slices.Equal(a, b)
}

// settle waits until every changed endpoint shows connection ids none of which it had before, then waits 5 s more for
// an endpoint the change did not touch to reconnect wrongly, then requires each of those to hold exactly its old ids.
// It returns the ids now.
func settle(ctx context.Context, t *testing.T, d *deployment, before map[string][]uint64, changed ...string) map[string][]uint64 {
	t.Helper()
	for _, a := range changed {
		waitNewConnection(ctx, t, d, a, before[a])
	}
	select {
	case <-time.After(5 * time.Second):
	case <-ctx.Done():
		t.Fatalf("settle: %v", ctx.Err())
	}
	var addrs []string
	for a := range before {
		addrs = append(addrs, a)
	}
	now := connIDs(ctx, t, d, addrs...)
	for _, a := range addrs {
		if slices.Contains(changed, a) {
			if len(now[a]) == 0 || sameIDs(now[a], before[a]) {
				t.Errorf("%s: connection ids %v after the change, expected new ones (before %v)", a, now[a], before[a])
			}
			continue
		}
		if !sameIDs(now[a], before[a]) {
			t.Errorf("%s was not in the changed group but its connection ids went %v -> %v: it was closed", a, before[a], now[a])
		} else {
			step(t, "%s kept its connection ids %v", a, now[a])
		}
	}
	return now
}

// credHashes is the sha256 of each endpoint's credential file, read from the endpoint host.
func credHashes(ctx context.Context, t *testing.T, d *deployment, addrs ...string) map[string]string {
	t.Helper()
	m := map[string]string{}
	for _, a := range addrs {
		raw, err := d.ep.get(ctx, d.epCreds(a))
		if err != nil {
			t.Fatalf("read the credentials of %s: %v", a, err)
		}
		s := sha256.Sum256(raw)
		m[a] = hex.EncodeToString(s[:])
	}
	return m
}

// countFrom counts the rows in the inbox of to from from whose preview starts with text.
func (d *deployment) countFrom(ctx context.Context, t *testing.T, to, from, text string) int {
	t.Helper()
	n := 0
	for _, m := range d.inbox(ctx, t, to) {
		if m.From == from && strings.HasPrefix(m.Preview, text) {
			n++
		}
	}
	return n
}

// reconnectTimeout says whether out is the one failure AT-005 allows a send caught by the close: the timeout of a send
// to to that names the id key. Any other error, a permission refusal included, is not; nor is the timeout that reports
// a permission violation seen on the subject.
func reconnectTimeout(out, to, key string) bool {
	return strings.Contains(out, "send to "+to+" timed out; the message may or may not have been delivered. Retry with --id "+key+" ") &&
		!strings.Contains(out, "permission")
}

// duplicateReceipt is what send answers for an id the recipient's inbox already holds.
const duplicateReceipt = "Mail already sent; nothing new stored"

type sendOutcome struct {
	out   string
	isErr bool
	err   error
}

// sendAcrossClose watches for the server to close the connections old of addr, then has p, its serve, send args. The
// result is that of a send which was still outstanding, with addr not yet reconnected, hold after its request was
// written to p; otherwise the result carries an error. The limit of this: the request was written to p's stdin while addr
// was disconnected, but nothing p reports says that the send had reached its publish by then. Call it before the change
// that closes the connections.
func sendAcrossClose(ctx context.Context, t *testing.T, d *deployment, p *serveProc, addr string, old []uint64, args map[string]any) <-chan sendOutcome {
	t.Helper()
	const hold = 250 * time.Millisecond // below the endpoint's 2 s reconnect wait
	v := d.driver(ctx, t)
	servers, err := v.res.Connz(ctx, v.account, nil, 0)
	if err != nil {
		t.Fatalf("connz: %v", err)
	}
	var names []string // the servers to hear from, so that a poll does not wait for more
	name := ""         // the connection name of addr's serve: the apply's witnesses sign in under the same user name
	for _, s := range servers {
		names = append(names, s.Name)
		for _, c := range s.Conns {
			if slices.Contains(old, c.CID) {
				name = c.Name
			}
		}
	}
	if name == "" {
		t.Fatalf("%s: none of its connections %v is open before the change", addr, old)
	}
	// open is the ids of the serve's connections now.
	open := func(ctx context.Context) ([]uint64, error) {
		servers, err := v.res.Connz(ctx, v.account, names, 0)
		if err != nil {
			return nil, err
		}
		if len(servers) != len(names) {
			return nil, fmt.Errorf("connz: %d of %d servers answered", len(servers), len(names))
		}
		var ids []uint64
		for _, s := range servers {
			for _, c := range s.Conns {
				if c.UserName == addr && c.Name == name {
					ids = append(ids, c.CID)
				}
			}
		}
		return ids, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	t.Cleanup(cancel)
	run := func() sendOutcome {
		for {
			ids, err := open(ctx)
			if err != nil {
				return sendOutcome{err: err}
			}
			if !slices.ContainsFunc(ids, func(id uint64) bool { return slices.Contains(old, id) }) {
				if len(ids) != 0 {
					return sendOutcome{err: fmt.Errorf("%s had already reconnected (%v) when its close was seen", addr, ids)}
				}
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		wait, err := p.startCall("send", args)
		if err != nil {
			return sendOutcome{err: fmt.Errorf("write the send to %s's serve: %w", addr, err)}
		}
		sent := make(chan sendOutcome, 1)
		go func() {
			out, isErr, err := wait(ctx)
			sent <- sendOutcome{out, isErr, err}
		}()
		ended := func(r sendOutcome) sendOutcome {
			return sendOutcome{err: fmt.Errorf("the send ended while %s was disconnected, so it was not in flight across the close: error=%v %q %v", addr, r.isErr, r.out, r.err)}
		}
		select {
		case r := <-sent:
			return ended(r)
		case <-time.After(hold):
		}
		ids, err := open(ctx)
		if err != nil {
			return sendOutcome{err: err}
		}
		if len(ids) != 0 {
			return sendOutcome{err: fmt.Errorf("%s had already reconnected (%v) %s after the send was written", addr, ids, hold)}
		}
		select { // still unanswered now that the connection has been seen absent
		case r := <-sent:
			return ended(r)
		default:
		}
		return <-sent
	}
	res := make(chan sendOutcome, 1)
	go func() { res <- run() }()
	return res
}

// AT-005: a rule change closes exactly the FROM group's connections, an exception change only its FROM endpoint, no
// credential changes, a send with a fixed id during the close arrives once (or times out naming the id) and its retry
// delivers it once, stored mail is unchanged, and plan --detail prints the in-flight line of REQ-003 where plain plan
// does not.
func TestE2EReconnectScope(t *testing.T) {
	record(t)
	d := sharedDeployment(t)
	ctx := ctxT(t)
	all := []string{design, build, deploy}

	devMail := rule("dev", "dev", "", listset.Mail)
	opsToDev := rule("ops", "dev", "", listset.Mail)
	denyDB := listset.FileException{From: design, To: build, Effect: listset.ExceptionDeny, Note: "AT-005"}

	d.ensure(ctx, t, devToDev(), nil)
	sd := d.startServe(ctx, t, design)
	sb := d.startServe(ctx, t, build)
	sx := d.startServe(ctx, t, deploy)
	d.waitOnline(ctx, t, design, build, deploy)
	pids := []int{sd.pid(), sb.pid(), sx.pid()}

	// stored mail, before anything changes (scenario 6 checks it again)
	stored := token("stored")
	if text, isErr, err := sd.call(ctx, "send", map[string]any{"address": build, "message": stored}); err != nil || isErr {
		t.Fatalf("design could not mail build before the changes: %q %v", text, err)
	}
	if got, _ := d.delivered(ctx, t, build, design, stored); !got {
		t.Fatalf("the stored message is not in build's inbox")
	}
	storedCount := d.countFrom(ctx, t, build, design, stored)
	credBefore := credHashes(ctx, t, d, all...)
	ids := connIDs(ctx, t, d, all...)
	step(t, "connection ids at the start: %v", ids)

	t.Run("rule change in dev closes dev only", func(t *testing.T) {
		d.ensure(ctx, t, []listset.FileRule{devMail}, nil)
		ids = settle(ctx, t, d, ids, design, build)
	})
	t.Run("rule change touching only ops closes ops only", func(t *testing.T) {
		d.ensure(ctx, t, []listset.FileRule{devMail, opsToDev}, nil)
		ids = settle(ctx, t, d, ids, deploy)
	})
	t.Run("exception change closes only its FROM endpoint", func(t *testing.T) {
		d.ensure(ctx, t, []listset.FileRule{devMail, opsToDev}, []listset.FileException{denyDB})
		ids = settle(ctx, t, d, ids, design)
		step(t, "exception added: only design reconnected")
		d.ensure(ctx, t, []listset.FileRule{devMail, opsToDev}, nil)
		ids = settle(ctx, t, d, ids, design)
		step(t, "exception removed: only design reconnected")
	})
	t.Run("no credential changed", func(t *testing.T) {
		after := credHashes(ctx, t, d, all...)
		for _, a := range all {
			if after[a] != credBefore[a] {
				t.Errorf("%s: credential file sha256 changed %s -> %s", a, credBefore[a], after[a])
			}
		}
		for i, p := range []*serveProc{sd, sb, sx} {
			if !p.alive() || p.pid() != pids[i] {
				t.Errorf("endpoint process %d ended: a change must not restart it", pids[i])
			}
		}
	})

	t.Run("fixed id in flight arrives once", func(t *testing.T) {
		// dev -> dev mail is allowed in both policies; the prompt verb is toggled, which reconnects dev.
		with := []listset.FileRule{rule("dev", "dev", "", listset.Mail, listset.Prompt), opsToDev}
		without := []listset.FileRule{devMail, opsToDev}
		for round := 1; round <= 3; round++ {
			next := with
			if round%2 == 0 {
				next = without
			}
			key := token("fixed-id")
			text := token("inflight")
			args := map[string]any{"address": build, "message": text, "id": key}
			before := connIDs(ctx, t, d, all...)
			// One send, issued while design's connection is closed, so that it cannot have been stored before the close.
			sent := sendAcrossClose(ctx, t, d, sd, design, before[design], args)
			d.ensure(ctx, t, next, nil)
			r := <-sent
			if r.err != nil {
				t.Fatalf("round %d: the send across the close: %v", round, r.err)
			}
			step(t, "round %d: id %s was outstanding with design disconnected; error=%v: %s", round, key, r.isErr, r.out)
			if r.isErr && !reconnectTimeout(r.out, build, key) {
				t.Errorf("round %d: the send across the close failed with something other than the timeout naming id %s: %q", round, key, r.out)
			}
			settle(ctx, t, d, before, design, build)
			held := d.countFrom(ctx, t, build, design, text) // before the retry
			if !r.isErr && held != 1 {
				t.Errorf("round %d: the send across the close succeeded and build's inbox holds %d copies (id %s); want exactly 1", round, held, key)
			}
			out, isErr, err := sd.call(ctx, "send", args)
			if err != nil {
				t.Fatalf("round %d: design's serve: %v", round, err)
			}
			if isErr {
				t.Fatalf("round %d: the retry with id %s on the new connection failed: %q", round, key, out)
			}
			// ADR 0031: when the first send stored the message, whether it succeeded or timed out, the same id stores nothing
			// new and says so.
			if (!r.isErr || held > 0) && out != duplicateReceipt {
				t.Errorf("round %d: the retry with id %s (first send: error=%v, %d copies in build's inbox before the retry) answered %q; want the duplicate receipt %q", round, key, r.isErr, held, out, duplicateReceipt)
			}
			if n := d.countFrom(ctx, t, build, design, text); n != 1 {
				t.Errorf("round %d: build's inbox holds %d messages from design with text %q (id %s) after the retry; want exactly 1", round, n, text, key)
			} else {
				step(t, "round %d: id %s held exactly one message after the send across the close and a retry", round, key)
			}
		}
	})

	t.Run("stored mail unchanged", func(t *testing.T) {
		if n := d.countFrom(ctx, t, build, design, stored); n != storedCount || n != 1 {
			t.Errorf("the message stored before the changes: %d copies in build's inbox, want %d (and 1)", n, storedCount)
		}
	})

	t.Run("plan --detail prints the in-flight line", func(t *testing.T) {
		before := d.shown(ctx, t)
		p := filepath.Join(d.dir, "reconnect-plan.json")
		// dev -> dev loses the prompt verb relative to the policy in force after round 3 (mail+prompt).
		if err := os.WriteFile(p, groupDoc([]listset.FileRule{devMail, opsToDev}, nil), 0o600); err != nil {
			t.Fatal(err)
		}
		const line = "delivery unknown"
		plain := d.policyCtl(ctx, nil, "plan", p)
		if plain.RC != 0 {
			t.Errorf("plan: exit %d; output:\n%s", plain.RC, plain.Out)
		}
		if strings.Contains(plain.Out, line) {
			t.Errorf("plain plan prints the in-flight line %q; output:\n%s", line, plain.Out)
		}
		detail := d.policyCtl(ctx, nil, "plan", p, "--detail")
		if detail.RC != 0 {
			t.Errorf("plan --detail: exit %d; output:\n%s", detail.RC, detail.Out)
		}
		if !strings.Contains(detail.Out, line) {
			t.Errorf("plan --detail does not print %q; output:\n%s", line, detail.Out)
		}
		after := d.shown(ctx, t)
		if after.Generation != before.Generation || (after.PendingGeneration == nil) != (before.PendingGeneration == nil) {
			t.Errorf("plan changed the policy: generation %d -> %d, pending %v -> %v", before.Generation, after.Generation, before.PendingGeneration, after.PendingGeneration)
		}
	})
}
