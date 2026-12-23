//go:build e2e

package policye2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/jwt/v2"
	"github.com/nats-io/nkeys"

	"github.com/bogworks/mash/internal/listset"
)

const (
	gus = "acme.dev.gus"

	// createBound is the longest one create may take. The receipt records the times; this is only a bound against a hang.
	createBound = 60 * time.Second

	// timingInboxMax is the inbox byte cap the timing run sets in config.json (limits.inbox_max_bytes). Every endpoint's
	// inbox stream reserves this much of the account's JetStream disk; the default (16 MiB) fills the harness account's
	// 2 GiB after about 118 endpoints. 2 MiB is the smallest the product accepts (twice the largest message).
	timingInboxMax = "2MiB"
)

// smallInboxes sets limits.inbox_max_bytes in the deployment's config.json to size for the rest of the test, keeping the
// file as it was in config.json.before-timing and putting it back (by rename) when the test ends. mashctl reads the
// setting through config.Load, ctl.OpenAdmin (SetLimits) and the inbox stream config of each create.
func (d *deployment) smallInboxes(t *testing.T, size string) {
	t.Helper()
	path := filepath.Join(d.mash, "config.json")
	aside := path + ".before-timing"
	st, err := os.Stat(path)
	if err != nil {
		t.Fatalf("read the deployment's config.json: %v", err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read the deployment's config.json: %v", err)
	}
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("parse %s: %v", path, err)
	}
	limits := map[string]json.RawMessage{}
	if cur, ok := doc["limits"]; ok && string(cur) != "null" {
		if err := json.Unmarshal(cur, &limits); err != nil {
			t.Fatalf("parse limits in %s: %v", path, err)
		}
	}
	limits["inbox_max_bytes"], _ = json.Marshal(size)
	doc["limits"], _ = json.Marshal(limits)
	out, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	bk, err := os.OpenFile(aside, os.O_WRONLY|os.O_CREATE|os.O_EXCL, st.Mode().Perm())
	if err != nil {
		t.Fatalf("keep a copy of config.json: %v", err)
	}
	_, werr := bk.Write(raw)
	if cerr := bk.Close(); werr == nil {
		werr = cerr
	}
	if werr != nil {
		t.Fatalf("keep a copy of config.json: %v", werr)
	}
	t.Cleanup(func() {
		if err := os.Rename(aside, path); err != nil {
			t.Errorf("put config.json back from %s: %v", aside, err)
		}
	})
	if err := os.WriteFile(path, append(out, '\n'), st.Mode().Perm()); err != nil {
		t.Fatalf("write config.json: %v", err)
	}
	note("harness setting: config.json limits.inbox_max_bytes = %q for the timing run (the original is kept as %s and put back after). Reason: each endpoint's inbox stream reserves its byte cap (default 16 MiB) from the account's JetStream disk, which scripts/mash-local-nats-setup.sh sets to 2 GiB (--js-disk), so about 118 streams fill it (err_code=10047, insufficient storage); at %s the up-to-450 endpoints reserve under 1 GiB.", size, aside, size)
}

// policyCtlRaw runs `mashctl-policy args...` (no "policy" word: the endpoint commands) as the administrator, with the
// feature switch and the policy bucket pattern, as policyCtl does.
func (d *deployment) policyCtlRaw(ctx context.Context, args ...string) result {
	e := append(d.adminEnv(), "MASH_FEATURES=policy", "MASH_POLICY_BUCKET="+policyBucketPattern())
	return host{name: "mash-a"}.run(ctx, e, append([]string{ctlPolicy}, args...)...)
}

// timedCreate runs `mashctl endpoint create addr` like policyCtlRaw, without a receipt entry of its own (the timing run
// makes hundreds; the caller records the ones it chooses), and says how long it took.
func (d *deployment) timedCreate(ctx context.Context, addr string) (result, time.Duration) {
	e := append(d.adminEnv(), "MASH_FEATURES=policy", "MASH_POLICY_BUCKET="+policyBucketPattern())
	cctx, cancel := context.WithTimeout(ctx, createBound)
	defer cancel()
	c := host{name: "mash-a"}.cmd(cctx, e, ctlPolicy, "endpoint", "create", addr)
	var buf bytes.Buffer
	c.Stdout, c.Stderr = &buf, &buf
	start := time.Now()
	err := c.Run()
	took := time.Since(start)
	rc := 0
	if err != nil {
		rc = exitCode(err)
		if _, ok := err.(*exec.ExitError); !ok {
			buf.WriteString("\n" + err.Error() + "\n")
		}
	}
	return result{Out: buf.String(), RC: rc}, took
}

// accountState is the account JWT as the resolver holds it: its id, its size, and each signing key with its scope as JSON.
type accountState struct {
	jti  string
	size int
	keys map[string]string
}

// readAccount reads the account JWT from the resolver (system account lookup) and decodes it.
func (d *deployment) readAccount(ctx context.Context, t *testing.T) accountState {
	t.Helper()
	v := d.driver(ctx, t)
	tok, err := v.res.Lookup(ctx, v.account)
	if err != nil {
		t.Fatalf("read the account JWT: %v", err)
	}
	ac, err := jwt.DecodeAccountClaims(tok)
	if err != nil {
		t.Fatalf("decode the account JWT: %v", err)
	}
	s := accountState{jti: ac.ID, size: len(tok), keys: map[string]string{}}
	for k := range ac.SigningKeys {
		sc, _ := ac.SigningKeys.GetScope(k)
		b, err := json.Marshal(sc)
		if err != nil {
			t.Fatalf("signing key %s: %v", k, err)
		}
		s.keys[k] = string(b)
	}
	return s
}

// sizeWithOneMore is the length of the account JWT tok with one more scoped key, under the template the endpoint like has
// there: what a create of an address of the same length and group makes the operator sign (throwaway keys here). It also
// gives the length of a token over jwt.MaxTokenSize, which the library refuses to encode.
func sizeWithOneMore(tok, like string) (int, error) {
	ac, err := jwt.DecodeAccountClaims(tok)
	if err != nil {
		return 0, err
	}
	var more *jwt.UserScope
	for _, k := range ac.SigningKeys.Keys() {
		sc, _ := ac.SigningKeys.GetScope(k)
		if us, ok := sc.(*jwt.UserScope); ok && us.Role == like {
			c := *us
			more = &c
		}
	}
	if more == nil {
		return 0, fmt.Errorf("the account has no scoped key of %s", like)
	}
	key, err := nkeys.CreateAccount()
	if err != nil {
		return 0, err
	}
	if more.Key, err = key.PublicKey(); err != nil {
		return 0, err
	}
	ac.SigningKeys.AddScopedSigner(more)
	op, err := nkeys.CreateOperator()
	if err != nil {
		return 0, err
	}
	next, err := listset.SignAccount(ac, op)
	if over := (*listset.OverCapError)(nil); errors.As(err, &over) {
		return over.Bytes, nil
	}
	return len(next), err
}

// An account just under the cap has a token; the key that takes it over the cap is still measured.
func TestSizeWithOneMoreOverTheCap(t *testing.T) {
	const like = "acme.dev.t101"
	newKey := func(kp nkeys.KeyPair, err error) (nkeys.KeyPair, string) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		pub, err := kp.PublicKey()
		if err != nil {
			t.Fatal(err)
		}
		return kp, pub
	}
	op, _ := newKey(nkeys.CreateOperator())
	_, apub := newKey(nkeys.CreateAccount())
	ac := jwt.NewAccountClaims(apub)
	scope := jwt.NewUserScope()
	_, scope.Key = newKey(nkeys.CreateAccount())
	scope.Role = like
	scope.Template.Pub.Allow.Add(strings.Repeat("s", 1000))
	ac.SigningKeys.AddScopedSigner(scope)
	ac.Description = strings.Repeat("d", 700_000)
	tok, err := ac.Encode(op)
	if err != nil {
		t.Fatal(err)
	}
	// 3 bytes of claims are 4 of the token: leave room for less than one more key
	ac.Description += strings.Repeat("d", (jwt.MaxTokenSize-len(tok))*3/4-300)
	if tok, err = ac.Encode(op); err != nil {
		t.Fatal(err)
	}
	need, err := sizeWithOneMore(tok, like)
	if err != nil {
		t.Fatalf("an account of %d bytes with one more key: %v", len(tok), err)
	}
	if d := need - len(tok); need <= jwt.MaxTokenSize || d < 1000*4/3 || d > 3000 {
		t.Errorf("an account of %d bytes needs %d with one more key; want over %d by that key's size", len(tok), need, jwt.MaxTokenSize)
	}
}

// accountFull is nil when r, the failed create of addr, is the refusal for size, and the account JWT it refused (need
// bytes, measured here) is over limit. Otherwise it says why r does not show a full account.
func accountFull(r result, addr string, need, limit int) error {
	if need <= limit {
		return fmt.Errorf("the account JWT with %s would be %d bytes, within the limit of %d", addr, need, limit)
	}
	want := fmt.Sprintf("not applied: %s: the account that holds acme is full it needs %s of %s; nothing was changed", addr, listset.KiB(need), listset.KiB(limit))
	if r.RC != 1 || !strings.Contains(flat(r.Out), want) {
		return fmt.Errorf("exit %d, and the output does not say %q", r.RC, want)
	}
	return nil
}

// The 450 run may stop early only on a real size refusal (#2703).
func TestAccountFull(t *testing.T) {
	const addr, limit = "acme.dev.t102", jwt.MaxTokenSize
	refusal := func(addr string, need, limit int) string {
		return listset.StopMessage("acme", need, limit, addr) + "\n" + listset.StopHint("create") + "\n"
	}
	for _, c := range []struct {
		name string
		r    result
		need int
		full bool
	}{
		{"over the limit", result{refusal(addr, limit+1, limit), 1}, limit + 1, true},
		{"at the limit", result{refusal(addr, limit, limit), 1}, limit, false},
		{"full at a small size", result{refusal(addr, 140<<10, limit), 1}, 140 << 10, false},
		{"full at a small size, against a smaller limit", result{refusal(addr, 141<<10, 140<<10), 1}, 141 << 10, false},
		{"over the limit, but the refusal gives a smaller size", result{refusal(addr, 141<<10, 140<<10), 1}, limit + 1, false},
		{"the refusal of another address", result{refusal("acme.dev.t103", limit+1, limit), 1}, limit + 1, false},
		{"another thing is full", result{"not applied: " + addr + ": its inbox is full; nothing was changed\n", 1}, limit + 1, false},
		{"the policy record is too large", result{"not applied: " + addr + ": the policy record would be too large to store; nothing was changed\n", 1}, limit + 1, false},
		{"another exit code", result{refusal(addr, limit+1, limit), 2}, limit + 1, false},
	} {
		if err := accountFull(c.r, addr, c.need, limit); (err == nil) != c.full {
			t.Errorf("%s: full account %v (%v), want %v", c.name, err == nil, err, c.full)
		}
	}
}

// stableCids waits until the connection ids of addrs are the same on two reads two seconds apart (a policy apply closes
// connections and the endpoints reconnect), and returns them.
func (d *deployment) stableCids(ctx context.Context, t *testing.T, addrs ...string) map[string][]uint64 {
	t.Helper()
	read := func() map[string][]uint64 {
		conns := d.connz(ctx, t)
		m := map[string][]uint64{}
		for _, a := range addrs {
			m[a] = cidsOf(conns, a)
		}
		return m
	}
	deadline := time.Now().Add(60 * time.Second)
	prev := read()
	for {
		time.Sleep(2 * time.Second)
		cur := read()
		same := true
		for _, a := range addrs {
			if len(cur[a]) == 0 || !slices.Equal(cur[a], prev[a]) {
				same = false
			}
		}
		if same {
			return cur
		}
		if time.Now().After(deadline) {
			t.Fatalf("the connections of %v did not settle within 60 s", addrs)
		}
		prev = cur
	}
}

// Extra coverage for AT-003 and REQ-010 (not a counted scenario): an endpoint created under a policy through the real
// `mashctl endpoint create`. Without the operator key it stops and changes nothing; with it, one scoped key joins the
// account, no other key or template moves, the credential is signed by that key, no running endpoint reconnects, and
// the new endpoint reaches what its group allows. A second create of the address does not add a second key. The run
// records how long a create takes at 100 endpoints, and at 450 when E2E_CREATE_450=1.
//
// The test makes its own deployment. mashctl makes the key pair itself (no --public-key: that option needs --out and
// installs no creds file here), so the creds file is <config>/<address>.creds, which the test copies to the endpoint host.
func TestE2ECreateUnderPolicy(t *testing.T) {
	recordExtra(t)
	d := newDeployment(t, "create", t.Cleanup)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Hour)
	t.Cleanup(cancel)

	// 1. migrated, the policy bucket made, a policy applied by the real command, design and build online.
	d.migrate(ctx, t)
	v := d.driver(ctx, t) // makes the policy bucket, as operations does
	file := filepath.Join(d.dir, "policy1.json")
	doc := groupDoc(devToDev(), nil)
	if err := os.WriteFile(file, doc, 0o600); err != nil {
		t.Fatal(err)
	}
	note("policy file policy1.json:\n```\n%s\n```", doc)
	wantOut(t, "apply", d.policyCtl(ctx, nil, "apply", file), 0, "applied: generation 1 is in force")
	d.wantShown(ctx, t, 1, 0)
	d.waitOnline(ctx, t, design, build)
	cids := d.stableCids(ctx, t, design, build)
	step(t, "design and build are connected under generation 1; connection ids: design %v, build %v", cids[design], cids[build])
	servers := len(v.urls)
	step(t, "the deployment has %d NATS server(s)", servers)

	credsFile := filepath.Join(d.mash, gus+".creds")

	// 2. without the operator key.
	keyDir, err := d.keyDir(v.cfg)
	if err != nil {
		t.Fatal(err)
	}
	opKey := filepath.Join(keyDir, "operator.nk")
	aside := filepath.Join(d.dir, "operator.nk.aside")
	if _, err := os.Stat(opKey); err != nil {
		t.Fatalf("the operator key is not at %s: %v", opKey, err)
	}
	asideOut := false
	restore := func() {
		if asideOut {
			if err := os.Rename(aside, opKey); err != nil {
				t.Errorf("put the operator key back: %v", err)
				return
			}
			asideOut = false
		}
	}
	t.Cleanup(restore)
	before := d.readAccount(ctx, t)
	step(t, "the account JWT before: %d signing keys, %d bytes, jti %s", len(before.keys), before.size, before.jti)
	if err := os.Rename(opKey, aside); err != nil {
		t.Fatalf("move the operator key aside: %v", err)
	}
	asideOut = true
	step(t, "the operator key is moved aside (to %s) for this step", aside)
	r := d.policyCtlRaw(ctx, "endpoint", "create", gus)
	restore()
	step(t, "the operator key is back in %s", keyDir)
	wantOut(t, "create without the operator key", r, 1, "not applied: under a policy, create needs the operator key")
	if _, err := os.Stat(credsFile); err == nil {
		t.Errorf("a creds file was written without the operator key: %s", credsFile)
	} else {
		step(t, "no creds file was written")
	}
	if _, err := os.Stat(credsFile + ".pending"); err == nil {
		t.Errorf("a staged key file was left without the operator key: %s.pending", credsFile)
	}
	after := d.readAccount(ctx, t)
	if after.jti != before.jti || !equalKeys(before.keys, after.keys) {
		t.Errorf("the account changed although the create was refused: jti %s -> %s, %d -> %d keys", before.jti, after.jti, len(before.keys), len(after.keys))
	} else {
		step(t, "nothing changed on the account: jti %s, %d signing keys", after.jti, len(after.keys))
	}

	// 3. with the key.
	t0 := time.Now()
	r = d.policyCtlRaw(ctx, "endpoint", "create", gus)
	step(t, "create took %s", time.Since(t0).Round(time.Millisecond))
	wantOut(t, "create "+gus, r, 0, "created "+gus+" on")
	one := d.readAccount(ctx, t)
	var added []string
	for k := range one.keys {
		if _, had := before.keys[k]; !had {
			added = append(added, k)
		}
	}
	for k, sc := range before.keys {
		if one.keys[k] != sc {
			t.Errorf("signing key %s was changed or removed by the create", k)
		}
	}
	if len(added) != 1 || len(one.keys) != len(before.keys)+1 {
		t.Fatalf("the account has %d signing keys after the create, want %d (exactly one new); new keys %v", len(one.keys), len(before.keys)+1, added)
	}
	scoped := added[0]
	step(t, "the account's signing keys grew by exactly one scoped key (%d -> %d); every other key and template is identical", len(before.keys), len(one.keys))
	d.wantShown(ctx, t, 1, 0)

	raw, err := os.ReadFile(credsFile)
	if err != nil {
		t.Fatalf("no creds file after the create: %v", err)
	}
	uc, err := credsClaims(raw)
	if err != nil {
		t.Fatalf("decode the creds: %v", err)
	}
	switch {
	case uc.Issuer != scoped:
		t.Errorf("the credential is issued by %s, want the new scoped key %s", uc.Issuer, scoped)
	case uc.IssuerAccount != v.account:
		t.Errorf("the credential's issuer account is %s, want the account %s", uc.IssuerAccount, v.account)
	case !uc.HasEmptyPermissions():
		t.Errorf("the credential carries permissions of its own: pub %v/%v, sub %v/%v", uc.Pub.Allow, uc.Pub.Deny, uc.Sub.Allow, uc.Sub.Deny)
	default:
		step(t, "the credential is signed by the new scoped key, issuer account is the account, and its own Pub/Sub are empty (the permissions are the key's template)")
	}

	if err := d.ep.putFile(ctx, credsFile, d.epCreds(gus), 0o600); err != nil {
		t.Fatal(err)
	}
	d.startServe(ctx, t, gus)
	d.waitOnline(ctx, t, gus)
	step(t, "%s connects with the creds and is online (connection ids %v)", gus, cidsOf(d.connz(ctx, t), gus))
	time.Sleep(5 * time.Second) // a reconnect forced by the create would show by now
	now := d.stableCids(ctx, t, design, build)
	for _, a := range []string{design, build} {
		if !slices.Equal(now[a], cids[a]) {
			t.Errorf("%s was reconnected by the create: connection ids %v -> %v", a, cids[a], now[a])
		} else {
			step(t, "%s kept its connection (ids %v): the create reconnected no one", a, now[a])
		}
	}
	d.expectMail(ctx, t, gus, design)        // dev -> dev
	d.expectMailRefused(ctx, t, gus, deploy) // dev -> ops: no rule

	// 4. the same command again: no second key.
	r = d.policyCtlRaw(ctx, "endpoint", "create", gus)
	if r.RC == 0 {
		step(t, "the rerun exited 0")
	} else {
		wantOut(t, "create "+gus+" again", r, 1, gus+" already exists")
	}
	again := d.readAccount(ctx, t)
	if len(again.keys) != len(one.keys) || !equalKeys(one.keys, again.keys) {
		t.Errorf("the rerun changed the signing keys: %d -> %d", len(one.keys), len(again.keys))
	} else {
		step(t, "the rerun added no second key: %d signing keys", len(again.keys))
	}

	// 5. timing.
	t.Run("timing", func(t *testing.T) {
		d.smallInboxes(t, timingInboxMax)
		have := len(acmeEndpoints) + 1 // the migrated endpoints and gus
		name := func(i int) string { return fmt.Sprintf("acme.dev.t%03d", i) }
		grow := func(to int) {
			for i := have + 1; i <= to; i++ {
				addr := name(i)
				r, took := d.timedCreate(ctx, addr)
				if r.RC != 0 {
					recordCommand(d.policyShow("endpoint create "+addr), r.Out, r.RC)
					if strings.Contains(r.Out, "err_code=10047") || strings.Contains(r.Out, "insufficient storage resources") {
						t.Fatalf("create %s (endpoint %d) failed on a harness storage limit, not a defect in create: the NATS account's JetStream disk reservation (--js-disk in scripts/mash-local-nats-setup.sh) is used up by the inbox streams' byte caps; lower config.json limits.inbox_max_bytes (timingInboxMax in create_test.go, now %s) or raise the account's disk", addr, i, timingInboxMax)
					}
					if to <= 100 {
						t.Fatalf("create %s (endpoint %d) failed (exit %d)", addr, i, r.RC)
					}
					// the 450 run: how far the account goes is part of the record. The account JWT the servers hold and the
					// server's own max_payload say whether it is full, not the refusal alone.
					tok, err := v.res.Lookup(ctx, v.account)
					if err != nil {
						t.Fatalf("create %s (endpoint %d) failed (exit %d); read the account JWT: %v", addr, i, r.RC, err)
					}
					need, err := sizeWithOneMore(tok, name(i-1))
					if err != nil {
						t.Fatalf("create %s (endpoint %d) failed (exit %d); measure the account JWT: %v", addr, i, r.RC, err)
					}
					limit := min(int(v.sys.MaxPayload()), jwt.MaxTokenSize)
					if err := accountFull(r, addr, need, limit); err != nil {
						t.Fatalf("create %s (endpoint %d) failed (exit %d), and the account is not full: %v", addr, i, r.RC, err)
					}
					step(t, "endpoint %d: the account is full (its JWT would be %d bytes, over the limit of %d); the run stops here", i, need, limit)
					return
				}
				have = i
				if i%10 == 0 || i == to {
					step(t, "endpoint %d of %d (%s): create took %s", i, to, addr, took.Round(time.Millisecond))
				}
			}
		}
		// total checks that the account holds one signing key for each of the n endpoints.
		total := func(n int) accountState {
			a := d.readAccount(ctx, t)
			if len(a.keys) != n {
				t.Errorf("the account has %d signing keys, want %d: one for each endpoint", len(a.keys), n)
			}
			return a
		}
		grow(100)
		a := total(100)
		step(t, "at 100 endpoints: the account JWT is %d bytes, %d signing keys", a.size, len(a.keys))
		d.wantShown(ctx, t, 1, 0)
		if os.Getenv("E2E_CREATE_450") == "1" {
			grow(450)
			a = total(have) // under 450 only when the account filled up first
			if have != 450 {
				step(t, "the account filled up at %d endpoints", have)
			}
			step(t, "at the end of the 450 run: the account JWT is %d bytes, %d signing keys", a.size, len(a.keys))
			d.wantShown(ctx, t, 1, 0)
		} else {
			step(t, "the 450 run is not made (it runs only when E2E_CREATE_450=1)")
		}
	})

	// 6. one server down.
	t.Run("one server down", func(t *testing.T) {
		// The harness makes one nats-server per deployment (scripts/mash-local-nats-setup.sh) and records one pid
		// (server.pid, natsPID); there is no second server whose recorded pid could be stopped and started again.
		reason := fmt.Sprintf("the deployment has %d NATS server(s) and the harness records the pid of one only: no second server to stop", servers)
		step(t, "SKIPPED: one server down: %s", reason)
		t.Skip(reason)
	})
}

// policyShow is the command line the receipt prints for a policy-build mashctl run that did not go through host.run.
func (d *deployment) policyShow(args string) string {
	return host{name: "mash-a"}.show(d.adminEnv(), append([]string{ctlPolicy}, strings.Fields(args)...)...)
}

func equalKeys(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}
