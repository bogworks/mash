//go:build e2e

package policye2e

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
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

// AT-005: a rule change closes exactly the FROM group's connections, an exception change only its FROM endpoint, no
// credential changes, a send with a fixed id during the close arrives once, stored mail is unchanged, and plan --detail
// prints the in-flight line of REQ-003 where plain plan does not.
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
			before := connIDs(ctx, t, d, all...)
			done := make(chan struct{})
			var wg sync.WaitGroup
			var mu sync.Mutex
			var bad []string
			sends := 0
			wg.Add(1)
			go func() {
				defer wg.Done()
				for {
					out, isErr, err := sd.call(ctx, "send", map[string]any{"address": build, "message": text, "id": key})
					mu.Lock()
					sends++
					switch {
					case err != nil:
						bad = append(bad, "serve call: "+err.Error())
					case isErr && !strings.Contains(out, key):
						bad = append(bad, "error without the id "+key+": "+out)
					}
					mu.Unlock()
					select {
					case <-done:
						return
					case <-time.After(100 * time.Millisecond):
					}
				}
			}()
			d.ensure(ctx, t, next, nil)
			close(done)
			wg.Wait()
			for _, b := range bad {
				t.Errorf("round %d: %s", round, b)
			}
			settle(ctx, t, d, before, design, build)
			var last string
			ok := false
			for try := 1; try <= 5 && !ok; try++ {
				out, isErr, err := sd.call(ctx, "send", map[string]any{"address": build, "message": text, "id": key})
				if err != nil {
					t.Fatalf("round %d: design's serve: %v", round, err)
				}
				ok, last = !isErr, out
				if !ok {
					time.Sleep(2 * time.Second)
				}
			}
			if !ok {
				t.Fatalf("round %d: the retry with id %s did not succeed in 5 tries: %q", round, key, last)
			}
			if n := d.countFrom(ctx, t, build, design, text); n != 1 {
				t.Errorf("round %d: build's inbox holds %d messages from design with text %q (id %s, %d sends during the change); want exactly 1", round, n, text, key, sends)
			} else {
				step(t, "round %d: id %s held exactly one message after %d sends and a retry", round, key, sends)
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
