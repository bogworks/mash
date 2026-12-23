//go:build policy

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nats-io/jwt/v2"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/nats-io/nkeys"

	"github.com/bogworks/mash/internal/config"
	"github.com/bogworks/mash/internal/listset"
	"github.com/bogworks/mash/internal/policyapply"
	"github.com/bogworks/mash/internal/store"
	"github.com/bogworks/mash/internal/testenv"
)

const showBucketPattern = "show_{owner}_policy"

// showEnv is a server with the policy bucket made, as operations makes it, the switch on, and a ledger to write the
// state a policy apply would leave. Nothing here applies a policy: show only reads.
type showEnv struct {
	*fleetEnv
	ledger *policyapply.KVLedger
	// what the last state() wrote, for the account JWTs the fake servers hold
	inForce, pending uint64
	comp             *listset.Compiled
	gens             map[string]*uint64
	jwts             map[uint64]string
	inForceRevs      int                      // revocations in the in-force account JWT
	noInForceJWT     bool                     // state() commits the generation in force without its JWT
	incomplete       bool                     // the next answering servers are not an authoritative set
	inForceEdit      func(*jwt.AccountClaims) // applied to the JWT state() commits for the generation in force
}

type showServer struct {
	name string
	gen  *uint64
}

func gp(n uint64) *uint64 { return &n }

func newShowEnv(t *testing.T, makeBucket bool) *showEnv {
	t.Helper()
	h := newFleetEnv(t)
	h.env["MASH_FEATURES"] = "policy"
	h.env[policyapply.PolicyBucketEnv] = showBucketPattern
	s := &showEnv{fleetEnv: h}
	if _, _, err := h.keys().InitOperator(); err != nil { // apply needs the operator key (REQ-013)
		t.Fatal(err)
	}
	if !makeBucket {
		return s
	}
	js, err := jetstream.New(h.e.Conn(t, h.e.AdminCreds))
	if err != nil {
		t.Fatal(err)
	}
	name, err := policyapply.PolicyBucket(showBucketPattern, testenv.Owner)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := js.CreateKeyValue(context.Background(), jetstream.KeyValueConfig{Bucket: name, History: 8}); err != nil {
		t.Fatal(err)
	}
	s.ledger, err = policyapply.NewKVLedger(context.Background(), js, h.e.Account, policyapply.KVLedgerOptions{Bucket: name})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// showJWT is an account JWT whose scoped signing keys carry the endpoint templates of c, as a server applies it. A
// tag other than "" adds one line to every template, so the JWT is another generation's.
func showJWT(t *testing.T, c *listset.Compiled, tag string) string {
	t.Helper()
	return showJWTRevs(t, c, tag, 0)
}

// showJWTRevs is showJWT with revs revocation entries in the account claims.
func showJWTRevs(t *testing.T, c *listset.Compiled, tag string, revs int) string {
	t.Helper()
	acct, _ := nkeys.CreateAccount()
	pub, _ := acct.PublicKey()
	claims := jwt.NewAccountClaims(pub)
	claims.Revocations = jwt.RevocationList{}
	for i := 0; i < revs; i++ {
		k, _ := nkeys.CreateUser()
		kp, _ := k.PublicKey()
		claims.Revocations.Revoke(kp, time.Now())
	}
	for _, tpl := range c.Endpoints {
		sk, _ := nkeys.CreateAccount()
		sc := jwt.NewUserScope()
		sc.Key, _ = sk.PublicKey()
		sc.Role = tpl.Sender
		sc.Template.Permissions = tpl.Permissions
		if tag != "" {
			sc.Template.Permissions.Pub.Allow = append(append(jwt.StringList{}, tpl.Permissions.Pub.Allow...), "x."+tag)
		}
		claims.SigningKeys.AddScopedSigner(sc)
	}
	tok, err := claims.Encode(acct)
	if err != nil {
		t.Fatal(err)
	}
	showAcctKeys.Store(tok, acct)
	return tok
}

// showAcctKeys remembers the account key that signed each showJWT token, so a test can re-sign it after a change.
var showAcctKeys sync.Map

// showResigned is tok with edit applied to its claims, re-signed by the account key that signed it, as the apply gate
// re-signs the account JWT when it adds a probe revocation. Encode recomputes the claims ID.
func showResigned(t *testing.T, tok string, edit func(*jwt.AccountClaims)) string {
	t.Helper()
	kp, ok := showAcctKeys.Load(tok)
	if !ok {
		t.Fatal("fixture: no account key for the token")
	}
	claims, err := jwt.DecodeAccountClaims(tok)
	if err != nil {
		t.Fatal(err)
	}
	edit(claims)
	out, err := claims.Encode(kp.(nkeys.KeyPair))
	if err != nil {
		t.Fatal(err)
	}
	showAcctKeys.Store(out, kp)
	return out
}

// showRevoke adds one revocation of a fresh user key.
func showRevoke(claims *jwt.AccountClaims) {
	gone, _ := nkeys.CreateUser()
	pub, _ := gone.PublicKey()
	if claims.Revocations == nil {
		claims.Revocations = jwt.RevocationList{}
	}
	claims.Revocations.Revoke(pub, time.Unix(1700000000, 0))
}

// showSetServerJWTs makes the system account answer for nats1 and nats2, each holding the given token.
func (s *showEnv) showSetServerJWTs(toks map[string]string) {
	s.t.Helper()
	s.answeringServers(fakeServer{"id-nats1", "nats1", nil}, fakeServer{"id-nats2", "nats2", nil})
	recs, _ := policyServersAnswering(context.Background(), config.Config{}, nil, "")
	for i := range recs.Servers {
		recs.Servers[i].JWT = toks[recs.Servers[i].Name]
	}
	policyServersAnswering = func(context.Context, config.Config, func(string) string, string) (policyServerRecords, error) {
		return recs, nil
	}
}

// jwtFor is the account JWT a server at generation gen applies: the generation in force as the ledger holds it, the
// pending one as pushed (and stored with the pending record), any other one a record the ledger knows nothing of.
func (s *showEnv) jwtFor(gen uint64) string {
	s.t.Helper()
	if j, ok := s.jwts[gen]; ok {
		return j
	}
	tag := fmt.Sprintf("old%d", gen)
	switch gen {
	case s.inForce:
		tag = ""
	case s.pending:
		tag = "pending"
	}
	revs := 0
	if gen == s.inForce {
		revs = s.inForceRevs
	}
	j := showJWTRevs(s.t, s.comp, tag, revs)
	if gen == s.inForce && s.inForceEdit != nil {
		j = showResigned(s.t, j, s.inForceEdit)
	}
	if s.jwts == nil {
		s.jwts = map[uint64]string{}
	}
	s.jwts[gen] = j
	return j
}

// answering makes the system account answer for exactly these servers, each holding the account record of the
// generation the last status recorded for it (none: it answers without a record).
func (s *showEnv) answering(names ...string) {
	s.t.Helper()
	s.answeringAt(nil, names...)
}

// answeringAt is answering with the generation of some servers set, whatever the status says. A server's ID is "id-"
// and its name.
func (s *showEnv) answeringAt(at map[string]*uint64, names ...string) {
	s.t.Helper()
	var list []fakeServer
	for _, n := range names {
		g, ok := at[n]
		if !ok {
			g = s.gens[n]
		}
		list = append(list, fakeServer{id: "id-" + n, name: n, gen: g})
	}
	s.answeringServers(list...)
}

// fakeServer is a server that answers the probe: its ID, its name, and the generation of the record it applies (nil:
// it answers without a record).
type fakeServer struct {
	id, name string
	gen      *uint64
}

func (s *showEnv) answeringServers(list ...fakeServer) {
	s.t.Helper()
	recs := policyServerRecords{Complete: !s.incomplete}
	for _, f := range list {
		sv := policyServer{ID: f.id, Name: f.name}
		if f.gen != nil {
			sv.JWT = s.jwtFor(*f.gen)
		}
		recs.Servers = append(recs.Servers, sv)
	}
	old := policyServersAnswering
	s.t.Cleanup(func() { policyServersAnswering = old })
	policyServersAnswering = func(context.Context, config.Config, func(string) string, string) (policyServerRecords, error) {
		return recs, nil
	}
}

func notAsked(t *testing.T) {
	t.Helper()
	old := policyServersAnswering
	t.Cleanup(func() { policyServersAnswering = old })
	policyServersAnswering = func(context.Context, config.Config, func(string) string, string) (policyServerRecords, error) {
		return policyServerRecords{}, errors.New("no system account credentials")
	}
}

const showEndpoints = "o.ops.alice o.ops.dave o.dev.bob o.dev.carol o.qa.frank"

// groupFile is the file of section 3b, for owner o: ops mails and prompts dev, alice may not mail or prompt carol.
func showGroupFile() listset.GroupFile {
	return listset.GroupFile{
		Schema: listset.GroupsSchema, Owner: testenv.Owner,
		Rules:      []listset.FileRule{{Verbs: []listset.Verb{listset.Mail, listset.Prompt}, From: "ops", To: "dev"}},
		Exceptions: []listset.FileException{{From: "o.ops.alice", To: "o.dev.carol", Effect: listset.ExceptionDeny}},
	}
}

// state writes generation inForce as the committed one (0: none), the pending generation (0: none) and the status a
// run left, with these servers.
func (s *showEnv) state(inForce, pending uint64, st policyapply.State, servers ...showServer) {
	s.t.Helper()
	s.stateOf(showGroupFile(), strings.Fields(showEndpoints), inForce, pending, st, servers...)
}

func (s *showEnv) stateOf(gf listset.GroupFile, endpoints []string, inForce, pending uint64, st policyapply.State, servers ...showServer) {
	s.t.Helper()
	ctx := context.Background()
	s.inForce, s.pending, s.gens, s.jwts = inForce, pending, map[string]*uint64{}, nil
	base, err := listset.Lower(gf, endpoints)
	if err != nil {
		s.t.Fatal(err)
	}
	if s.comp, err = listset.Compile(base); err != nil {
		s.t.Fatal(err)
	}
	for _, sv := range servers {
		s.gens[sv.name] = sv.gen
	}
	unlock, err := s.ledger.Lock(ctx) // writes are fenced by the run lease
	if err != nil {
		s.t.Fatal(err)
	}
	defer unlock()
	if inForce > 0 {
		ls, err := listset.Lower(gf, endpoints)
		if err != nil {
			s.t.Fatal(err)
		}
		rec := listset.Record{Generation: inForce, Received: listset.Digest{1}, Content: listset.Digest{2}, Signed: listset.Digest{3}}
		d := policyapply.InForceDetail{ListSet: &ls}
		if !s.noInForceJWT {
			d.JWT = s.jwtFor(inForce)
		}
		if err := s.ledger.CompareAndCommitDetail(0, rec, d); err != nil {
			s.t.Fatal(err)
		}
	}
	if pending > 0 {
		if err := s.ledger.SetPendingJWT(listset.Record{Generation: pending, Received: listset.Digest{4}, Content: listset.Digest{5}, Signed: listset.Digest{6}}, s.jwtFor(pending)); err != nil {
			s.t.Fatal(err)
		}
	}
	status := policyapply.Status{Generation: max(inForce, pending), State: st, InForce: st == policyapply.StateApplied, UpdatedAt: time.Now().UTC().Format(time.RFC3339)}
	for _, sv := range servers {
		status.Servers = append(status.Servers, policyapply.ServerGeneration{Server: sv.name, Generation: sv.gen})
	}
	if len(servers) > 0 || st != "" {
		if err := s.ledger.WriteStatus(ctx, status); err != nil {
			s.t.Fatal(err)
		}
	}
}

func longestLine(s string) int {
	n := 0
	for _, l := range strings.Split(s, "\n") {
		n = max(n, len(l))
	}
	return n
}

var showTableRow = regexp.MustCompile(`(?m)^  (\S+)  (generation \d+|unreachable.*)`)

func TestShowHeadlineAgreesWithTable(t *testing.T) {
	s := newShowEnv(t, true)
	s.state(2, 0, policyapply.StateApplied, showServer{"nats1", gp(2)}, showServer{"nats2", gp(2)})
	s.answering("nats1", "nats2")
	out, errb, code := s.run("policy", "show")
	if code != 0 {
		t.Fatalf("exit %d\n%s\n%s", code, out, errb)
	}
	if !strings.HasPrefix(out, "policy for owner o: generation 2, in force on 2 of 2 servers\n") {
		t.Errorf("headline:\n%s", out)
	}
	if rows := showTableRow.FindAllStringSubmatch(out, -1); len(rows) != 2 || rows[0][2] != "generation 2" || rows[1][2] != "generation 2" {
		t.Errorf("table rows %q\n%s", rows, out)
	}
}

func TestShowHeadlineCountsOnlyServersOnTheGeneration(t *testing.T) {
	s := newShowEnv(t, true)
	s.state(1, 2, policyapply.StatePartial, showServer{"nats1", gp(2)}, showServer{"nats2", gp(1)}, showServer{"nats3", gp(2)})
	s.answering("nats1", "nats2", "nats3")
	out, _, code := s.run("policy", "show")
	if code != 0 {
		t.Fatalf("exit %d", code)
	}
	if !strings.HasPrefix(out, "policy for owner o: generation 2 pending on 2 of 3 servers (was generation 1)\n") {
		t.Errorf("headline:\n%s", out)
	}
	for _, want := range []string{"  nats1  generation 2  enforces the new rules\n", "  nats2  generation 1  still enforces the older rules\n", "  nats3  generation 2  enforces the new rules\n"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q:\n%s", want, out)
		}
	}
}

func TestShowUnreachableShowsLastSeenGeneration(t *testing.T) {
	s := newShowEnv(t, true)
	s.state(1, 2, policyapply.StatePartial, showServer{"nats1", gp(2)}, showServer{"nats2", gp(1)})
	s.answering("nats1") // nats2 does not answer
	out, _, code := s.run("policy", "show")
	if code != 0 {
		t.Fatalf("exit %d", code)
	}
	if !strings.Contains(out, "  nats2  unreachable (last seen at generation 1)\n") || strings.Contains(out, "nats2  generation") {
		t.Errorf("nats2 is not shown as unreachable with its last generation:\n%s", out)
	}
	if !strings.HasPrefix(out, "policy for owner o: generation 2 pending on 1 of 2 servers (was generation 1)\n") {
		t.Errorf("headline:\n%s", out)
	}
	jout, _, _ := s.run("policy", "show", "--json")
	var v struct {
		Servers []struct {
			Server    string  `json:"server"`
			Reachable *bool   `json:"reachable"`
			Gen       *uint64 `json:"generation"`
			LastSeen  *uint64 `json:"last_seen_generation"`
		} `json:"servers"`
	}
	if err := json.Unmarshal([]byte(jout), &v); err != nil || len(v.Servers) != 2 {
		t.Fatalf("%v\n%s", err, jout)
	}
	n2 := v.Servers[1]
	if n2.Server != "nats2" || n2.Reachable == nil || *n2.Reachable || n2.Gen != nil || n2.LastSeen == nil || *n2.LastSeen != 1 {
		t.Errorf("nats2 in JSON: %+v\n%s", n2, jout)
	}
}

func TestShowExitsZeroWhenStateReadable(t *testing.T) {
	s := newShowEnv(t, true)
	s.state(1, 2, policyapply.StatePartial, showServer{"nats1", gp(2)}, showServer{"nats2", nil})
	s.answering("nats1")
	if out, errb, code := s.run("policy", "show"); code != 0 {
		t.Errorf("partial: exit %d\n%s\n%s", code, out, errb)
	}
	if out, errb, code := s.run("policy", "show", "--json"); code != 0 {
		t.Errorf("partial --json: exit %d\n%s\n%s", code, out, errb)
	}
}

func TestShowGenerationsComeFromTheServersNotTheLedger(t *testing.T) {
	s := newShowEnv(t, true)
	s.state(2, 0, policyapply.StateApplied, showServer{"nats1", gp(2)}, showServer{"nats2", gp(2)})
	s.answering("nats1", "nats2")
	// a later run was refused: the latest status carries no servers
	if err := s.ledger.WriteRefusal(context.Background(), policyapply.Status{Generation: 3, State: policyapply.StateRefused,
		Refusals: []listset.Refusal{{Stage: "base", Entry: "base_generation", Reason: "stale"}}}); err != nil {
		t.Fatal(err)
	}
	out, errb, code := s.run("policy", "show")
	if code != 0 || !strings.HasPrefix(out, "policy for owner o: generation 2, in force on 2 of 2 servers\n") ||
		!strings.Contains(out, "  nats1  generation 2\n") || !strings.Contains(out, "  nats2  generation 2\n") {
		t.Errorf("exit %d\n%s\n%s", code, out, errb)
	}
	// the servers cannot be asked: the ledger records no servers, and the policy is not said to be out of force
	notAsked(t)
	out, errb, _ = s.run("policy", "show")
	if !strings.HasPrefix(out, "policy for owner o: generation 2 recorded in force; the servers were not asked\n") || strings.Contains(out, "not in force") ||
		!strings.Contains(errb, "does not say the policy is not in force") {
		t.Errorf("%s\n%s", out, errb)
	}
}

func TestShowStaleStatusLosesToTheServersRecord(t *testing.T) {
	s := newShowEnv(t, true)
	// the status says nats2 holds generation 1; the server applies generation 2
	s.state(2, 0, policyapply.StateApplied, showServer{"nats1", gp(2)}, showServer{"nats2", gp(1)})
	s.answeringAt(map[string]*uint64{"nats2": gp(2)}, "nats1", "nats2")
	out, _, _ := s.run("policy", "show")
	if !strings.HasPrefix(out, "policy for owner o: generation 2, in force on 2 of 2 servers\n") || !strings.Contains(out, "  nats2  generation 2\n") {
		t.Errorf("%s", out)
	}
	// a silent server keeps the status's last seen generation
	s.answering("nats1")
	out, _, _ = s.run("policy", "show")
	if !strings.Contains(out, "  nats2  unreachable (last seen at generation 1)\n") {
		t.Errorf("%s", out)
	}
}

func TestShowStarRuleListedOnce(t *testing.T) {
	gf := listset.GroupFile{Schema: listset.GroupsSchema, Owner: testenv.Owner,
		Rules: []listset.FileRule{{Verbs: []listset.Verb{listset.Mail, listset.Prompt}, From: "*", To: "dev"}}}
	s := newShowEnv(t, true)
	s.stateOf(gf, strings.Fields(showEndpoints), 1, 0, policyapply.StateApplied, showServer{"nats1", gp(1)})
	s.answering("nats1")
	out, _, _ := s.run("policy", "show")
	if strings.Count(out, "  rule ") != 1 || !strings.Contains(out, "  rule       * -> dev   allows mail, prompt\n") {
		t.Errorf("a * rule is one entry:\n%s", out)
	}
	jout, _, _ := s.run("policy", "show", "--json")
	var v policyShowJSON
	if err := json.Unmarshal([]byte(jout), &v); err != nil || len(v.Rules) != 1 || v.Rules[0].From != "*" {
		t.Errorf("%v\n%s", err, jout)
	}
}

func TestShowReportsEachServerGeneration(t *testing.T) {
	s := newShowEnv(t, true)
	s.state(3, 0, policyapply.StatePartial, showServer{"nats1", gp(3)}, showServer{"nats2", gp(2)}, showServer{"nats3", nil})
	s.answering("nats1", "nats2", "nats3")
	out, _, _ := s.run("policy", "show")
	for _, want := range []string{"  nats1  generation 3\n", "  nats2  generation unknown\n", "  nats3  generation unknown\n"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q:\n%s", want, out)
		}
	}
	if !strings.HasPrefix(out, "policy for owner o: generation 3, on 1 of 3 servers; not in force on every server\n") {
		t.Errorf("headline:\n%s", out)
	}
}

func TestShowNoPolicyInForce(t *testing.T) {
	s := newShowEnv(t, true)
	s.answering()
	out, errb, code := s.run("policy", "show")
	if code != 0 || out != "no policy in force for owner o\n" || !strings.HasPrefix(errb, "info: asked the servers of MASH_SERVER") {
		t.Errorf("exit %d\nstdout %q\nstderr %q", code, out, errb)
	}
	jout, _, code := s.run("policy", "show", "--json")
	var v policyShowJSON
	if err := json.Unmarshal([]byte(jout), &v); err != nil || code != 0 || v.InForce || v.Generation != 0 || v.Owner != "o" || len(v.Rules) != 0 || v.Size != nil {
		t.Errorf("--json: exit %d %v\n%s", code, err, jout)
	}
}

func TestShowTextEntriesDefaultsSizeAndWarning(t *testing.T) {
	s := newShowEnv(t, true)
	s.state(2, 0, policyapply.StateApplied, showServer{"nats1", gp(2)}, showServer{"nats2", gp(2)})
	s.answering("nats1", "nats2")
	out, errb, code := s.run("policy", "show")
	if code != 0 {
		t.Fatalf("exit %d", code)
	}
	for _, want := range []string{
		"defaults: mail and prompt denied unless allowed\n          status and heartbeat allowed unless a rule denies them\n",
		"  rule       ops -> dev                   allows mail, prompt\n",
		"  exception  o.ops.alice -> o.dev.carol   denies mail, prompt\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q:\n%s", want, out)
		}
	}
	if m := regexp.MustCompile(`(?m)^size: \d+ KiB of 1,024 KiB; room for about [\d,]+ more endpoints$`); !m.MatchString(out) {
		t.Errorf("size line:\n%s", out)
	}
	// warnings are stderr lines, once per group
	if strings.Count(errb, "warning: group qa is in no rule: 1 endpoint denied mail and prompt both ways\n") != 1 || strings.Contains(out, "warning") {
		t.Errorf("stdout:\n%s\nstderr:\n%s", out, errb)
	}
	if strings.Contains(out, "deny ") && !strings.Contains(out, "denied") {
		t.Errorf("a word the contract does not use:\n%s", out)
	}
}

func TestShowWarnsOncePerUncoveredGroup(t *testing.T) {
	s := newShowEnv(t, true)
	s.stateOf(showGroupFile(), strings.Fields(showEndpoints+" o.qa.gina o.hr.ivy"), 1, 0, policyapply.StateApplied, showServer{"nats1", gp(1)})
	s.answering("nats1")
	_, errb, _ := s.run("policy", "show")
	if strings.Count(errb, "warning: group qa is in no rule: 2 endpoints denied mail and prompt both ways\n") != 1 || strings.Count(errb, "warning: group hr is in no rule: 1 endpoint ") != 1 || strings.Count(errb, "warning:") != 2 {
		t.Errorf("stderr:\n%s", errb)
	}
	_, derr, _ := s.run("policy", "show", "--detail")
	if !strings.Contains(derr, "  o.qa.frank\n") || !strings.Contains(derr, "  o.qa.gina\n") {
		t.Errorf("--detail names the endpoints:\n%s", derr)
	}
}

func TestShowJSONCarriesBytesAndNoProse(t *testing.T) {
	s := newShowEnv(t, true)
	s.state(2, 0, policyapply.StateApplied, showServer{"nats1", gp(2)}, showServer{"nats2", gp(2)})
	s.answering("nats1", "nats2")
	out, errb, code := s.run("policy", "show", "--json")
	if code != 0 {
		t.Fatalf("exit %d\n%s", code, errb)
	}
	var v policyShowJSON
	if err := json.Unmarshal([]byte(out), &v); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if !v.InForce || v.Generation != 2 || v.ServersOnTarget != 2 || v.ServersTotal != 2 || v.Size == nil || v.Size.LimitBytes != 1<<20 || v.Size.Bytes <= 0 || v.Size.Room <= 0 {
		t.Errorf("%+v", v)
	}
	if len(v.Rules) != 1 || v.Rules[0].From != "ops" || v.Rules[0].To != "dev" || v.Rules[0].Reach != "allowed" || strings.Join(v.Rules[0].Verbs, ",") != "mail,prompt" {
		t.Errorf("rules %+v", v.Rules)
	}
	if len(v.Exceptions) != 1 || v.Exceptions[0].Reach != "denied" || v.Exceptions[0].From != "o.ops.alice" {
		t.Errorf("exceptions %+v", v.Exceptions)
	}
	if len(v.Warnings) != 1 || v.Warnings[0].Group != "qa" || v.Endpoints != nil || v.Latest != nil {
		t.Errorf("warnings %+v endpoints %v latest %v", v.Warnings, v.Endpoints, v.Latest)
	}
	if strings.Contains(out, " KiB") || strings.Contains(out, "no policy") {
		t.Errorf("prose in JSON:\n%s", out)
	}
	dout, _, _ := s.run("policy", "show", "--json", "--detail")
	var d policyShowJSON
	if err := json.Unmarshal([]byte(dout), &d); err != nil || len(d.Endpoints["ops"]) != 2 || d.Latest == nil || d.Latest.State != "applied" {
		t.Errorf("--detail: %v %+v\n%s", err, d, dout)
	}
}

func TestShowDetailAddsEndpointsAndLatestAttempt(t *testing.T) {
	s := newShowEnv(t, true)
	s.state(1, 2, policyapply.StatePartial, showServer{"nats1", gp(2)}, showServer{"nats2", gp(1)})
	s.answering("nats1", "nats2")
	plain, _, _ := s.run("policy", "show")
	out, _, code := s.run("policy", "show", "--detail")
	// the pending file's digest is printed in full with --detail (wrapped onto a second line), so those lines differ
	dropSHA := func(s string) string {
		var keep []string
		lines := strings.Split(s, "\n")
		for i := 0; i < len(lines); i++ {
			if strings.HasPrefix(strings.TrimSpace(lines[i]), "made from a file with sha256") {
				if strings.HasSuffix(lines[i], "sha256") {
					i++
				}
				continue
			}
			keep = append(keep, lines[i])
		}
		return strings.Join(keep, "\n")
	}
	out, plain = dropSHA(out), dropSHA(plain)
	if code != 0 || !strings.HasPrefix(out, plain) {
		t.Fatalf("exit %d: --detail is not the plain text plus more:\n%s", code, out)
	}
	extra := strings.TrimPrefix(out, plain)
	for _, want := range []string{"latest attempt: generation 2, partial\n", "endpoints: 5 in 3 groups\n", "  ops: alice, dave\n", "  dev: bob, carol\n", "  qa: frank\n"} {
		if !strings.Contains(extra, want) {
			t.Errorf("missing %q in:\n%s", want, extra)
		}
	}
}

func TestShowServersNotAskedSaysSo(t *testing.T) {
	s := newShowEnv(t, true)
	s.state(1, 0, policyapply.StateApplied, showServer{"nats1", gp(1)})
	notAsked(t)
	out, errb, code := s.run("policy", "show")
	if code != 0 || !strings.Contains(out, "  nats1  generation 1\n") || strings.Contains(out, "unreachable") ||
		!strings.Contains(errb, "warning: the servers were not asked") {
		t.Errorf("exit %d\n%s\n%s", code, out, errb)
	}
}

func TestShowSaysWhereTheServersCameFrom(t *testing.T) {
	s := newShowEnv(t, true)
	s.answering()
	_, errb, _ := s.run("policy", "show")
	if !strings.Contains(errb, "info: asked the servers of MASH_SERVER\n") {
		t.Errorf("%q", errb)
	}
	s.writeConfig(`{"servers": "` + s.e.URL + `", "owner": "o", "admin_creds": "` + s.e.AdminCreds + `", "dangerously_skip_encryption": true}`)
	delete(s.env, "MASH_SERVER")
	out, errb, code := s.run("policy", "show")
	if code != 0 || out != "no policy in force for owner o\n" || !strings.Contains(errb, "info: asked the servers of config.json\n") {
		t.Errorf("exit %d\n%s\n%s", code, out, errb)
	}
	_, errb, code = s.run("--server", s.e.URL, "policy", "show")
	if code != 0 || !strings.Contains(errb, "info: asked the servers of --server\n") {
		t.Errorf("exit %d\n%s", code, errb)
	}
}

func TestShowExitCodes(t *testing.T) {
	s := newShowEnv(t, true)
	s.answering()
	for _, args := range [][]string{{"policy", "show", "--nope"}, {"policy", "show", "extra"}, {"policy", "frob"}} {
		if out, errb, code := s.run(args...); code != 2 || out != "" || !strings.HasPrefix(errb, "error: ") {
			t.Errorf("%v: exit %d\n%s\n%s", args, code, out, errb)
		}
	}
	if out, _, code := s.run("policy", "show", "--help"); code != 0 || !strings.Contains(out, "mashctl policy show") {
		t.Errorf("--help: exit %d\n%s", code, out)
	}
	// the state cannot be read: no policy bucket name, no bucket, no server
	delete(s.env, policyapply.PolicyBucketEnv)
	out, errb, code := s.run("policy", "show")
	if code != 1 || out != "" || !strings.HasPrefix(errb, "error: cannot read the policy state: ") || !strings.Contains(errb, "hint: export MASH_POLICY_BUCKET=") {
		t.Errorf("no bucket name: exit %d\n%s\n%s", code, out, errb)
	}
	s.env[policyapply.PolicyBucketEnv] = "gone_{owner}_policy"
	if out, errb, code := s.run("policy", "show"); code != 1 || out != "" || !strings.HasPrefix(errb, "error: cannot read the policy state: ") {
		t.Errorf("no bucket: exit %d\n%s\n%s", code, out, errb)
	}
	s.env[policyapply.PolicyBucketEnv] = showBucketPattern
	s.env["MASH_SERVER"] = "nats://127.0.0.1:1"
	out, errb, code = s.run("policy", "show")
	if code != 1 || out != "" || errb != "error: the server at nats://127.0.0.1:1 did not answer\nhint: mashctl doctor\n" {
		t.Errorf("no server: exit %d\n%s\n%s", code, out, errb)
	}
	jout, _, code := s.run("policy", "show", "--json")
	if code != 1 || !strings.Contains(jout, "the server at nats://127.0.0.1:1 did not answer") || !strings.Contains(jout, "mashctl doctor") {
		t.Errorf("--json no server: exit %d\n%s", code, jout)
	}
}

func TestShowLinesUnder80Columns(t *testing.T) {
	long := "averyveryverylonggroupname"
	gf := listset.GroupFile{Schema: listset.GroupsSchema, Owner: testenv.Owner,
		Rules:      []listset.FileRule{{Verbs: []listset.Verb{listset.Mail, listset.Prompt, listset.Status}, From: long, To: "dev", Effect: listset.Deny}},
		Exceptions: []listset.FileException{{From: "o." + long + ".averyveryverylonginstancename", To: "o.dev.anotherquitelonginstancename", Effect: listset.ExceptionAllow}}}
	s := newShowEnv(t, true)
	s.stateOf(gf, []string{"o." + long + ".averyveryverylonginstancename", "o.dev.anotherquitelonginstancename"}, 1, 2, policyapply.StatePartial,
		showServer{"a-server-with-a-rather-long-name-in-its-cluster:4222", gp(2)}, showServer{"another-server-with-a-rather-long-name:4222", gp(1)})
	s.answering("a-server-with-a-rather-long-name-in-its-cluster:4222")
	for _, args := range [][]string{{"policy", "show"}, {"policy", "show", "--detail"}} {
		out, errb, code := s.run(args...)
		if code != 0 {
			t.Fatalf("exit %d\n%s", code, errb)
		}
		if n := longestLine(out); n >= 80 {
			t.Errorf("%v: a stdout line is %d columns:\n%s", args, n, out)
		}
		if !strings.Contains(out, "denies mail, prompt, status") {
			t.Errorf("the verbs are lost when a line wraps:\n%s", out)
		}
	}
}

func TestShowReadsOnlyTheLedger(t *testing.T) {
	// A second run reads the same state: show writes nothing.
	s := newShowEnv(t, true)
	s.state(2, 0, policyapply.StateApplied, showServer{"nats1", gp(2)})
	s.answering("nats1")
	a, _, _ := s.run("policy", "show", "--json")
	b, _, _ := s.run("policy", "show", "--json")
	if a != b {
		t.Errorf("two reads differ:\n%s\n%s", a, b)
	}
}

func TestShowNewlyAnsweringServerCountsInTheTotal(t *testing.T) {
	s := newShowEnv(t, true)
	s.state(2, 0, policyapply.StateApplied, showServer{"nats1", gp(2)}, showServer{"nats2", gp(2)})
	// nats3 answers but the status never recorded it, and it applies no record of ours
	s.answeringServers(fakeServer{"id-nats1", "nats1", gp(2)}, fakeServer{"id-nats2", "nats2", gp(2)}, fakeServer{"id-nats3", "nats3", nil})
	out, errb, code := s.run("policy", "show")
	if code != 0 || !strings.HasPrefix(out, "policy for owner o: generation 2, on 2 of 3 servers; not in force on every server\n") ||
		!strings.Contains(out, "  nats3  generation unknown\n") {
		t.Errorf("exit %d\n%s\n%s", code, out, errb)
	}
	jout, _, _ := s.run("policy", "show", "--json")
	var v struct {
		InForce bool `json:"in_force"`
		On      int  `json:"servers_on_generation"`
		Total   int  `json:"servers_total"`
	}
	if err := json.Unmarshal([]byte(jout), &v); err != nil || v.InForce || v.On != 2 || v.Total != 3 {
		t.Errorf("%v %+v\n%s", err, v, jout)
	}
}

func TestShowTwoServersOfOneNameStayTwoRows(t *testing.T) {
	s := newShowEnv(t, true)
	s.state(2, 0, policyapply.StateApplied, showServer{"nats", gp(2)}, showServer{"nats", gp(2)})
	s.answeringServers(fakeServer{"IDA", "nats", gp(2)}, fakeServer{"IDB", "nats", gp(2)})
	out, errb, code := s.run("policy", "show")
	if code != 0 || !strings.HasPrefix(out, "policy for owner o: generation 2, in force on 2 of 2 servers\n") ||
		!strings.Contains(out, "  nats (IDA)  generation 2\n") || !strings.Contains(out, "  nats (IDB)  generation 2\n") {
		t.Errorf("exit %d\n%s\n%s", code, out, errb)
	}
	// one of the two stops answering: the other stays, the silent one is a row of its own
	s.answeringServers(fakeServer{"IDA", "nats", gp(2)})
	out, _, _ = s.run("policy", "show")
	if !strings.HasPrefix(out, "policy for owner o: generation 2, on 1 of 2 servers; not in force on every server\n") ||
		!strings.Contains(out, "unreachable (last seen at generation 2)") {
		t.Errorf("%s", out)
	}
}

func TestShowNotAskedIsNotInForce(t *testing.T) {
	s := newShowEnv(t, true)
	s.state(2, 0, policyapply.StateApplied, showServer{"nats1", gp(2)}, showServer{"nats2", gp(2)})
	notAsked(t)
	out, errb, code := s.run("policy", "show")
	if code != 0 || !strings.HasPrefix(out, "policy for owner o: generation 2 recorded in force; the servers were not asked\n") ||
		strings.Contains(strings.SplitN(out, "\n", 2)[0], "in force on") {
		t.Errorf("exit %d\n%s\n%s", code, out, errb)
	}
	if longestLine(out) >= 80 {
		t.Errorf("line over 79 columns:\n%s", out)
	}
	jout, _, _ := s.run("policy", "show", "--json")
	var v struct {
		InForce bool `json:"in_force"`
		Asked   bool `json:"servers_asked"`
		On      int  `json:"servers_on_generation"`
	}
	if err := json.Unmarshal([]byte(jout), &v); err != nil || v.InForce || v.Asked || v.On != 0 {
		t.Errorf("%v %+v\n%s", err, v, jout)
	}
}

func TestShowInfoLineOnlyWhenAsked(t *testing.T) {
	s := newShowEnv(t, true)
	s.state(1, 0, policyapply.StateApplied, showServer{"nats1", gp(1)})
	notAsked(t)
	_, errb, _ := s.run("policy", "show")
	if strings.Contains(errb, "info:") || !strings.Contains(errb, "warning: the servers were not asked") {
		t.Errorf("%q", errb)
	}
}

func TestShowIncompleteServerSetIsNotInForce(t *testing.T) {
	s := newShowEnv(t, true)
	s.state(2, 0, policyapply.StateApplied, showServer{"nats1", gp(2)}, showServer{"nats2", gp(2)})
	s.incomplete = true // a third member answered neither the ping nor ACCOUNTZ and the status never saw it
	s.answering("nats1", "nats2")
	out, errb, code := s.run("policy", "show")
	if code != 0 || !strings.HasPrefix(out, "policy for owner o: generation 2, on 2 of 2 servers answering; the server list is unverified\n") ||
		strings.Contains(strings.SplitN(out, "\n", 2)[0], "in force on") || !strings.Contains(errb, "warning: the servers that answered may not be all the cluster has") {
		t.Errorf("exit %d\n%s\n%s", code, out, errb)
	}
	jout, _, _ := s.run("policy", "show", "--json")
	var v policyShowJSON
	if err := json.Unmarshal([]byte(jout), &v); err != nil || v.InForce || !v.ServersAsked || v.ServersComplete || v.ServersOnTarget != 2 {
		t.Errorf("%v %+v\n%s", err, v, jout)
	}
	// the same servers as a complete set: in force
	s.incomplete = false
	s.answering("nats1", "nats2")
	jout, _, _ = s.run("policy", "show", "--json")
	if err := json.Unmarshal([]byte(jout), &v); err != nil || !v.InForce || !v.ServersComplete {
		t.Errorf("%v %+v", err, v)
	}
}

// TestShowOtherSigningKeysAreNotTheGeneration: nats2 applies the same templates under other signing keys than those
// of the committed JWT: not generation 2.
func TestShowOtherSigningKeysAreNotTheGeneration(t *testing.T) {
	s := newShowEnv(t, true)
	s.state(2, 0, policyapply.StateApplied, showServer{"nats1", gp(2)}, showServer{"nats2", gp(2)})
	s.showSetServerJWTs(map[string]string{"nats1": s.jwtFor(2), "nats2": showJWT(t, s.comp, "")})
	out, errb, code := s.run("policy", "show")
	if code != 0 || !strings.HasPrefix(out, "policy for owner o: generation 2, on 1 of 2 servers; not in force on every server\n") ||
		!strings.Contains(out, "  nats2  generation unknown\n") {
		t.Errorf("exit %d\n%s\n%s", code, out, errb)
	}
}

// TestShowServerJWTWithLaterRevocationIsOnTheGeneration: the apply gate's probe revocations re-sign the account JWT
// after the commit, so a server holds the committed JWT plus a revocation: every server is on the generation and it
// is in force (#2327).
func TestShowServerJWTWithLaterRevocationIsOnTheGeneration(t *testing.T) {
	s := newShowEnv(t, true)
	s.state(2, 0, policyapply.StateApplied, showServer{"nats1", gp(2)}, showServer{"nats2", gp(2)})
	committed := s.jwtFor(2)
	one := showResigned(t, committed, showRevoke)
	two := showResigned(t, one, showRevoke)
	if one == committed || two == one {
		t.Fatal("fixture: the tokens must differ")
	}
	s.showSetServerJWTs(map[string]string{"nats1": one, "nats2": two})
	jout, _, _ := s.run("policy", "show", "--json")
	var v policyShowJSON
	if err := json.Unmarshal([]byte(jout), &v); err != nil || !v.InForce || v.ServersOnTarget != 2 || v.ServersTotal != 2 {
		t.Fatalf("%v %+v\n%s", err, v, jout)
	}
	for _, sv := range v.Servers {
		if sv.Gen == nil || *sv.Gen != 2 {
			t.Errorf("%+v", sv)
		}
	}
	out, _, _ := s.run("policy", "show")
	if strings.Contains(out, "generation unknown") || !strings.HasPrefix(out, "policy for owner o: generation 2, in force on 2 of 2") {
		t.Errorf("%s", out)
	}
}

// showRevokeKeyAt revokes one fixed key at the given Unix time.
func showRevokeKeyAt(key string, at int64) func(*jwt.AccountClaims) {
	return func(c *jwt.AccountClaims) {
		if c.Revocations == nil {
			c.Revocations = jwt.RevocationList{}
		}
		c.Revocations[key] = at
	}
}

func showFixedKey() string {
	k, _ := nkeys.CreateUser()
	pub, _ := k.PublicKey()
	return pub
}

// showIssued puts key in the issue record, so that its revocation is mash's.
func showIssued(t *testing.T, s *showEnv, key string) {
	t.Helper()
	rec := store.Issued{PublicKey: key, Address: "o.ops.alice", Owner: testenv.Owner, Kind: store.IssuedEndpoint, Tags: []string{}, Purpose: store.PurposeIssue}
	if err := s.adminOf().RecordIssued(context.Background(), rec); err != nil {
		t.Fatal(err)
	}
}

// showNotOnGeneration checks that nats1 holds good and nats2 holds bad: nats2 is unknown and nothing is in force.
func showNotOnGeneration(t *testing.T, s *showEnv, good, bad string) {
	t.Helper()
	s.showSetServerJWTs(map[string]string{"nats1": good, "nats2": bad})
	jout, _, _ := s.run("policy", "show", "--json")
	var v policyShowJSON
	if err := json.Unmarshal([]byte(jout), &v); err != nil || v.InForce || v.ServersOnTarget != 1 || v.ServersTotal != 2 {
		t.Errorf("%v %+v", err, v)
	}
	if out, _, _ := s.run("policy", "show"); !strings.Contains(out, "  nats2  generation unknown\n") || strings.Contains(out, ", in force on") {
		t.Errorf("%s", out)
	}
}

// TestShowServerJWTMissingACommittedRevocationIsNotTheGeneration: the committed JWT carries a revocation and a server
// holds the same JWT re-signed without it: it lost a revocation, so it is not on the generation.
func TestShowServerJWTMissingACommittedRevocationIsNotTheGeneration(t *testing.T) {
	s := newShowEnv(t, true)
	key := showFixedKey()
	showIssued(t, s, key)
	s.inForceEdit = showRevokeKeyAt(key, 1700000000)
	s.state(2, 0, policyapply.StateApplied, showServer{"nats1", gp(2)}, showServer{"nats2", gp(2)})
	committed := s.jwtFor(2)
	lost := showResigned(t, committed, func(c *jwt.AccountClaims) { c.Revocations = nil })
	showNotOnGeneration(t, s, committed, lost)
}

// TestShowServerJWTWithAnEarlierRevocationIsNotTheGeneration: the same key revoked earlier than committed.
func TestShowServerJWTWithAnEarlierRevocationIsNotTheGeneration(t *testing.T) {
	s := newShowEnv(t, true)
	key := showFixedKey()
	showIssued(t, s, key)
	s.inForceEdit = showRevokeKeyAt(key, 1700000000)
	s.state(2, 0, policyapply.StateApplied, showServer{"nats1", gp(2)}, showServer{"nats2", gp(2)})
	committed := s.jwtFor(2)
	earlier := showResigned(t, committed, showRevokeKeyAt(key, 1600000000))
	showNotOnGeneration(t, s, committed, earlier)
}

// TestShowAnotherTenantRemovedItsRevocation: a committed revocation of a key mash did not issue is not mash's to
// require: a server without it is on the generation.
func TestShowAnotherTenantRemovedItsRevocation(t *testing.T) {
	s := newShowEnv(t, true)
	s.inForceEdit = showRevokeKeyAt(showFixedKey(), 1700000000)
	s.state(2, 0, policyapply.StateApplied, showServer{"nats1", gp(2)}, showServer{"nats2", gp(2)})
	committed := s.jwtFor(2)
	removed := showResigned(t, committed, func(c *jwt.AccountClaims) { c.Revocations = nil })
	s.showSetServerJWTs(map[string]string{"nats1": committed, "nats2": removed})
	jout, _, _ := s.run("policy", "show", "--json")
	var v policyShowJSON
	if err := json.Unmarshal([]byte(jout), &v); err != nil || !v.InForce || v.ServersOnTarget != 2 {
		t.Errorf("%v %+v", err, v)
	}
}

// TestShowOtherAccountLimitIsNotTheGeneration: the committed JWT re-signed with another account limit (and a
// revocation) differs in more than revocations: not the generation.
func TestShowOtherAccountLimitIsNotTheGeneration(t *testing.T) {
	s := newShowEnv(t, true)
	s.state(2, 0, policyapply.StateApplied, showServer{"nats1", gp(2)}, showServer{"nats2", gp(2)})
	committed := s.jwtFor(2)
	limited := showResigned(t, committed, func(c *jwt.AccountClaims) {
		showRevoke(c)
		c.Limits.Conn = 7
	})
	showNotOnGeneration(t, s, showResigned(t, committed, showRevoke), limited)
}

// TestShowForeignScopedKeyOfAnEndpointRoleHeldExactlyIsOnTheGeneration: the committed JWT carries a scoped key of
// another tool whose role equals an endpoint's; servers holding exactly that JWT are on the generation.
func TestShowForeignScopedKeyOfAnEndpointRoleHeldExactlyIsOnTheGeneration(t *testing.T) {
	s := newShowEnv(t, true)
	s.inForceEdit = func(c *jwt.AccountClaims) {
		sk, _ := nkeys.CreateAccount()
		sc := jwt.NewUserScope()
		sc.Key, _ = sk.PublicKey()
		sc.Role = "o.ops.alice"
		sc.Template.Permissions.Pub.Allow = jwt.StringList{"other.tool.>"}
		c.SigningKeys.AddScopedSigner(sc)
	}
	s.state(2, 0, policyapply.StateApplied, showServer{"nats1", gp(2)}, showServer{"nats2", gp(2)})
	committed := s.jwtFor(2)
	s.showSetServerJWTs(map[string]string{"nats1": committed, "nats2": committed})
	jout, _, _ := s.run("policy", "show", "--json")
	var v policyShowJSON
	if err := json.Unmarshal([]byte(jout), &v); err != nil || !v.InForce || v.ServersOnTarget != 2 || v.ServersTotal != 2 {
		t.Errorf("%v %+v\n%s", err, v, jout)
	}
}

// TestShowPendingNeedsTheExactPushedJWT: a server holding exactly the pending JWT is on the pending generation; one
// holding it plus an extra revocation (re-signed) is not.
func TestShowPendingNeedsTheExactPushedJWT(t *testing.T) {
	s := newShowEnv(t, true)
	s.state(2, 3, policyapply.StateApplied, showServer{"nats1", gp(3)}, showServer{"nats2", gp(3)})
	pend := s.jwtFor(3)
	s.showSetServerJWTs(map[string]string{"nats1": pend, "nats2": showResigned(t, pend, showRevoke)})
	jout, _, _ := s.run("policy", "show", "--json")
	var v policyShowJSON
	if err := json.Unmarshal([]byte(jout), &v); err != nil {
		t.Fatal(err)
	}
	for _, sv := range v.Servers {
		switch sv.Server {
		case "nats1":
			if sv.Gen == nil || *sv.Gen != 3 {
				t.Errorf("%+v", sv)
			}
		case "nats2":
			if sv.Gen != nil {
				t.Errorf("%+v", sv)
			}
		}
	}
}

// TestShowExtraSigningKeyIsNotTheGeneration: a revoked-after-commit JWT that also carries one more scoped signing key
// is not the generation (the gate counts keys beyond the expected ones).
func TestShowExtraSigningKeyIsNotTheGeneration(t *testing.T) {
	s := newShowEnv(t, true)
	s.state(2, 0, policyapply.StateApplied, showServer{"nats1", gp(2)}, showServer{"nats2", gp(2)})
	committed := s.jwtFor(2)
	extra := showResigned(t, committed, func(c *jwt.AccountClaims) {
		showRevoke(c)
		sk, _ := nkeys.CreateAccount()
		sc := jwt.NewUserScope()
		sc.Key, _ = sk.PublicKey()
		sc.Role = "o.ops.alice"
		c.SigningKeys.AddScopedSigner(sc)
	})
	s.showSetServerJWTs(map[string]string{"nats1": showResigned(t, committed, showRevoke), "nats2": extra})
	jout, _, _ := s.run("policy", "show", "--json")
	var v policyShowJSON
	if err := json.Unmarshal([]byte(jout), &v); err != nil || v.InForce || v.ServersOnTarget != 1 || v.ServersTotal != 2 {
		t.Errorf("%v %+v", err, v)
	}
	if out, _, _ := s.run("policy", "show"); !strings.Contains(out, "  nats2  generation unknown\n") || strings.Contains(out, ", in force on") {
		t.Errorf("%s", out)
	}
}

// TestShowOtherPermissionsAreNotTheGeneration: the committed signing keys with one template changed, and a
// revocation, is not the generation.
func TestShowOtherPermissionsAreNotTheGeneration(t *testing.T) {
	s := newShowEnv(t, true)
	s.state(2, 0, policyapply.StateApplied, showServer{"nats1", gp(2)}, showServer{"nats2", gp(2)})
	committed := s.jwtFor(2)
	changed := showResigned(t, committed, func(c *jwt.AccountClaims) {
		showRevoke(c)
		for _, k := range c.SigningKeys.Keys() {
			sc, _ := c.SigningKeys.GetScope(k)
			if us, ok := sc.(*jwt.UserScope); ok && us != nil {
				us.Template.Permissions.Pub.Allow = append(us.Template.Permissions.Pub.Allow, "x.more")
				break
			}
		}
	})
	s.showSetServerJWTs(map[string]string{"nats1": showResigned(t, committed, showRevoke), "nats2": changed})
	jout, _, _ := s.run("policy", "show", "--json")
	var v policyShowJSON
	if err := json.Unmarshal([]byte(jout), &v); err != nil || v.InForce || v.ServersOnTarget != 1 || v.ServersTotal != 2 {
		t.Errorf("%v %+v", err, v)
	}
	if out, _, _ := s.run("policy", "show"); !strings.Contains(out, "  nats2  generation unknown\n") || strings.Contains(out, ", in force on") {
		t.Errorf("%s", out)
	}
}

func TestShowPendingLabelsTheCommittedRules(t *testing.T) {
	s := newShowEnv(t, true)
	s.state(2, 3, policyapply.StateApplied, showServer{"nats1", gp(3)})
	s.answering("nats1")
	out, _, _ := s.run("policy", "show")
	const label = "rules of generation 2 (in force; generation 3 is pending):\n"
	if !strings.Contains(out, label) || longestLine(out) >= 80 {
		t.Errorf("%s", out)
	}
	jout, _, _ := s.run("policy", "show", "--json")
	if strings.Contains(jout, "rules of generation") {
		t.Errorf("%s", jout)
	}
	// nothing pending: no label
	n := newShowEnv(t, true)
	n.state(2, 0, policyapply.StateApplied, showServer{"nats1", gp(2)})
	n.answering("nats1")
	if nout, _, _ := n.run("policy", "show"); strings.Contains(nout, "rules of generation") {
		t.Errorf("%s", nout)
	}
}

func TestShowInForceGenerationNotProvedWithoutItsJWT(t *testing.T) {
	s := newShowEnv(t, true)
	s.noInForceJWT = true
	s.state(2, 0, policyapply.StateApplied, showServer{"nats1", gp(2)})
	s.answering("nats1")
	out, _, _ := s.run("policy", "show")
	if !strings.Contains(out, "  nats1  generation unknown\n") || strings.Contains(out, ", in force on") {
		t.Errorf("%s", out)
	}
}

func TestShowSizeIsMeasuredFromTheAppliedJWTElseEstimated(t *testing.T) {
	s := newShowEnv(t, true)
	s.state(2, 0, policyapply.StateApplied, showServer{"nats1", gp(2)})
	s.answering("nats1")
	jout, _, _ := s.run("policy", "show", "--json")
	var v policyShowJSON
	if err := json.Unmarshal([]byte(jout), &v); err != nil || v.Size == nil || v.Size.Estimate || v.Size.Bytes != len(s.jwtFor(2)) {
		t.Fatalf("%v %+v\n%s", err, v.Size, jout)
	}
	out, _, _ := s.run("policy", "show")
	if !regexp.MustCompile(`(?m)^size: \d+ KiB of 1,024 KiB; room for about [\d,]+ more endpoints$`).MatchString(out) || strings.Contains(out, "estimated") {
		t.Errorf("%s", out)
	}
	// no JWT stored for the generation in force: the line says it is an estimate, and stays under 80 columns
	e := newShowEnv(t, true)
	e.noInForceJWT = true
	e.state(2, 0, policyapply.StateApplied, showServer{"nats1", gp(2)})
	e.answering("nats1")
	eout, _, _ := e.run("policy", "show")
	if !strings.Contains(eout, "size: about ") || !strings.Contains(eout, "estimated from this owner's endpoints\n") || longestLine(strings.SplitN(eout, "\n", 2)[1]) >= 80 {
		t.Errorf("%s", eout)
	}
	ejson, _, _ := e.run("policy", "show", "--json")
	var ev policyShowJSON
	if err := json.Unmarshal([]byte(ejson), &ev); err != nil || ev.Size == nil || !ev.Size.Estimate {
		t.Errorf("%v %s", err, ejson)
	}
}

func TestShowPendingJWTOfAnotherRecordIsNotUsed(t *testing.T) {
	s := newShowEnv(t, true)
	s.state(2, 3, policyapply.StateApplied, showServer{"nats1", gp(3)})
	capt := &ledgerCapture{KVLedger: s.ledger, account: s.e.Account}
	if _, _, _, _, _, _, _, err := capt.InForceViewAndStatus(context.Background()); err != nil {
		t.Fatal(err)
	}
	got, err := readAppliedJWTs(s.ledger, capt)
	if err != nil || got.Pending != s.jwtFor(3) || got.InForce != s.jwtFor(2) {
		t.Fatalf("%v %+v", err, got)
	}
	// the ledger moves on after the snapshot (an apply set another pending record): nothing is taken
	unlock, err := s.ledger.Lock(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	if err := s.ledger.SetPendingJWT(listset.Record{Generation: 4, Received: listset.Digest{7}, Content: listset.Digest{8}, Signed: listset.Digest{9}}, s.jwtFor(9)); err != nil {
		t.Fatal(err)
	}
	got, err = readAppliedJWTs(s.ledger, capt)
	if err != nil || got != (appliedJWTs{}) {
		t.Errorf("%v %+v", err, got)
	}
}

func TestShowPendingFileSHA256(t *testing.T) {
	s := newShowEnv(t, true)
	s.state(1, 2, policyapply.StatePartial, showServer{"nats1", gp(2)})
	s.answering("nats1")
	full := listset.Digest{4}.String()
	hex := strings.TrimPrefix(full, "sha256:")
	out, _, _ := s.run("policy", "show")
	if want := "  made from a file with sha256 " + hex[:8] + "...\n"; !strings.Contains(out, want) || strings.Contains(out, hex) || longestLine(out) >= 80 {
		t.Errorf("want %q in:\n%s", want, out)
	}
	if strings.Contains(out, "--finish") {
		t.Errorf("no apply hint:\n%s", out)
	}
	dout, _, _ := s.run("policy", "show", "--detail")
	if !strings.Contains(dout, hex) || !strings.Contains(dout, "made from a file with sha256") {
		t.Errorf("--detail prints the full digest:\n%s", dout)
	}
	jout, _, _ := s.run("policy", "show", "--json")
	var v policyShowJSON
	if err := json.Unmarshal([]byte(jout), &v); err != nil || v.PendingFileSHA256 != full {
		t.Errorf("%v %q\n%s", err, v.PendingFileSHA256, jout)
	}
	// nothing pending: no line, no field
	n := newShowEnv(t, true)
	n.state(1, 0, policyapply.StateApplied, showServer{"nats1", gp(1)})
	n.answering("nats1")
	nout, _, _ := n.run("policy", "show")
	njson, _, _ := n.run("policy", "show", "--json")
	if strings.Contains(nout, "made from a file") || strings.Contains(njson, "pending_file_sha256") {
		t.Errorf("%s\n%s", nout, njson)
	}
}
