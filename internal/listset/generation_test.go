package listset

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/nats-io/jwt/v2"
)

func based(ls ListSet, base uint64) ListSet { ls.Base = base; return ls }

// recv derives the received bytes from a list set: a deterministic encoding, so the bytes relate to the submission.
func recv(ls ListSet) []byte {
	b, err := json.Marshal(ls)
	if err != nil {
		panic(err)
	}
	return b
}

// AT-016: a list set based on N-1 (or N+1) when N is in force is refused; nothing is returned.
func TestAT016_StaleBaseRefused(t *testing.T) {
	inForce := Record{Generation: 5, Content: DigestListSet(at001()), Signed: Digest{1}}
	for _, base := range []uint64{4, 6, 0} {
		rec, c, err := Accept(inForce, based(at001(), base), recv(based(at001(), base)))
		if rec != (Record{}) || c != nil {
			t.Fatalf("base %d: Accept returned output for a stale list set", base)
		}
		var se *StaleBaseError
		if !errors.As(err, &se) || se.Stated != base || se.InForce != 5 {
			t.Fatalf("base %d: want *StaleBaseError{%d, 5}, got %v", base, base, err)
		}
		if !errors.Is(err, ErrStaleBase) {
			t.Fatalf("base %d: error does not match ErrStaleBase", base)
		}
	}
}

// The base is judged before the list set is validated: a bad list set on a stale base is a stale base error.
func TestAccept_StaleBaseBeforeValidation(t *testing.T) {
	ls := at001()
	ls.Owner = ""
	ls.Base = 3
	if _, _, err := Accept(Record{Generation: 1}, ls, recv(ls)); !errors.Is(err, ErrStaleBase) {
		t.Fatalf("want ErrStaleBase, got %v", err)
	}
}

func TestAccept_FirstAndChain(t *testing.T) {
	rec, c, err := Accept(Record{}, at001(), recv(at001()))
	if err != nil || c == nil {
		t.Fatalf("first acceptance: %v", err)
	}
	if rec.Generation != 1 || rec.Content != DigestListSet(at001()) || rec.Received != sha256.Sum256(recv(at001())) || rec.Signed != DigestCompiled(c) || rec.Content.IsZero() || rec.Received.IsZero() || rec.Signed.IsZero() {
		t.Fatalf("unexpected first record %+v", rec)
	}
	// Each submission changes the content (identical content is refused as unchanged, ADR 0119), so alternate two sets.
	for want := uint64(2); want <= 4; want++ {
		ls := at003Deny()
		if want%2 == 1 {
			ls = at001()
		}
		next, _, err := Accept(rec, based(ls, rec.Generation), recv(based(ls, rec.Generation)))
		if err != nil {
			t.Fatal(err)
		}
		if next.Generation != want {
			t.Fatalf("generation %d, want %d", next.Generation, want)
		}
		if next.Content == rec.Content {
			t.Fatal("content digest should change with the base")
		}
		rec = next
	}
	// A repeat of the generation just replaced is now stale.
	if _, _, err := Accept(rec, based(at001(), rec.Generation-1), recv(at001())); !errors.Is(err, ErrStaleBase) {
		t.Fatalf("want ErrStaleBase, got %v", err)
	}
}

func TestAccept_ValidationFailureReturnsNoRecord(t *testing.T) {
	ls := at001()
	ls.Senders[0].Allow = append(ls.Senders[0].Allow, "foo.c.*")
	ls.Base = 2
	rec, c, err := Accept(Record{Generation: 2}, ls, recv(ls))
	var ve *ValidationError
	if !errors.As(err, &ve) || rec != (Record{}) || c != nil {
		t.Fatalf("want a ValidationError and no record, got %v %+v %v", err, rec, c)
	}
	if errors.Is(err, ErrStaleBase) {
		t.Fatal("a validation error must not match ErrStaleBase")
	}
}

func TestAccept_GenerationOverflow(t *testing.T) {
	rec, c, err := Accept(Record{Generation: math.MaxUint64}, based(at001(), math.MaxUint64), recv(at001()))
	if !errors.Is(err, ErrGenerationOverflow) || rec != (Record{}) || c != nil {
		t.Fatalf("want ErrGenerationOverflow, got %v", err)
	}
}

func TestDigest_String(t *testing.T) {
	s := DigestListSet(at001()).String()
	if !strings.HasPrefix(s, "sha256:") || len(s) != len("sha256:")+64 {
		t.Fatalf("bad digest string %q", s)
	}
}

func TestDigestListSet_OrderInsensitive(t *testing.T) {
	a := at003Deny()
	a.Senders[0].Allow = []string{"foo.c.lead", "foo.c.core"}
	want := DigestListSet(a)

	b := at003Deny()
	b.Senders[0].Allow = []string{"foo.c.core", "foo.c.lead"}
	b.Switches[0], b.Switches[len(b.Switches)-1] = b.Switches[len(b.Switches)-1], b.Switches[0]
	b.Senders[0], b.Senders[3] = b.Senders[3], b.Senders[0]
	if got := DigestListSet(b); got != want {
		t.Fatalf("reordering changed the digest: %v != %v", got, want)
	}
	if DigestListSet(a) != want {
		t.Fatal("digest not stable")
	}
	// Digesting must not reorder the caller's lists.
	if a.Senders[0].Allow[0] != "foo.c.lead" {
		t.Fatal("DigestListSet changed its input")
	}
}

func TestDigestListSet_ChangesWithAnyEntry(t *testing.T) {
	base := DigestListSet(at003Deny())
	cases := map[string]func(*ListSet){
		"base":          func(l *ListSet) { l.Base = 1 },
		"owner":         func(l *ListSet) { l.Owner = "bar" },
		"switch value":  func(l *ListSet) { l.Switches[0].Switch = Closed },
		"switch verb":   func(l *ListSet) { l.Switches[0].Verb = Status },
		"switch group":  func(l *ListSet) { l.Switches[0].Group = "foo.e" },
		"sender":        func(l *ListSet) { l.Senders[1].Sender = "foo.c.other" },
		"extra sender":  func(l *ListSet) { l.Senders = append(l.Senders, SenderLists{Sender: "foo.c.new"}) },
		"allow entry":   func(l *ListSet) { l.Senders[1].Allow = []string{"foo.c.core"} },
		"deny entry":    func(l *ListSet) { l.Senders[0].Deny = []string{"foo.c.lead"} },
		"deny to allow": func(l *ListSet) { l.Senders[0].Allow, l.Senders[0].Deny = l.Senders[0].Deny, nil },
		"moved entry": func(l *ListSet) {
			l.Senders[1].Allow = []string{"foo.c.sdk"}
			l.Senders[2].Allow = nil
		},
	}
	for name, mut := range cases {
		t.Run(name, func(t *testing.T) {
			ls := at003Deny()
			mut(&ls)
			if DigestListSet(ls) == base {
				t.Fatal("digest did not change")
			}
		})
	}
}

func TestDigestCompiled(t *testing.T) {
	c1, err := Compile(at001())
	if err != nil {
		t.Fatal(err)
	}
	c2, _ := Compile(at001())
	if DigestCompiled(c1) != DigestCompiled(c2) || DigestCompiled(c1).IsZero() {
		t.Fatal("compiled digest not deterministic")
	}

	// A different exception (a different endpoint template) differs.
	ls := at001()
	ls.Senders[1].Allow = []string{"foo.c.sdk"}
	c3, err := Compile(ls)
	if err != nil {
		t.Fatal(err)
	}
	if DigestCompiled(c3) == DigestCompiled(c1) {
		t.Fatal("digest did not change when an exception changed")
	}

	// Endpoint order and line order do not matter; a changed template line does.
	c4, _ := Compile(at003Deny())
	d := DigestCompiled(c4)
	c4.Endpoints[0], c4.Endpoints[1] = c4.Endpoints[1], c4.Endpoints[0]
	if DigestCompiled(c4) != d {
		t.Fatal("endpoint order changed the digest")
	}
	slices.Reverse(c4.Endpoints[0].Permissions.Pub.Allow)
	if DigestCompiled(c4) != d {
		t.Fatal("line order changed the digest")
	}
	c4.Endpoints[0].Permissions.Pub.Allow = append(c4.Endpoints[0].Permissions.Pub.Allow, "x.y")
	if DigestCompiled(c4) == d {
		t.Fatal("template change did not change the digest")
	}
	_ = DigestCompiled(nil)
}

func TestDigestCompiled_Pinned(t *testing.T) {
	c, err := Compile(at001())
	if err != nil {
		t.Fatal(err)
	}
	// Pinned: the digest of a normal Compile output under the per-endpoint encoding (mash.compiled.v2).
	if got, want := DigestCompiled(c).String(), "sha256:18a74d2c4bd35a6f0dc2a20bc7715ab5d3e3742e720202668dbb76f0159b82e1"; got != want {
		t.Fatalf("digest of a normal Compile output changed: %s", got)
	}
	d := DigestCompiled(c)
	c.Endpoints[0].Permissions.Resp = &jwt.ResponsePermission{MaxMsgs: 1}
	d2 := DigestCompiled(c)
	if d2 == d {
		t.Fatal("a response permission did not change the digest")
	}
	c.Endpoints[0].Permissions.Resp = &jwt.ResponsePermission{MaxMsgs: 2}
	if DigestCompiled(c) == d2 {
		t.Fatal("a different response permission did not change the digest")
	}
	// The endpoint name is covered too.
	c2, _ := Compile(at001())
	c3 := cloneEndpoints(c2)
	c3.Endpoints[0].Name = "other"
	if DigestCompiled(c3) == DigestCompiled(c2) {
		t.Fatal("endpoint name not covered")
	}
}

func TestAccept_ReceivedDigests(t *testing.T) {
	a1, _, err := Accept(Record{}, at001(), []byte("encoding one"))
	if err != nil {
		t.Fatal(err)
	}
	a2, _, _ := Accept(Record{}, at001(), []byte("encoding one"))
	if a1.Received != a2.Received || a1.Received != sha256.Sum256([]byte("encoding one")) || a1.Received.IsZero() {
		t.Fatal("same bytes must give the same Received, the SHA-256 of the bytes")
	}
	b, _, _ := Accept(Record{}, at001(), []byte("encoding two"))
	if b.Received == a1.Received {
		t.Fatal("different bytes must give a different Received")
	}
	if b.Content != a1.Content || b.Content != DigestListSet(at001()) {
		t.Fatal("same content must give the same Content whatever the bytes")
	}
}

// Nil or empty received bytes are refused by Accept, which returns nothing.
func TestAccept_NoReceivedBytesRefused(t *testing.T) {
	for name, b := range map[string][]byte{"nil": nil, "empty": {}} {
		rec, c, err := Accept(Record{}, at001(), b)
		if !errors.Is(err, ErrNoReceivedBytes) || rec != (Record{}) || c != nil {
			t.Fatalf("%s: want ErrNoReceivedBytes and no output, got %v %+v %v", name, err, rec, c)
		}
	}
	// The base is judged first: a stale base with no bytes is a stale base error.
	if _, _, err := Accept(Record{Generation: 1}, based(at001(), 0), nil); !errors.Is(err, ErrStaleBase) {
		t.Fatalf("want ErrStaleBase, got %v", err)
	}
	// Bytes are checked before compiling: no bytes on an invalid list set reports the missing bytes.
	bad := at001()
	bad.Owner = ""
	if _, _, err := Accept(Record{}, bad, nil); !errors.Is(err, ErrNoReceivedBytes) {
		t.Fatalf("want ErrNoReceivedBytes, got %v", err)
	}
}

// A submission with the content in force is refused as unchanged: no record, no compiled output, and it does not
// matter how the entries are ordered or encoded (so Received differs while the content does not).
func TestAccept_SameContentRefusedAsUnchanged(t *testing.T) {
	rec, _, err := Accept(Record{}, at001(), recv(at001()))
	if err != nil {
		t.Fatal(err)
	}
	same := based(at001(), 1)
	reordered := based(at001(), 1)
	reordered.Switches = append([]SwitchEntry(nil), reordered.Switches...)
	for i, j := 0, len(reordered.Switches)-1; i < j; i, j = i+1, j-1 {
		reordered.Switches[i], reordered.Switches[j] = reordered.Switches[j], reordered.Switches[i]
	}
	reordered.Senders = []SenderLists{at001().Senders[2], at001().Senders[1], at001().Senders[0]}
	if sha256.Sum256(recv(reordered)) == sha256.Sum256(recv(same)) {
		t.Fatal("the reordered submission should have different bytes")
	}
	for name, ls := range map[string]ListSet{"same": same, "reordered": reordered} {
		got, gc, err := Accept(rec, ls, recv(ls))
		if got != (Record{}) || gc != nil {
			t.Fatalf("%s: Accept returned output for unchanged content", name)
		}
		var ue *UnchangedError
		if !errors.Is(err, ErrUnchanged) || !errors.As(err, &ue) || ue.InForce != 1 {
			t.Fatalf("%s: want *UnchangedError{1}, got %v", name, err)
		}
		if errors.Is(err, ErrStaleBase) {
			t.Fatalf("%s: an unchanged error must not match ErrStaleBase", name)
		}
	}
}

// A first submission is not unchanged, and a content change still gets the next generation.
func TestAccept_ChangedContentStillAccepted(t *testing.T) {
	first, _, err := Accept(Record{}, at001(), recv(at001()))
	if err != nil || first.Generation != 1 {
		t.Fatalf("first: %+v %v", first, err)
	}
	next := based(at003Deny(), 1)
	got, c, err := Accept(first, next, recv(next))
	if err != nil || c == nil || got.Generation != 2 {
		t.Fatalf("changed content: %+v %v", got, err)
	}
}

// The rule (#2394): a change to Compile that alters the compiled output of any list set changes the digest the stored
// generation signed, so every apply after an upgrade refuses it (the stored list set no longer digests to its
// record) and no command re-records it. A change that alters the digested content (the lines, the names, the response
// permission) of anything Compile compiled before must therefore not happen; reordering lines does not change the
// digest. This pins the digest of the compiled output of every case of the AT-004 corpus and of list sets built
// through the group-file path (Lower, then Compile). Add a new case by appending its line to the golden file by hand;
// do not run -update for that, it rewrites every digest. -update is for a new digest domain (a new "mash.compiled.vN"
// and the migration that goes with it), never to quiet the test.
func TestCompiledDigestsOfTheCorpusArePinned(t *testing.T) {
	type pinned struct{ name, digest string }
	var got []pinned
	pin := func(name string, ls ListSet) {
		out, err := Compile(ls)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		got = append(got, pinned{name, fmt.Sprint(DigestCompiled(out))})
	}
	for _, c := range corpus() {
		pin(c.name, c.ls)
	}
	eps := []string{"acme.dev.alice", "acme.qa.carol", "acme.ops.bob"}
	rule := func(eff RuleEffect, from, to string, vs ...Verb) FileRule {
		return FileRule{Verbs: vs, From: from, To: to, Effect: eff}
	}
	groupCases := []struct {
		name string
		g    GroupFile
	}{
		{"group file: allow and deny across groups, a heartbeat deny", GroupFile{Owner: "acme", Rules: []FileRule{
			rule(Allow, "dev", "qa", Mail, Prompt),
			rule(Allow, "qa", "ops", Mail, Status),
			rule(Allow, "ops", "dev", Mail),
			rule(Deny, "dev", "ops", Heartbeat),
			rule(Deny, "qa", "dev", Prompt),
		}}},
		{"group file: star from, star to, allow and deny exceptions", GroupFile{Owner: "acme",
			Rules: []FileRule{rule(Allow, "*", "dev", Mail), rule(Allow, "ops", "*", Status, Heartbeat)},
			Exceptions: []FileException{
				{From: "acme.qa.carol", To: "acme.ops.bob", Effect: ExceptionAllow},
				{From: "acme.dev.alice", To: "acme.qa.carol", Effect: ExceptionDeny},
			}}},
		{"group file: one group left uncovered", GroupFile{Owner: "acme", Rules: []FileRule{
			rule(Allow, "dev", "ops", Mail),
			rule(Allow, "ops", "dev", Mail, Prompt),
		}}},
	}
	for _, c := range groupCases {
		ls, err := Lower(c.g, eps)
		if err != nil {
			t.Fatalf("%s: lower: %v", c.name, err)
		}
		pin(c.name, ls)
	}

	path := filepath.Join("testdata", "compiled_digests.golden.txt")
	if *update {
		var b strings.Builder
		for _, p := range got {
			fmt.Fprintf(&b, "%s\t%s\n", p.name, p.digest)
		}
		if err := os.WriteFile(path, []byte(b.String()), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("%v (run go test ./internal/listset -run CompiledDigests -update)", err)
	}
	want := map[string]string{}
	for _, line := range strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n") {
		name, digest, ok := strings.Cut(line, "\t")
		if !ok {
			t.Fatalf("golden line without a tab: %q", line)
		}
		want[name] = digest
	}
	seen := map[string]bool{}
	for _, p := range got {
		seen[p.name] = true
		w, ok := want[p.name]
		switch {
		case !ok:
			t.Errorf("%q is not in the golden file: append its line by hand, do not run -update (it rewrites every digest):\n%s\t%s", p.name, p.name, p.digest)
		case w != p.digest:
			t.Errorf("compiled output of %s now digests differently: a compiler change must keep the digest (#2394)\nwant %s\ngot  %s", p.name, w, p.digest)
		}
	}
	for name := range want {
		if !seen[name] {
			t.Errorf("golden line %q has no case", name)
		}
	}
}
