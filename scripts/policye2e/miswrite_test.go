//go:build e2e

package policye2e

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nats-io/jwt/v2"
	"github.com/nats-io/nkeys"

	"github.com/bogworks/mash/internal/listset"
)

// restartNats stops the deployment's nats-server and starts it again with the setup script's own --stop and --start,
// which signal only the pid the script recorded in server.pid (after checking it is this deployment's nats-server).
// The server keeps its directory, its port and its config.
func (d *deployment) restartNats(ctx context.Context, t *testing.T) {
	t.Helper()
	if r := d.admin(ctx, cfg.SetupScript, "--dir", d.nats, "--stop"); r.RC != 0 {
		t.Fatalf("stop the nats-server failed (exit %d)", r.RC)
	}
	if r := d.admin(ctx, cfg.SetupScript, "--dir", d.nats, "--start"); r.RC != 0 || !strings.Contains(r.Out, "nats-server pid") {
		t.Fatalf("start the nats-server failed (exit %d)", r.RC)
	}
}

// appliedLine says whether any output line starts "applied:" (what mashctl prints when a generation is proved).
func appliedLine(out string) bool {
	for _, l := range strings.Split(out, "\n") {
		if strings.HasPrefix(strings.TrimSpace(l), "applied:") {
			return true
		}
	}
	return false
}

// wantRepair fails unless out, the text of a command the issuer check refused, gives the repair in the error (replace
// the key in keyFile) and the command to run again as the hint. Nothing was pushed, so it warns of no restart.
func wantRepair(t *testing.T, what, out, keyFile, again string) {
	t.Helper()
	got := strings.Join(strings.Fields(strings.ReplaceAll(out, "\\\n", " ")), " ")
	for _, want := range []string{"repair: replace the key in " + keyFile + " with the operator key", "hint: " + again} {
		if !strings.Contains(got, want) {
			t.Errorf("%s: the output lacks %q:\n%s", what, want, out)
		}
	}
	if strings.Contains(got, "restart") {
		t.Errorf("%s: the output warns of a restart though nothing was pushed:\n%s", what, out)
	}
}

// wantRepairJSON is wantRepair for the error and hint of a --json answer.
func wantRepairJSON(t *testing.T, what, out, keyFile, again string) {
	t.Helper()
	var v struct {
		Error string `json:"error"`
		Hint  string `json:"hint"`
	}
	i := strings.Index(out, "{")
	want := "repair: replace the key in " + keyFile + " with the operator key"
	if i < 0 || json.NewDecoder(strings.NewReader(out[i:])).Decode(&v) != nil || v.Hint != again || !strings.Contains(v.Error, want) {
		t.Errorf("%s: the error is %q, want it to contain %q; the hint is %q, want %q; output:\n%s", what, v.Error, want, v.Hint, again, out)
	}
}

// AT-024: a mis-signed write is never proved. The operator key in the administrator's key store is replaced by another
// operator key, so the account record mashctl pushes is signed by a key the server does not trust. The contract says
// the server answers 200 to such a push; whether this harness's server does is the server's behavior and is not
// asserted here. What is asserted is what mashctl must do whatever the server answered: the write is not proved, the
// run fails (exit 1, no "applied:" line, --json never reads "applied"), a rerun with the same key fails the same way,
// and with the real key back a rerun repairs it and every endpoint connects after a server restart. The refusal of
// policy apply and of endpoint create gives that repair.
// A last run gets the wrong-key record to the server (an operator.jwt that declares both keys), which --json must
// call partial. Repairing that case is not covered: it does not work yet (issue #2805).
func TestE2EMisSignedWrite(t *testing.T) {
	record(t)
	d := newDeployment(t, "miswrite", t.Cleanup)
	ctx := ctxT(t)
	d.migrate(ctx, t)
	d.driver(ctx, t) // makes the policy bucket
	d.startServe(ctx, t, design)
	d.startServe(ctx, t, build)
	d.waitOnline(ctx, t, design, build)

	write := func(name string, rules []listset.FileRule, exc []listset.FileException) string {
		p := filepath.Join(d.dir, name)
		if err := os.WriteFile(p, groupDoc(rules, exc), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	file1 := write("policy1.json", devToDev(), nil)
	file2 := write("policy2.json", devToDev(), []listset.FileException{{From: build, To: design, Effect: listset.ExceptionDeny}})

	// 1. a good policy: generation 1 in force.
	wantOut(t, "apply the first policy", d.policyCtl(ctx, nil, "apply", file1), 0, "applied: generation 1 is in force")
	d.wantShown(ctx, t, 1, 0)
	d.expectMail(ctx, t, design, build)

	accountToken := func() string {
		t.Helper()
		v := d.driver(ctx, t)
		tok, err := v.res.Lookup(ctx, v.account)
		if err != nil {
			t.Fatalf("read the account JWT: %v", err)
		}
		return tok
	}
	tokBefore := accountToken()

	// 2. the operator key is replaced; the real file is moved aside, never deleted, and put back by cleanup if a failure
	// stops the test before step 3.
	c, err := d.loadConfig()
	if err != nil {
		t.Fatal(err)
	}
	keyDir, err := d.keyDir(c)
	if err != nil {
		t.Fatal(err)
	}
	opKey := filepath.Join(keyDir, "operator.nk")
	aside := opKey + ".real"
	if _, err := os.Stat(opKey); err != nil {
		t.Fatalf("the operator key is not at %s: %v", opKey, err)
	}
	if err := os.Rename(opKey, aside); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := os.Stat(aside); err == nil {
			_ = os.Rename(aside, opKey)
		}
	})
	op, err := nkeys.CreateOperator()
	if err != nil {
		t.Fatal(err)
	}
	seed, err := op.Seed()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(opKey, append(seed, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	step(t, "operator.nk is now a freshly generated operator key; the real one is at operator.nk.real")

	notProved := func(what string) {
		t.Helper()
		r := d.policyCtl(ctx, nil, "apply", file2)
		if r.RC != 1 || appliedLine(r.Out) {
			t.Errorf("%s: exit %d (want 1), applied line %v; output:\n%s", what, r.RC, appliedLine(r.Out), r.Out)
		} else {
			step(t, "%s: exit 1 and no applied line", what)
		}
		// the refusal names the key (internal/apply/trust.go: "... is not an accepted issuer ... operator key"); the output
		// wraps at 80 columns, so match it folded
		if low := strings.ToLower(strings.Join(strings.Fields(r.Out), " ")); !strings.Contains(low, "operator key") && !strings.Contains(low, "issuer") {
			t.Errorf("%s: the refusal does not mention the operator key or the issuer; output:\n%s", what, r.Out)
		}
		wantRepair(t, what, r.Out, opKey, "mashctl policy apply "+file2)
		j := d.policyCtl(ctx, nil, "apply", file2, "--json")
		wantRepairJSON(t, what+" (--json)", j.Out, opKey, "mashctl policy apply "+file2+" --json")
		i := strings.Index(j.Out, "{")
		var v struct {
			Outcome string `json:"outcome"`
			Error   string `json:"error"`
		}
		if i < 0 {
			t.Errorf("%s: apply --json printed no JSON object; output:\n%s", what, j.Out)
		} else if err := json.NewDecoder(strings.NewReader(j.Out[i:])).Decode(&v); err != nil {
			t.Errorf("%s: apply --json did not decode: %v; output:\n%s", what, err, j.Out)
		}
		// a failed apply prints either an outcome (not "applied") or an error object (live run c9a59418: the wrong key
		// gives {"error":"apply failed: ... not an accepted issuer ..."} with no outcome field); one of them is required
		if v.Outcome == "applied" || (v.Outcome == "" && v.Error == "") {
			t.Errorf("%s: apply --json has outcome %q and error %q; want an error or an outcome other than \"applied\"", what, v.Outcome, v.Error)
		}
		if j.RC != 1 || v.Outcome == "applied" {
			t.Errorf("%s: apply --json exit %d, outcome %q; want exit 1 and not \"applied\"; output:\n%s", what, j.RC, v.Outcome, j.Out)
		}
		// generation 2 is not in force: show records 1 (it may list 2 as pending).
		if s := d.shown(ctx, t); s.Generation != 1 {
			t.Errorf("%s: policy show records generation %d, want 1", what, s.Generation)
		}
	}
	notProved("apply signed by the wrong key")
	notProved("the same wrong key again")
	// endpoint create under the policy is stopped by the same check.
	const added = "acme.dev.gus"
	c1 := d.policyCtlRaw(ctx, "endpoint", "create", added)
	if c1.RC != 1 || !strings.Contains(flat(c1.Out), "not an accepted issuer") {
		t.Errorf("create with the wrong key: exit %d; want 1 and the issuer refusal:\n%s", c1.RC, c1.Out)
	}
	wantRepair(t, "create with the wrong key", c1.Out, opKey, "mashctl endpoint create "+added)
	c2 := d.policyCtlRaw(ctx, "endpoint", "create", added, "--json")
	if c2.RC != 1 {
		t.Errorf("create --json with the wrong key: exit %d, want 1", c2.RC)
	}
	wantRepairJSON(t, "create --json with the wrong key", c2.Out, opKey, "mashctl endpoint create "+added+" --json")
	// Nothing reached the server: with the wrong key mashctl stops at its own check of the account record's issuer,
	// before it signs or pushes anything (the case where the server receives a bad push and the proof then fails is the
	// unit tests' on the proof logic, internal/policyapply/writeproof_test.go), so the account JWT is byte-identical.
	if got := accountToken(); got != tokBefore {
		t.Errorf("the account JWT changed though no wrong-key apply succeeded (%d bytes before, %d after)", len(tokBefore), len(got))
	} else {
		step(t, "the account JWT is byte-identical before and after the wrong-key runs")
	}

	// The exception is on build -> design, a pair that has sent no mail: design -> build was mailed above, and an
	// exception on it would be stopped by the seven-day cutoff guard (AT-006), which would hide what this test shows.
	// 3. the real key back (the rename replaces the wrong key's file): the rerun repairs it.
	if err := os.Rename(aside, opKey); err != nil {
		t.Fatal(err)
	}
	wantOut(t, "apply with the real key", d.policyCtl(ctx, nil, "apply", file2), 0, "applied: generation 2 is in force")
	d.wantShown(ctx, t, 2, 0)
	d.expectMailRefused(ctx, t, build, design) // the exception

	// 4. after a server restart every endpoint of the account connects, and mail the policy allows is delivered.
	d.restartNats(ctx, t)
	d.waitOnline(ctx, t, design, build)
	d.expectMail(ctx, t, design, build)

	// 5. past the issuer check: the wrong key again, with an operator.jwt signed by it that also declares the real
	// operator key, so mashctl accepts both the record it fetches and the one it signs. The servers trust only the real
	// key. Last, because the repair half is missing: the servers store the rejected record, and apply with the real key
	// back then refuses (issue #2805).
	if err := os.Rename(opKey, aside); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(opKey, append(seed, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	stale := filepath.Join(keyDir, "operator.jwt")
	real, err := os.ReadFile(aside)
	if err != nil {
		t.Fatal(err)
	}
	realKP, err := nkeys.ParseDecoratedNKey(real)
	if err != nil {
		t.Fatal(err)
	}
	realPub, err := realKP.PublicKey()
	if err != nil {
		t.Fatal(err)
	}
	wrongPub, err := op.PublicKey()
	if err != nil {
		t.Fatal(err)
	}
	oc := jwt.NewOperatorClaims(wrongPub)
	oc.SigningKeys.Add(realPub)
	crafted, err := oc.Encode(op)
	if err != nil {
		t.Fatal(err)
	}
	jwtAside := stale + ".real"
	had := true
	if err := os.Rename(stale, jwtAside); os.IsNotExist(err) {
		had = false
	} else if err != nil {
		t.Fatal(err)
	}
	// restoreJWT puts back what was there, whatever operator.jwt holds now (a failed write can leave half a token).
	restored := false
	restoreJWT := func() {
		t.Helper()
		if restored {
			return
		}
		var err error
		if had {
			err = os.Rename(jwtAside, stale)
		} else if err = os.Remove(stale); os.IsNotExist(err) { // there was none before the test
			err = nil
		}
		if err != nil {
			t.Errorf("restore operator.jwt: %v", err)
			return
		}
		restored = true
	}
	t.Cleanup(restoreJWT)
	if err := os.WriteFile(stale, []byte(crafted+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	step(t, "operator.jwt now names both keys, so the wrong-key record passes mashctl's own issuer check")
	pushed := d.policyCtl(ctx, nil, "apply", file1)
	low := strings.ToLower(flat(pushed.Out))
	if pushed.RC != 1 || appliedLine(pushed.Out) {
		t.Errorf("push of a wrong-key record: exit %d (want 1), applied line %v; output:\n%s", pushed.RC, appliedLine(pushed.Out), pushed.Out)
	}
	// The server's own reason for refusing is dropped from the answer, so it reads as a pending generation (issue #3351).
	const pending = "reached 0 of 1 servers; it is pending"
	if strings.Contains(low, "not an accepted issuer") || !strings.Contains(low, pending) {
		t.Errorf("push of a wrong-key record: want %q, not mashctl's own refusal; output:\n%s", pending, pushed.Out)
	}
	// the push reached the server: the record it stores is the one signed by the wrong key
	if got, err := jwt.DecodeAccountClaims(accountToken()); err != nil || got.Issuer != wrongPub {
		t.Errorf("after the rejected push: the stored account JWT is not signed by the wrong key (%v)", err)
	}
	d.wantShown(ctx, t, 2, 3) // generation 3 stays pending (ADR 0205)
	// the same push again with --json: the answer says partial and pending too (AT-024; the reason is issue #3351)
	j := d.policyCtl(ctx, nil, "apply", file1, "--json")
	var answer struct {
		Outcome string `json:"outcome"`
		Message string `json:"message"`
	}
	if i := strings.Index(j.Out, "{"); i < 0 {
		t.Errorf("push of a wrong-key record --json: no JSON object; output:\n%s", j.Out)
	} else if err := json.NewDecoder(strings.NewReader(j.Out[i:])).Decode(&answer); err != nil {
		t.Errorf("push of a wrong-key record --json: %v; output:\n%s", err, j.Out)
	}
	if j.RC != 1 || answer.Outcome != "partial" || !strings.Contains(answer.Message, pending) {
		t.Errorf("push of a wrong-key record --json: exit %d, outcome %q; want exit 1, \"partial\" and %q; output:\n%s", j.RC, answer.Outcome, pending, j.Out)
	}
	d.wantShown(ctx, t, 2, 3)
	restoreJWT()
	if err := os.Rename(aside, opKey); err != nil {
		t.Fatal(err)
	}
}
