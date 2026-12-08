//go:build e2e

package policye2e

import (
	"context"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nats-io/nats.go"

	"github.com/bogworks/mash/internal/listset"
	"github.com/bogworks/mash/internal/natsauth"
)

// The seven tests of contracts/0.6.0-security-policy-e2e-addendum.md. All but TestE2ENoPolicyIsOpen share one
// deployment, migrated once; each puts the policy it needs in force first. TestE2ENoPolicyIsOpen makes its own, which is
// never migrated and never given a policy, so it sees what a 0.5.x deployment is.

var (
	cleanups []func()
	cleanMu  sync.Mutex

	sharedOnce sync.Once
	shared     *deployment
	sharedErr  string
)

func later(f func()) {
	cleanMu.Lock()
	cleanups = append(cleanups, f)
	cleanMu.Unlock()
}

func TestMain(m *testing.M) {
	header()
	code := m.Run()
	for i := len(cleanups) - 1; i >= 0; i-- {
		cleanups[i]()
	}
	note("\nreceipt: %s", cfg.Receipt)
	os.Exit(code)
}

// header records the commit and the versions of what is under test.
func header() {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	note("# policy end-to-end run\n")
	note("date: %s", time.Now().UTC().Format(time.RFC3339))
	commit := cfg.Commit
	if commit == "" {
		if out, err := exec.Command("git", "rev-parse", "HEAD").Output(); err == nil {
			commit = strings.TrimSpace(string(out))
		}
	}
	if commit == "" {
		commit = "unknown"
	}
	note("commit under test: %s", commit)
	note("endpoint host: %s", map[bool]string{true: "this host (one-host run)", false: cfg.EndpointSSH}[cfg.EndpointSSH == ""])
	env := []string{"PATH=" + cfg.Bin + ":" + os.Getenv("PATH"), "HOME=" + os.Getenv("HOME")}
	h := host{name: "mash-a"}
	h.run(ctx, env, "nats-server", "--version")
	h.run(ctx, env, "mash", "version")
	h.run(ctx, env, "mashctl", "version")
	if cfg.EndpointSSH != "" {
		note("(the mash binary on the endpoint host is the same file, copied)")
	}
	h.run(ctx, env, "uname", "-a")
}

func sharedDeployment(t *testing.T) *deployment {
	t.Helper()
	sharedOnce.Do(func() {
		defer func() {
			if shared == nil {
				sharedErr = "the shared deployment could not be made (see the first failing test)"
			}
		}()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
		defer cancel()
		d := newDeployment(t, "policy", later)
		d.migrate(ctx, t)
		shared = d
	})
	if shared == nil {
		t.Fatal(sharedErr)
	}
	return shared
}

func ctxT(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	t.Cleanup(cancel)
	return ctx
}

// devToDev is the rule of scenario 1: dev reaches dev with mail and prompt.
func devToDev() []listset.FileRule {
	return []listset.FileRule{rule("dev", "dev", "", listset.Mail, listset.Prompt)}
}

// Scenario 1 (REQ-003, AT-002): a rule dev -> dev allows mail and prompt; design mails and prompts build.
func TestE2EInsideReachDelivers(t *testing.T) {
	record(t)
	d := sharedDeployment(t)
	ctx := ctxT(t)
	d.ensure(ctx, t, devToDev(), nil)
	t.Run("mail", func(t *testing.T) {
		d.expectMail(ctx, t, design, build)
	})
	t.Run("prompt", func(t *testing.T) {
		d.expectPrompt(ctx, t, design, build)
	})
}

// Scenario 2 (REQ-006, AT-002): design mails and prompts deploy, which no rule allows.
func TestE2EOutsideReachRefused(t *testing.T) {
	record(t)
	d := sharedDeployment(t)
	ctx := ctxT(t)
	d.ensure(ctx, t, devToDev(), nil)
	t.Run("mail", func(t *testing.T) {
		d.expectMailRefused(ctx, t, design, deploy)
	})
	t.Run("prompt", func(t *testing.T) {
		d.expectPromptRefused(ctx, t, design, deploy)
	})
}

// Scenario 3 (REQ-006, AT-008): with no policy in force every pair of the setup can mail every other, with today's
// credentials and no per-endpoint key. This deployment is its own: it is never migrated and never given a policy.
func TestE2ENoPolicyIsOpen(t *testing.T) {
	record(t)
	d := newDeployment(t, "nopolicy", t.Cleanup)
	ctx := ctxT(t)

	// today's credentials: signed by the account key with the permissions inside; no per-endpoint key exists
	for _, a := range allEndpoints {
		raw, err := os.ReadFile(d.mash + "/" + a + ".creds")
		if err != nil {
			t.Fatal(err)
		}
		uc, err := credsClaims(raw)
		if err != nil {
			t.Fatal(err)
		}
		if uc.IssuerAccount != "" || len(uc.Pub.Allow) == 0 {
			t.Errorf("%s: credential is not a 0.5.x credential (issuer account %q, %d publish lines)", a, uc.IssuerAccount, len(uc.Pub.Allow))
		}
	}
	v := d.driver(ctx, t)
	if pubs, err := v.ks.EndpointPublics(); err != nil || len(pubs) != 0 {
		t.Errorf("per-endpoint keys exist (%d, err %v), want none", len(pubs), err)
	} else {
		step(t, "the credentials are 0.5.x credentials (permissions inside, account-signed) and the account has no per-endpoint key")
	}
	if rec, err := v.ledger.InForce(); err != nil || rec.Generation != 0 {
		t.Errorf("a policy generation is in force (%d, err %v), want none", rec.Generation, err)
	}

	for _, from := range acmeEndpoints {
		for _, to := range acmeEndpoints {
			if from != to {
				t.Run("mail "+from+" to "+to, func(t *testing.T) { d.expectMail(ctx, t, from, to) })
			}
		}
	}
	for _, from := range acmeEndpoints {
		for _, to := range acmeEndpoints {
			if from != to {
				t.Run("prompt "+from+" to "+to, func(t *testing.T) { d.expectPrompt(ctx, t, from, to) })
			}
		}
	}
	// No reach across owners, with or without a policy (REQ-009): the credential of an owner names only that owner.
	t.Run("mail "+design+" to "+ann+" is refused even with no policy", func(t *testing.T) {
		d.expectMailRefused(ctx, t, design, ann)
	})
}

// Scenario 4 (REQ-003, AT-005): a change takes effect on a running endpoint. design and build stay connected, the same
// mash serve processes, through three generations: with the rule, without it, with it again.
func TestE2EChangeTakesEffectRunning(t *testing.T) {
	record(t)
	d := sharedDeployment(t)
	ctx := ctxT(t)
	d.ensure(ctx, t, devToDev(), nil)
	ds := d.startServe(ctx, t, design)
	bs := d.startServe(ctx, t, build)
	d.waitOnline(ctx, t, design, build)
	pidD, pidB := ds.pid(), bs.pid()
	cidsBefore := cidsOf(d.connz(ctx, t), design)
	buildBefore := cidsOf(d.connz(ctx, t), build)
	step(t, "design (pid %d) and build (pid %d) are connected; connection ids: design %v, build %v", pidD, pidB, cidsBefore, buildBefore)

	sendViaServe := func(tag string) (string, bool, bool) {
		tok := token(tag)
		text, isErr, err := ds.call(ctx, "send", map[string]any{"address": build, "message": tok})
		if err != nil {
			t.Fatalf("design's serve: %v", err)
		}
		got, _ := d.delivered(ctx, t, build, design, tok)
		return text + "", isErr, got
	}
	text, isErr, got := sendViaServe("before")
	if isErr || !got {
		t.Fatalf("with the rule in force, design's running endpoint could not mail build: %q (delivered %v)", text, got)
	}
	step(t, "with the rule: design's running endpoint mails build, delivered")

	// the change: the rule is removed (a file with no rules denies mail and prompt)
	d.ensure(ctx, t, nil, nil)
	if !ds.alive() || !bs.alive() || ds.pid() != pidD || bs.pid() != pidB {
		t.Fatalf("an endpoint process ended: the change must not need a restart")
	}
	cidsAfter := waitNewConnection(ctx, t, d, design, cidsBefore)
	step(t, "the server closed design's connection and design's same process (pid %d) reconnected by itself: connection ids %v -> %v", pidD, cidsBefore, cidsAfter)
	buildAfter := waitNewConnection(ctx, t, d, build, buildBefore)
	step(t, "build's same process (pid %d) reconnected by itself too: connection ids %v -> %v", pidB, buildBefore, buildAfter)
	text, isErr, got = sendViaServe("removed")
	if got {
		t.Errorf("after the rule was removed, design's mail reached build")
	}
	if !isErr || !refusedRE.MatchString(text) {
		t.Errorf("after the rule was removed, design's send was not refused with a permission error: %q", text)
	} else {
		step(t, "without the rule: design's running endpoint is refused (%s), nothing in build's inbox", firstLine(text))
	}

	// re-adding the rule lets it through, again with no restart
	cidsBefore = cidsOf(d.connz(ctx, t), design)
	buildBefore = cidsOf(d.connz(ctx, t), build)
	d.ensure(ctx, t, devToDev(), nil)
	cidsAfter = waitNewConnection(ctx, t, d, design, cidsBefore)
	step(t, "reconnected again: design's connection ids %v -> %v", cidsBefore, cidsAfter)
	buildAfter = waitNewConnection(ctx, t, d, build, buildBefore)
	step(t, "reconnected again: build's connection ids %v -> %v", buildBefore, buildAfter)
	text, isErr, got = sendViaServe("readded")
	if isErr || !got {
		t.Errorf("after the rule was added again, design's mail did not get through: %q (delivered %v)", text, got)
	} else {
		step(t, "with the rule added again: delivered")
	}
	if !ds.alive() || !bs.alive() || ds.pid() != pidD || bs.pid() != pidB {
		t.Errorf("an endpoint process ended during the run")
	} else {
		step(t, "the same two processes ran throughout (pids %d, %d): no restart", pidD, pidB)
	}
}

func firstLine(s string) string {
	l, _, _ := strings.Cut(strings.TrimSpace(s), "\n")
	return l
}

// waitNewConnection waits until the endpoint has a connection the server did not list before, and none of the old ones.
func waitNewConnection(ctx context.Context, t *testing.T, d *deployment, addr string, before []uint64) []uint64 {
	t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for {
		now := cidsOf(d.connz(ctx, t), addr)
		fresh := len(now) > 0
		for _, c := range now {
			for _, b := range before {
				if c == b {
					fresh = false
				}
			}
		}
		if fresh {
			return now
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s did not reconnect on a new connection within 60 s (before %v, now %v)", addr, before, now)
		}
		time.Sleep(time.Second)
	}
}

// Scenario 5 (REQ-009, AT-009): check refuses a rule that names globex; the server denies acme's mail to globex.
func TestE2ECrossOwnerRefused(t *testing.T) {
	record(t)
	d := sharedDeployment(t)
	ctx := ctxT(t)
	d.ensure(ctx, t, devToDev(), nil)

	t.Run("check refuses a rule line naming globex", func(t *testing.T) {
		doc := groupDoc([]listset.FileRule{rule("dev", "globex.dev", "", listset.Mail)}, nil)
		note("```\n%s\n```", doc)
		_, _, err := check(doc)
		if err == nil {
			t.Fatal("check accepted a rule that names globex")
		}
		step(t, "check refused it: %v", err)
		if !strings.Contains(err.Error(), "owner") {
			t.Errorf("the refusal does not say why (the owner): %v", err)
		}
	})
	t.Run("check refuses an exception naming a globex endpoint", func(t *testing.T) {
		doc := groupDoc(devToDev(), []listset.FileException{{From: design, To: ann, Effect: listset.ExceptionAllow}})
		note("```\n%s\n```", doc)
		_, _, err := check(doc)
		if err == nil {
			t.Fatal("check accepted an exception that names globex/dev/ann")
		}
		step(t, "check refused it: %v", err)
	})
	t.Run("the server denies acme mail to globex", func(t *testing.T) {
		d.expectMailRefused(ctx, t, design, ann)
		// ann is online-capable: it holds nothing from design
		for _, m := range d.inbox(ctx, t, ann) {
			if m.From == design {
				t.Errorf("globex/dev/ann holds mail from design")
			}
		}
	})
}

// natsAs connects with the endpoint's own credentials (read from the endpoint host) and returns the connection and the
// permission errors the server reports on it.
func (d *deployment) natsAs(ctx context.Context, t *testing.T, addr string) (*nats.Conn, func() []string) {
	t.Helper()
	raw, err := d.ep.get(ctx, d.epCreds(addr))
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var errs []string
	owner, _, _ := strings.Cut(addr, ".")
	c := d.driver(ctx, t)
	nc, err := nats.Connect(d.url, append(append([]nats.Option{}, natsauth.TLSOptions(c.cfg.TLSCA, "", "")...),
		natsauth.UserCredentialBytes(raw), nats.Name("policye2e-"+instanceOf(addr)),
		nats.CustomInboxPrefix("_INBOX."+owner+"."+strings.ReplaceAll(addr, ".", "_")), nats.NoReconnect(), nats.Timeout(10*time.Second),
		nats.ErrorHandler(func(_ *nats.Conn, _ *nats.Subscription, err error) {
			mu.Lock()
			errs = append(errs, err.Error())
			mu.Unlock()
		}))...)
	if err != nil {
		t.Fatalf("connect as %s: %v", addr, err)
	}
	t.Cleanup(nc.Close)
	return nc, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), errs...)
	}
}

// statusOpen asks addr's status endpoint as from and waits for its heartbeat. It returns whether each worked and the
// permission errors the server sent.
func (d *deployment) statusOpen(ctx context.Context, t *testing.T, from, to string, hbWait time.Duration) (statusOK, hbOK bool, violations []string) {
	t.Helper()
	nc, errs := d.natsAs(ctx, t, from)
	hbSub, err := nc.SubscribeSync(listset.Subject(listset.Heartbeat, to))
	if err != nil {
		t.Fatal(err)
	}
	if err := nc.Flush(); err != nil {
		t.Fatal(err)
	}
	if m, err := nc.Request(listset.Subject(listset.Status, to), nil, 5*time.Second); err == nil && len(m.Data) > 0 {
		statusOK = true
	}
	if m, err := hbSub.NextMsg(hbWait); err == nil && len(m.Data) > 0 {
		hbOK = true
	}
	return statusOK, hbOK, errs()
}

// Status and heartbeat stay open under a policy; a deny rule closes them (REQ-006). The policy allows only dev -> dev
// mail and prompt, so design -> deploy mail is closed while its status and heartbeat are open.
func TestE2EStatusHeartbeatOpenUnlessDenied(t *testing.T) {
	record(t)
	d := sharedDeployment(t)
	ctx := ctxT(t)
	d.startServe(ctx, t, deploy)
	d.ensure(ctx, t, devToDev(), nil)
	d.waitOnline(ctx, t, deploy)

	// 35 s covers the 30 s heartbeat interval of mash serve
	hbWait := 40 * time.Second
	t.Run("open under a policy", func(t *testing.T) {
		d.expectMailRefused(ctx, t, design, deploy)
		st, hb, viol := d.statusOpen(ctx, t, design, deploy, hbWait)
		if !st || !hb || len(viol) > 0 {
			t.Fatalf("under a policy that does not deny them: status answered %v, heartbeat seen %v, permission errors %v", st, hb, viol)
		}
		step(t, "design -> deploy: mail is closed, but design gets deploy's status answer and sees its heartbeat")
	})
	t.Run("a deny rule closes them", func(t *testing.T) {
		rules := append(devToDev(), rule("dev", "ops", "deny", listset.Status, listset.Heartbeat))
		d.ensure(ctx, t, rules, nil)
		st, hb, viol := d.statusOpen(ctx, t, design, deploy, 5*time.Second)
		if st {
			t.Errorf("design still got a status answer from deploy after a deny rule")
		}
		if hb {
			t.Errorf("design still saw deploy's heartbeat after a deny rule")
		}
		var pubV, subV bool
		for _, v := range viol {
			pubV = pubV || (strings.Contains(v, "Publish") && strings.Contains(v, "agents.status.acme.ops.deploy"))
			subV = subV || (strings.Contains(v, "Subscription") && strings.Contains(v, "agents.hb.acme.ops.deploy"))
		}
		if !pubV || !subV {
			t.Errorf("the server did not report both permission violations (publish status %v, subscribe heartbeat %v): %v", pubV, subV, viol)
		} else {
			step(t, "after the deny rule the server refuses design's status request and heartbeat subscription for deploy: %v", viol)
		}
		// the deny is for the pair's verbs only: dev -> dev status is still open
		if st, _, viol := d.statusOpen(ctx, t, design, build, time.Second); !st || len(viol) > 0 {
			t.Errorf("dev -> dev status closed too: answered %v, errors %v", st, viol)
		}
	})
}

// A deny beats an allow of the same pair (REQ-003).
func TestE2EDenyBeatsAllow(t *testing.T) {
	record(t)
	d := sharedDeployment(t)
	ctx := ctxT(t)
	t.Run("a deny rule beats an allow rule", func(t *testing.T) {
		d.ensure(ctx, t, []listset.FileRule{
			rule("dev", "ops", "", listset.Mail, listset.Prompt),
			rule("dev", "ops", "deny", listset.Mail),
		}, nil)
		d.expectMailRefused(ctx, t, design, deploy) // the same pair, denied for mail
		d.expectPrompt(ctx, t, design, deploy)      // the allow stands where nothing denies it
	})
	t.Run("a deny exception beats an allow rule", func(t *testing.T) {
		d.ensure(ctx, t, devToDev(), []listset.FileException{{From: design, To: build, Effect: listset.ExceptionDeny}})
		d.expectMailRefused(ctx, t, design, build)
		d.expectMail(ctx, t, build, design) // the other direction is untouched
	})
}
