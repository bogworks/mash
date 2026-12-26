package main

import (
	"encoding/json"
	"errors"
	"github.com/bogworks/mash/internal/config"
	"github.com/bogworks/mash/internal/natsauth"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/nats-io/jwt/v2"
	"github.com/nats-io/nkeys"
)

// writeForeignCreds writes a creds file for a user signed by an account key the test server does not know: the server
// answers and refuses it. issuerAccount, when given, is the account the user claims to belong to.
func writeForeignCreds(t *testing.T, path string, issuerAccount ...string) {
	t.Helper()
	if err := os.Chmod(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	akp, _ := nkeys.CreateAccount()
	ukp, _ := nkeys.CreateUser()
	upub, _ := ukp.PublicKey()
	claims := jwt.NewUserClaims(upub)
	if len(issuerAccount) > 0 {
		claims.IssuerAccount = issuerAccount[0]
	}
	tok, err := claims.Encode(akp)
	if err != nil {
		t.Fatal(err)
	}
	seed, _ := ukp.Seed()
	creds, err := jwt.FormatUserConfig(tok, seed)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, creds, 0o600); err != nil {
		t.Fatal(err)
	}
}

// A server that does not answer reads the same in every mashctl verb: `error: the server at <url> did not answer`
// and `hint: mashctl doctor` on stderr, exit 1. status keeps its verdict line on stdout and, as the rule "Where a hint
// is printed" says, its hint on stderr; doctor's server row has the same words.
const downURL = "tls://127.0.0.1:1" // nothing listens on port 1

func downEnv(t *testing.T) *fleetEnv {
	t.Helper()
	h := newFleetEnv(t)
	h.env["MASH_SERVER"] = downURL
	delete(h.env, "MASH_DANGEROUSLY_SKIP_NATS_ENCRYPTION")
	return h
}

// specNextText is the text of the x-output or x-output-next case of the command at path ("status", "doctor", "endpoint list") in
// spec/mashctl.json, with the specification's address replaced by the one the test uses.
func specNextText(t *testing.T, path, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "spec", "mashctl.json"))
	if err != nil {
		t.Fatal(err)
	}
	var m struct{ Command confCmd }
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	var found string
	confWalk(m.Command, func(p string, c confCmd) {
		if p != path {
			return
		}
		for _, md := range c.Metadata {
			// a case is in x-output-next until the release marker moves it to x-output
			if md.Name != "x-output-next" && md.Name != "x-output" {
				continue
			}
			var cases []struct{ Case, Text string }
			if err := json.Unmarshal(md.Value, &cases); err != nil {
				t.Fatal(err)
			}
			for _, cs := range cases {
				if cs.Case == name {
					found = cs.Text
				}
			}
		}
	})
	if found == "" {
		t.Fatalf("no x-output or x-output-next case %q on %q", name, path)
	}
	return strings.ReplaceAll(found, "tls://localhost:4222", downURL)
}

func TestServerDownEndpointList(t *testing.T) {
	h := downEnv(t)
	want := specNextText(t, "endpoint list", "Cannot reach the server") + "\n"
	for _, args := range [][]string{{"endpoint", "list"}, {"endpoint", "show", "acme.demo.bob"}, {"endpoint", "suspend", "acme.demo.bob"}} {
		out, errb, code := h.run(args...)
		if code != 1 || out != "" || errb != want {
			t.Errorf("%v: %d %q %q, want stderr %q", args, code, out, errb, want)
		}
	}
	out, errb, code := h.run("endpoint", "list", "--json")
	var j struct{ Error, Hint string }
	if err := json.Unmarshal([]byte(out), &j); err != nil || code != 1 || errb != "" ||
		j.Error != "the server at "+downURL+" did not answer" || j.Hint != "mashctl doctor" {
		t.Errorf("--json: %d %v %q %q", code, err, out, errb)
	}
}

func TestServerDownPasswordIsMasked(t *testing.T) {
	h := downEnv(t)
	h.env["MASH_SERVER"] = "tls://bob:hunter2@127.0.0.1:1"
	out, errb, code := h.run("endpoint", "list")
	if code != 1 || strings.Contains(out+errb, "hunter2") || !strings.HasPrefix(errb, "error: the server at tls://") {
		t.Fatalf("%d %q %q", code, out, errb)
	}
	out, errb, code = h.run("endpoint", "list", "--json")
	if code != 1 || strings.Contains(out+errb, "hunter2") || !strings.Contains(out, `"error":"the server at tls://`) {
		t.Fatalf("--json: %d %q %q", code, out, errb)
	}
}

func TestServerDownDoctor(t *testing.T) {
	h := downEnv(t)
	want := specNextText(t, "doctor", "Server not answering")
	out, errb, code := h.run("doctor")
	// no command of ours starts a server: the row has no hint (ADR 0168)
	if code != 1 || strings.TrimRight(out, "\n") != want {
		t.Fatalf("%d %q %q, want %q", code, out, errb, want)
	}
	if errb != "" {
		t.Errorf("doctor wrote %q on stderr: want no hint", errb)
	}
}

func TestServerDownStatus(t *testing.T) {
	h := downEnv(t)
	out, errb, code := h.run("status")
	if want := downURL + ": not ok: the server did not answer\n"; code != 1 || out != want || errb != "hint: mashctl doctor\n" {
		t.Fatalf("status: %d %q %q", code, out, errb)
	}
}

// A creds file that cannot be read is said by its path, on one line, not by the operating system's words.
func TestServerDownUnreadableCreds(t *testing.T) {
	h := downEnv(t)
	missing := filepath.Join(t.TempDir(), "gone")
	h.env["MASH_ADMIN_CREDS"] = missing
	want := specNextText(t, "status", "The creds file cannot be read")
	want = strings.ReplaceAll(want, "tls://localhost:4222", downURL)
	want = strings.ReplaceAll(want, "/nonexistent", missing)
	out, errb, code := h.run("status")
	if got := unfold(strings.TrimRight(out, "\n") + "\n" + strings.TrimRight(errb, "\n")); code != 1 || got != want {
		t.Fatalf("status: %d %q %q, want %q", code, out, errb, want)
	}
	_, errb, code = h.run("endpoint", "list")
	if code != 1 || unfold(errb) != "error: cannot read "+missing+"\nhint: mashctl doctor\n" {
		t.Fatalf("endpoint list: %d %q", code, errb)
	}
}

// Every new line fits 80 columns: the texts of the spec cases and the lines printed for the cases above.
func TestServerDownLinesFit80Columns(t *testing.T) {
	rawStderr = true
	t.Cleanup(func() { rawStderr = false })
	h := downEnv(t)
	var all []string
	for _, c := range [][2]string{{"status", "The creds file cannot be read"}, {"doctor", "Server not answering"}, {"endpoint list", "Cannot reach the server"}} {
		all = append(all, specNextText(t, c[0], c[1]))
	}
	for _, args := range [][]string{{"status"}, {"doctor"}, {"endpoint", "list"}, {"endpoint", "show", "acme.demo.bob"}} {
		out, errb, _ := h.run(args...)
		all = append(all, out, errb)
	}
	missing := filepath.Join(t.TempDir(), "gone")
	h.env["MASH_ADMIN_CREDS"] = missing
	for _, args := range [][]string{{"status"}, {"endpoint", "list"}} {
		out, errb, _ := h.run(args...)
		all = append(all, out, errb)
	}
	for _, s := range all {
		for _, l := range strings.Split(s, "\n") {
			// a temporary path on a line of its own stays whole, however long it is
			if n := utf8.RuneCountInString(l); n > 80 && strings.TrimSpace(l) != missing {
				t.Errorf("%d columns: %q", n, l)
			}
		}
	}
}

// A server that accepts the connection and closes it at once is silent too: the end of file is not a refusal.
func TestServerDownListenerThatCloses(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			c.Close()
		}
	}()
	h := downEnv(t)
	url := "tls://" + ln.Addr().String()
	h.env["MASH_SERVER"] = url
	want := "error: the server at " + url + " did not answer\nhint: mashctl doctor\n"
	if out, errb, code := h.run("endpoint", "list"); code != 1 || out != "" || errb != want {
		t.Errorf("endpoint list: %d %q %q, want %q", code, out, errb, want)
	}
	if out, _, code := h.run("status"); code != 1 || out != url+": not ok: the server did not answer\n" {
		t.Errorf("status: %d %q", code, out)
	}
	if out, _, code := h.run("doctor"); code != 1 || !strings.Contains(out, "FAIL  the server at "+url+" did not answer") {
		t.Errorf("doctor: %d %q", code, out)
	}
}

// A server that answered and refused the credentials says so in the same words in every verb.
func TestServerRefusedCredentials(t *testing.T) {
	h := newFleetEnv(t)
	foreign := filepath.Join(t.TempDir(), "foreign.creds")
	writeForeignCreds(t, foreign, h.accountPub())
	h.env["MASH_ADMIN_CREDS"] = foreign
	want := "error: the server refused the admin credentials\nhint: mashctl doctor\n"
	for _, args := range [][]string{{"endpoint", "list"}, {"endpoint", "show", "acme.demo.bob"}, {"endpoint", "create", "acme.demo.bob"}} {
		out, errb, code := h.run(args...)
		if code != 1 || out != "" || !strings.HasPrefix(errb, want[:strings.Index(want, "\n")]) || !strings.HasSuffix(errb, "hint: mashctl doctor\n") || strings.Contains(strings.ToLower(errb), "violation") {
			t.Errorf("%v: %d %q %q", args, code, out, errb)
		}
	}
	if out, errb, code := h.run("endpoint", "list"); code != 1 || out != "" || errb != want {
		t.Errorf("endpoint list: %d %q %q", code, out, errb)
	}
	out, errb, code := h.run("endpoint", "list", "--json")
	var j struct{ Error, Hint string }
	if err := json.Unmarshal([]byte(out), &j); err != nil || code != 1 || errb != "" || j.Error != "the server refused the admin credentials" || j.Hint != "mashctl doctor" {
		t.Errorf("--json: %d %v %q %q", code, err, out, errb)
	}
	if out, _, code := h.run("status"); code != 1 || !strings.HasSuffix(out, ": not ok: the server refused the admin credentials\n") {
		t.Errorf("status: %d %q", code, out)
	}
	if out, _, code := h.run("doctor"); code != 1 || !strings.Contains(out, "sign-in    FAIL  the server refused the admin credentials\n") {
		t.Errorf("doctor: %d %q", code, out)
	}
}

// A creds file that cannot be read carries the hint of status in the endpoint verbs, in text and in JSON.
func TestServerDownUnreadableCredsHint(t *testing.T) {
	h := downEnv(t)
	missing := filepath.Join(t.TempDir(), "gone")
	h.env["MASH_ADMIN_CREDS"] = missing
	for _, args := range [][]string{{"endpoint", "list"}, {"endpoint", "show", "acme.demo.bob"}, {"endpoint", "create", "acme.demo.bob"}, {"endpoint", "reissue", "acme.demo.bob"}, {"endpoint", "renew", "acme.demo.bob"}} {
		out, errb, code := h.run(args...)
		if code != 1 || out != "" || !strings.HasPrefix(errb, "error: cannot read "+missing) || !strings.HasSuffix(errb, "\nhint: mashctl doctor\n") {
			t.Errorf("%v: %d %q %q", args, code, out, errb)
		}
	}
	out, errb, code := h.run("endpoint", "list", "--json")
	var j struct{ Error, Hint string }
	if err := json.Unmarshal([]byte(out), &j); err != nil || code != 1 || errb != "" || j.Error != "cannot read "+missing || j.Hint != "mashctl doctor" {
		t.Errorf("--json: %d %v %q %q", code, err, out, errb)
	}
}

// With several servers listed and none answering, the sentence says so; one server reads as before.
func TestServerDownSeveralServers(t *testing.T) {
	h := downEnv(t)
	list := "tls://127.0.0.1:1,tls://127.0.0.1:2"
	h.env["MASH_SERVER"] = list
	out, errb, code := h.run("endpoint", "list")
	if want := "error: no server in " + list + " answered\nhint: mashctl doctor\n"; code != 1 || out != "" || errb != want {
		t.Errorf("%d %q %q, want %q", code, out, errb, want)
	}
	h.env["MASH_SERVER"] = "tls://127.0.0.1:1"
	if _, errb, _ := h.run("endpoint", "list"); errb != "error: the server at tls://127.0.0.1:1 did not answer\nhint: mashctl doctor\n" {
		t.Errorf("one server: %q", errb)
	}
}

// downLast is server with nine that are down after it: the client tries them in random order, so nine times in ten one
// that is down is the last, whose error alone the client reports.
func downLast(server string) []string {
	return append([]string{server}, slices.Repeat([]string{"nats://127.0.0.1:1"}, 9)...)
}

// One server of the list refuses the credentials and the others are down: the refusal is said.
func TestServerRefusedWithAnotherDown(t *testing.T) {
	h := newFleetEnv(t)
	foreign := filepath.Join(t.TempDir(), "foreign.creds")
	writeForeignCreds(t, foreign, h.accountPub())
	raw, err := os.ReadFile(foreign)
	if err != nil {
		t.Fatal(err)
	}
	h.env["MASH_ADMIN_CREDS"] = foreign
	h.env["MASH_SERVER"] = strings.Join(downLast(h.env["MASH_SERVER"]), ",")
	env := func(k string) string { return h.env[k] }
	want := "error: the server refused the admin credentials\nhint: mashctl doctor\n"
	for range 4 { // each connection meets a down server last with near certainty
		if out, errb, code := h.run("endpoint", "list"); code != 1 || out != "" || errb != want {
			t.Fatalf("endpoint list: %d %q %q, want %q", code, out, errb, want)
		}
		cfg := config.Config{URL: h.env["MASH_SERVER"], SysCreds: foreign, SkipEncryption: true}
		if err := connectAdmin(cfg, cfg.URL, raw); !natsauth.Refused(err) && !errors.As(err, new(*natsauth.ServerRefusedError)) {
			t.Fatalf("init's admin connection: %v, want the refusal", err)
		}
		if _, err := connectSys(cfg, "", env); err == nil || !strings.Contains(err.Error(), "Authorization Violation") {
			t.Fatalf("system credentials: %v, want the refusal", err)
		}
	}
}

// A long address or a long list never passes 80 columns in doctor, status or an endpoint verb.
func TestServerDownLongListFits80Columns(t *testing.T) {
	rawStderr = true // the helper unfolds stderr unless told not to
	t.Cleanup(func() { rawStderr = false })
	h := downEnv(t)
	// a long address that needs no name lookup: the loopback address written out in full
	host := "[0000:0000:0000:0000:0000:ffff:127.0.0.1]"
	one := "tls://" + host + ":1"
	for _, url := range []string{one, one + ",tls://" + host + ":2," + "tls://" + host + ":3"} {
		h.env["MASH_SERVER"] = url
		// what may stay whole: the address or the list alone on its line, or the address a status row starts with
		whole := map[string]bool{url: true}
		for _, s := range strings.Split(url, ",") {
			whole[s], whole[s+":"] = true, true
		}
		for _, args := range [][]string{{"doctor"}, {"status"}, {"endpoint", "list"}} {
			out, errb, code := h.run(args...)
			if said := unfold(out + errb); code != 1 || !strings.Contains(said, "did not answer") && !strings.Contains(said, "answered") {
				t.Errorf("%v: %d %q %q: want the failure", args, code, out, errb)
			}
			for _, l := range strings.Split(out+errb, "\n") {
				if n := utf8.RuneCountInString(l); n > 80 && !whole[strings.TrimSpace(l)] {
					t.Errorf("%v: %d columns: %q", args, n, l)
				}
			}
		}
	}
}

// init says what every other verb says: a list none of which answers is named whole, and admin credentials that cannot
// be read or are refused have the same sentence and hint.
func TestInitServerFailWords(t *testing.T) {
	e := newApplyEnv(t)
	a := newIniter(t, e)
	good := a.vals["servers"]
	a.vals["servers"] = []string{"nats://127.0.0.1:1", "nats://127.0.0.1:2"}
	want := "error: no server in nats://127.0.0.1:1,nats://127.0.0.1:2 answered\nhint: mashctl doctor\n"
	if out, errb, code := a.init(); code != 1 || out != "" || unfold(errb) != want {
		t.Errorf("several servers: %d %q %q, want %q", code, out, errb, want)
	}
	a.vals["servers"] = good

	for _, key := range []string{"admin_creds", "system_creds"} {
		saved, missing := a.vals[key], filepath.Join(t.TempDir(), "gone")
		a.vals[key] = missing
		want = "error: cannot read " + missing + "\nhint: mashctl doctor\n"
		if out, errb, code := a.init(); code != 1 || out != "" || unfold(errb) != want {
			t.Errorf("unreadable %s: %d %q %q, want %q", key, code, out, errb, want)
		}
		a.vals[key] = saved
	}

	// a user that names this account and is signed by a key the account does not list: the server refuses it
	seed, err := os.ReadFile(a.acSeed)
	if err != nil {
		t.Fatal(err)
	}
	account, err := nkeys.ParseDecoratedNKey(seed)
	if err != nil {
		t.Fatal(err)
	}
	accountPub, err := account.PublicKey()
	if err != nil {
		t.Fatal(err)
	}
	refused := filepath.Join(t.TempDir(), "refused.creds")
	writeForeignCreds(t, refused, accountPub)
	a.vals["admin_creds"] = refused
	want = "error: the server refused the admin credentials; nothing was changed\nhint: mashctl doctor\n"
	if out, errb, code := a.init(); code != 1 || out != "" || unfold(errb) != want {
		t.Errorf("refused: %d %q %q, want %q", code, out, errb, want)
	}
}

// init with one server of the list up and the others down: every connection it makes gets the answer of the one that is
// up. The first signs in without credentials and must be refused; the next two use the system and the admin credentials.
func TestInitWithOtherServersDown(t *testing.T) {
	e := newApplyEnv(t)
	a := newIniter(t, e)
	refused := filepath.Join(t.TempDir(), "refused.creds")
	writeForeignCreds(t, refused)
	a.vals["servers"] = downLast(a.vals["servers"].([]string)[0])
	good := a.vals["system_creds"]
	for range 4 {
		a.vals["system_creds"] = refused
		if out, errb, code := a.init("--dry-run"); code != 1 || out != "" || !strings.Contains(unfold(errb), "with the system creds: nats: Authorization Violation") {
			t.Fatalf("refused system credentials: %d %q %q", code, out, errb)
		}
		a.vals["system_creds"] = good
		if out, errb, code := a.init("--dry-run"); code != 0 {
			t.Fatalf("one server up: %d %q %q", code, out, errb)
		}
	}
}

// renew says an unanswering server as create does, with the hint.
func TestServerDownRenew(t *testing.T) {
	h := downEnv(t)
	want := "error: the server at " + downURL + " did not answer; nothing was changed\nhint: mashctl doctor\n"
	if out, errb, code := h.run("endpoint", "renew", "acme.demo.bob"); code != 1 || out != "" || unfold(errb) != want {
		t.Errorf("%d %q %q, want %q", code, out, errb, want)
	}
}

// Unreadable system credentials read as unreadable admin credentials do.
func TestRenewUnreadableSystemCreds(t *testing.T) {
	w := newConfWorld(t, true)
	w.do("endpoint", "create", "acme.demo.bob")
	env := func(k string) string { return w.a.env[k] }
	cfg, err := loadCtlConfig(env, config.LookupFromFunc(env), true)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(cfg.SysCreds); err != nil {
		t.Fatal(err)
	}
	want := "error: cannot read " + cfg.SysCreds + "; nothing was changed\nhint: mashctl doctor\n"
	r := w.run("endpoint", "renew", "acme.demo.bob")
	// the line that names the server renew writes to comes first
	if r.code != 1 || r.out != "" || !strings.HasSuffix(unfold(r.errs), want) {
		t.Errorf("%d %q %q, want %q", r.code, r.out, r.errs, want)
	}
}

// The check whether a supplied key is revoked needs the system credentials: when they cannot be read, create and
// reissue say so as renew does.
func TestPublicKeyUnreadableSystemCreds(t *testing.T) {
	w := newConfWorld(t, true)
	w.do("endpoint", "create", "acme.demo.bob")
	env := func(k string) string { return w.a.env[k] }
	cfg, err := loadCtlConfig(env, config.LookupFromFunc(env), true)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(cfg.SysCreds); err != nil {
		t.Fatal(err)
	}
	ukp, _ := nkeys.CreateUser()
	upub, _ := ukp.PublicKey()
	pub, join := filepath.Join(t.TempDir(), "k.pub"), filepath.Join(t.TempDir(), "k.join")
	if err := os.WriteFile(pub, []byte(upub+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	want := "error: cannot read " + cfg.SysCreds + "; nothing was changed\nhint: mashctl doctor\n"
	for _, args := range [][]string{{"create", "acme.demo.alice"}, {"reissue", "acme.demo.bob"}} {
		r := w.run("endpoint", args[0], args[1], "--public-key", pub, "--out", join)
		if r.code != 1 || r.out != "" || !strings.HasSuffix(unfold(r.errs), want) {
			t.Errorf("%s: %d %q %q, want %q", args[0], r.code, r.out, r.errs, want)
		}
	}
}

// A server that refuses the admin credentials on init's later connections says so in the words of every verb.
func TestInitAdminConnectionRefused(t *testing.T) {
	h := newFleetEnv(t)
	foreign := filepath.Join(t.TempDir(), "foreign.creds")
	writeForeignCreds(t, foreign)
	raw, err := os.ReadFile(foreign)
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.Config{SkipEncryption: true}
	_, err = askJetStream(cfg, h.env["MASH_SERVER"], raw, 0)
	if fail := serverFailErr(err); fail == nil || fail.Error() != "the server refused the admin credentials" {
		t.Errorf("askJetStream: %v", err)
	}
}

// A server that stops answering during init, after its first checks, is said as everywhere else.
func TestInitAdminConnectionSilent(t *testing.T) {
	e := newApplyEnv(t)
	a := newIniter(t, e)
	raw, err := os.ReadFile(a.vals["admin_creds"].(string))
	if err != nil {
		t.Fatal(err)
	}
	_, err = askJetStream(config.Config{}, downURL, raw, 0)
	if !errors.As(err, new(*natsauth.ServerSilentError)) {
		t.Errorf("askJetStream: %v", err)
	}
	if err := connectAdmin(config.Config{}, downURL, raw); !errors.As(err, new(*natsauth.ServerSilentError)) {
		t.Errorf("connectAdmin: %v", err)
	}
}
