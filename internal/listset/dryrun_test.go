package listset

import (
	"bytes"
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

var update = flag.Bool("update", false, "rewrite the golden files in testdata")

// drySet is the set in force for the dry-run tests: account foo, group c, status shared and the rest closed;
// core allows lead and sdk, lead allows core, sdk has no exception.
func drySet() ListSet {
	return ListSet{
		Owner:    "foo",
		Switches: switches("foo.c", Closed, Closed, Shared, Closed),
		Senders: []SenderLists{
			{Sender: "foo.c.core", Allow: []string{"foo.c.lead", "foo.c.sdk"}},
			{Sender: "foo.c.lead", Allow: []string{"foo.c.core"}},
			{Sender: "foo.c.sdk"},
		},
	}
}

// at008Next is AT-008's change against drySet: adds one receiver (lead may reach sdk), removes one (core no longer
// reaches sdk), and closes one verb (status).
func at008Next() ListSet {
	return ListSet{
		Owner:    "foo",
		Switches: switches("foo.c", Closed, Closed, Closed, Closed),
		Senders: []SenderLists{
			{Sender: "foo.c.core", Allow: []string{"foo.c.lead"}},
			{Sender: "foo.c.lead", Allow: []string{"foo.c.core", "foo.c.sdk"}},
			{Sender: "foo.c.sdk"},
		},
	}
}

func dry(t *testing.T, inForce *ListSet, next ListSet, servers []ServerLimits) Plan {
	t.Helper()
	p := DryRun(inForce, next, servers)
	if p.Refused {
		t.Fatalf("refused: %+v", p.Refusals)
	}
	return p
}

func receiver(p Plan, sender string, v Verb) (ReceiverChange, bool) {
	for _, r := range p.Receivers {
		if r.Sender == sender && r.Verb == v {
			return r, true
		}
	}
	return ReceiverChange{}, false
}

func wantList(t *testing.T, what string, got []string, want ...string) {
	t.Helper()
	if want == nil {
		want = []string{}
	}
	if !slices.Equal(got, want) {
		t.Errorf("%s = %v, want %v", what, got, want)
	}
}

func wantReceivers(t *testing.T, p Plan, sender string, v Verb, added, removed []string) {
	t.Helper()
	r, ok := receiver(p, sender, v)
	if !ok {
		t.Errorf("no receiver change for %s %s, want +%v -%v", sender, v, added, removed)
		return
	}
	wantList(t, sender+" "+string(v)+" added", r.Added, added...)
	wantList(t, sender+" "+string(v)+" removed", r.Removed, removed...)
}

// endpointChange is the plan's change of sender's endpoint template, or nil.
func endpointChange(p Plan, sender string) *EndpointChange {
	for i := range p.Endpoints {
		if p.Endpoints[i].Sender == sender {
			return &p.Endpoints[i]
		}
	}
	return nil
}

// wantEndpoints checks that the plan changes exactly the endpoint templates of senders, each with change.
func wantEndpoints(t *testing.T, p Plan, change string, senders ...string) {
	t.Helper()
	var got []string
	for _, e := range p.Endpoints {
		got = append(got, e.Sender)
		if e.Change != change {
			t.Errorf("endpoint %s change = %q, want %q", e.Sender, e.Change, change)
		}
		if want := change == EndpointChanged; e.Disconnects != want {
			t.Errorf("endpoint %s disconnects = %v, want %v", e.Sender, e.Disconnects, want)
		}
	}
	wantList(t, "endpoints", got, senders...)
}

func TestDryRunAddOneReceiver(t *testing.T) {
	base := drySet()
	next := drySet()
	next.Senders[2].Allow = []string{"foo.c.lead"}
	p := dry(t, &base, next, nil)
	if len(p.Receivers) != 3 {
		t.Fatalf("receivers = %+v, want mail, prompt and heartbeat of sdk", p.Receivers)
	}
	for _, v := range []Verb{Mail, Prompt, Heartbeat} {
		wantReceivers(t, p, "foo.c.sdk", v, []string{"foo.c.lead"}, nil)
	}
	// Status is shared: sdk already reached lead through the owner line.
	if _, ok := receiver(p, "foo.c.sdk", Status); ok {
		t.Error("status has no change: the owner line already reached lead")
	}
	wantEndpoints(t, p, EndpointChanged, "foo.c.sdk")
	ec := endpointChange(p, "foo.c.sdk")
	wantList(t, "added lines", ec.AddedLines, "pub allow agents.mail.foo.c.lead", "pub allow agents.prompt.foo.c.lead", "pub allow agents.status.foo.c.lead", "sub allow agents.hb.foo.c.lead")
	wantList(t, "removed lines", ec.RemovedLines)
	wantList(t, "revoke", p.Revoke)
	wantList(t, "first_credential", p.FirstCredential)
}

// Narrowing is a template change (REQ-004): the sender's endpoint changes, nothing is revoked, no credential is issued.
func TestDryRunRemoveOneReceiverIsATemplateChange(t *testing.T) {
	base := drySet()
	next := drySet()
	next.Senders[0].Allow = []string{"foo.c.lead"}
	p := dry(t, &base, next, nil)
	for _, v := range []Verb{Mail, Prompt, Heartbeat} {
		wantReceivers(t, p, "foo.c.core", v, nil, []string{"foo.c.sdk"})
	}
	wantEndpoints(t, p, EndpointChanged, "foo.c.core")
	ec := endpointChange(p, "foo.c.core")
	wantList(t, "added lines", ec.AddedLines)
	if !slices.Contains(ec.RemovedLines, "pub allow agents.mail.foo.c.sdk") {
		t.Errorf("removed lines = %v", ec.RemovedLines)
	}
	wantList(t, "revoke", p.Revoke)
	wantList(t, "first_credential", p.FirstCredential)
}

// A deny exception changes only its sender's template: no other endpoint is touched.
func TestDryRunNarrowByDenyChangesOnlyItsSender(t *testing.T) {
	base := at003Deny()
	base.Senders[0].Deny = nil
	next := at003Deny()
	p := dry(t, &base, next, nil)

	for _, v := range []Verb{Mail, Prompt, Heartbeat} {
		wantReceivers(t, p, "foo.c.core", v, nil, []string{"foo.c.sdk"})
	}
	wantEndpoints(t, p, EndpointChanged, "foo.c.core")
	ec := endpointChange(p, "foo.c.core")
	if !slices.Contains(ec.AddedLines, "pub deny agents.mail.foo.c.sdk") {
		t.Errorf("added lines = %v, want a deny line", ec.AddedLines)
	}
	wantList(t, "revoke", p.Revoke)
}

func TestDryRunWidenIsATemplateChange(t *testing.T) {
	base := at001()
	next := at001()
	next.Senders[0].Allow = []string{"foo.c.lead", "foo.c.sdk"}
	p := dry(t, &base, next, nil)
	wantEndpoints(t, p, EndpointChanged, "foo.c.core")
	wantList(t, "revoke", p.Revoke)
	wantList(t, "first_credential", p.FirstCredential)
	wantReceivers(t, p, "foo.c.core", Mail, []string{"foo.c.sdk"}, nil)
}

func TestDryRunCloseAVerbChangesEveryEndpointOfTheGroup(t *testing.T) {
	base := at001() // status shared
	next := at001()
	next.Switches = switches("foo.c", Closed, Closed, Closed, Closed)
	p := dry(t, &base, next, nil)
	all := []string{"foo.c.core", "foo.c.lead", "foo.c.sdk"}
	wantEndpoints(t, p, EndpointChanged, all...)
	for _, e := range p.Endpoints {
		if !slices.Contains(e.RemovedLines, "pub allow agents.status.foo.c.*") {
			t.Errorf("%s removed lines = %v, want the status owner line", e.Sender, e.RemovedLines)
		}
	}
	// The allow entries still reach (core keeps lead); the owner line is what goes.
	wantReceivers(t, p, "foo.c.core", Status, nil, []string{"foo.c.core", "foo.c.sdk"})
	wantReceivers(t, p, "foo.c.lead", Status, nil, all)
	wantReceivers(t, p, "foo.c.sdk", Status, nil, all)
	if len(p.Revoke) != 0 || len(p.FirstCredential) != 0 {
		t.Errorf("a verb flip re-issues and revokes nobody: %+v", p)
	}
}

func TestDryRunSenderLeaves(t *testing.T) {
	base := at003Deny()
	next := at003Deny()
	next.Senders = next.Senders[:3] // foo.d.solo leaves
	p := dry(t, &base, next, nil)
	wantList(t, "revoke", p.Revoke, "foo.d.solo")
	wantEndpoints(t, p, EndpointRemoved, "foo.d.solo")
	if len(p.Receivers) != 0 {
		t.Errorf("solo reached nobody, so no receiver changes: %+v", p.Receivers)
	}
}

func TestDryRunNewSender(t *testing.T) {
	base := at001()
	next := at001()
	next.Senders = append(next.Senders, SenderLists{Sender: "foo.c.new", Allow: []string{"foo.c.core"}})
	p := dry(t, &base, next, nil)
	wantList(t, "first_credential", p.FirstCredential, "foo.c.new")
	wantList(t, "revoke", p.Revoke)
	wantReceivers(t, p, "foo.c.new", Mail, []string{"foo.c.core"}, nil)
	wantReceivers(t, p, "foo.c.new", Status, []string{"foo.c.core", "foo.c.lead", "foo.c.new", "foo.c.sdk"}, nil)
	for _, r := range p.Receivers {
		if r.Sender != "foo.c.new" {
			t.Errorf("only the new sender changes, got %+v", r)
		}
	}
	wantEndpoints(t, p, EndpointAdded, "foo.c.new")
}

func TestDryRunRefusedCarriesEveryRefusalAndNoChanges(t *testing.T) {
	base := drySet()
	next := at008Next()
	next.Senders[0].Allow = append(next.Senders[0].Allow, "foo.c.*")
	next.Senders[1].Allow = append(next.Senders[1].Allow, "bar.c.lead")
	next.Switches = next.Switches[:3]
	p := DryRun(&base, next, nil)
	if !p.Refused {
		t.Fatal("want refused")
	}
	if len(p.Refusals) != 3 {
		t.Fatalf("refusals = %+v, want 3", p.Refusals)
	}
	for _, r := range p.Refusals {
		if r.Stage != StageValidate {
			t.Errorf("stage = %q, want validate (compile cannot run)", r.Stage)
		}
	}
	if len(p.Receivers)+len(p.Endpoints)+len(p.Revoke)+len(p.FirstCredential) != 0 {
		t.Errorf("a refused plan changes nothing: %+v", p)
	}
}

func TestDryRunNothingInForce(t *testing.T) {
	p := dry(t, nil, at001(), nil)
	wantList(t, "first_credential", p.FirstCredential, "foo.c.core", "foo.c.lead", "foo.c.sdk")
	wantList(t, "revoke", p.Revoke)
	wantEndpoints(t, p, EndpointAdded, "foo.c.core", "foo.c.lead", "foo.c.sdk")
	wantReceivers(t, p, "foo.c.core", Mail, []string{"foo.c.lead"}, nil)
}

func TestDryRunInForceThatDoesNotValidateIsRefused(t *testing.T) {
	bad := at001()
	bad.Senders[0].Allow = []string{"foo.c.*"}
	p := DryRun(&bad, at001(), nil)
	if !p.Refused || len(p.Refusals) != 1 || p.Refusals[0].Stage != StageInForce {
		t.Errorf("plan = %+v", p)
	}
}

func TestSizeCheckAccountJWT(t *testing.T) {
	c, err := Compile(at001())
	if err != nil {
		t.Fatal(err)
	}
	ps := SizeCheck(c, 0, []ServerLimits{{Server: "tiny", MaxAccountJWT: 100}})
	if len(ps) != 1 || !strings.HasPrefix(ps[0].Entry, `account "foo"`) || !strings.Contains(ps[0].Reason, "over the 100 byte limit") {
		t.Errorf("problems = %v", ps)
	}
}

func TestDryRunDoesNotMutateItsInputs(t *testing.T) {
	base, next := drySet(), at008Next()
	servers := []ServerLimits{{Server: "a"}, {Server: "b", MaxConnectLine: 3000}}
	baseCopy, nextCopy := drySet(), at008Next()
	serversCopy := slices.Clone(servers)
	DryRun(&base, next, servers)
	if !reflect.DeepEqual(base, baseCopy) || !reflect.DeepEqual(next, nextCopy) || !reflect.DeepEqual(servers, serversCopy) {
		t.Error("DryRun modified an argument")
	}
}

// reorder returns ls with every slice reversed.
func reorder(ls ListSet) ListSet {
	out := ListSet{Owner: ls.Owner}
	out.Switches = slices.Clone(ls.Switches)
	slices.Reverse(out.Switches)
	for _, s := range ls.Senders {
		s.Allow, s.Deny = slices.Clone(s.Allow), slices.Clone(s.Deny)
		slices.Reverse(s.Allow)
		slices.Reverse(s.Deny)
		out.Senders = append(out.Senders, s)
	}
	slices.Reverse(out.Senders)
	return out
}

func TestDryRunJSONIsDeterministic(t *testing.T) {
	base, next := drySet(), at008Next()
	servers := []ServerLimits{{Server: "a"}, {Server: "b"}}
	marshal := func(p Plan) []byte {
		b, err := json.MarshalIndent(p, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	first := marshal(DryRun(&base, next, servers))
	if !bytes.Equal(first, marshal(DryRun(&base, next, servers))) {
		t.Error("two runs differ")
	}
	rb, rn := reorder(base), reorder(next)
	if !bytes.Equal(first, marshal(DryRun(&rb, rn, []ServerLimits{servers[1], servers[0]}))) {
		t.Error("input order changes the plan")
	}

	// A refused plan too: refusals are sorted, not in input order.
	bad := at008Next()
	bad.Senders[0].Allow = append(bad.Senders[0].Allow, "foo.c.*", "bar.c.x")
	rbad := reorder(bad)
	if !bytes.Equal(marshal(DryRun(&base, bad, nil)), marshal(DryRun(&rb, rbad, nil))) {
		t.Error("input order changes the refusals")
	}
}

func TestDryRunAT008Golden(t *testing.T) {
	base, next := drySet(), at008Next()
	got, err := json.MarshalIndent(DryRun(&base, next, nil), "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	got = append(got, '\n')
	path := filepath.Join("testdata", "dryrun_at008.golden.json")
	if *update {
		if err := os.MkdirAll("testdata", 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, got, 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("%v (run go test -run Golden -update)", err)
	}
	if !bytes.Equal(got, want) {
		t.Errorf("plan differs from %s (run with -update to rewrite):\n%s", path, got)
	}
}

func TestAT008Content(t *testing.T) {
	base, next := drySet(), at008Next()
	p := dry(t, &base, next, nil)
	wantReceivers(t, p, "foo.c.lead", Mail, []string{"foo.c.sdk"}, nil)
	wantReceivers(t, p, "foo.c.core", Mail, nil, []string{"foo.c.sdk"})
	all := []string{"foo.c.core", "foo.c.lead", "foo.c.sdk"}
	wantReceivers(t, p, "foo.c.sdk", Status, nil, all)
	wantEndpoints(t, p, EndpointChanged, all...)
	wantList(t, "revoke", p.Revoke)
	wantList(t, "first_credential", p.FirstCredential)
}

// A configured account JWT limit above the decoder's 1 MiB cap is capped: the server cannot decode a larger token.
func TestServerLimitsAccountJWTCapped(t *testing.T) {
	for _, tc := range []struct{ in, want int }{{0, DefaultMaxAccountJWT}, {4096, 4096}, {DefaultMaxAccountJWT + 1, DefaultMaxAccountJWT}, {8 << 20, DefaultMaxAccountJWT}} {
		if got := (ServerLimits{MaxAccountJWT: tc.in}).accountJWT(); got != tc.want {
			t.Errorf("accountJWT(%d) = %d, want %d", tc.in, got, tc.want)
		}
	}
}

func TestReachOfAndSubject(t *testing.T) {
	c, err := Compile(drySet())
	if err != nil {
		t.Fatal(err)
	}
	r, err := ReachOf(c, "foo.c.core", []string{"foo.c.sdk"})
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"foo.c.sdk"}; !reflect.DeepEqual(r[Status], want) {
		t.Errorf("status reach = %v, want %v", r[Status], want)
	}
	if _, err := ReachOf(c, "foo.c.nobody", nil); err == nil {
		t.Error("unknown sender accepted")
	}
	if got := Subject(Heartbeat, "foo.c.sdk"); got != "agents.hb.foo.c.sdk" {
		t.Errorf("heartbeat subject = %q", got)
	}
	if got := Subject(Mail, "foo.c.sdk"); got != "agents.mail.foo.c.sdk" {
		t.Errorf("mail subject = %q", got)
	}
}
