package main

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/bogworks/mash/internal/config"
	"github.com/bogworks/mash/internal/endpoint"
	"github.com/bogworks/mash/internal/sap"
	"github.com/bogworks/mash/internal/store"
)

// oddNames are names that the server stores an entry under and that no endpoint can have. Asked for as they stand, they
// would mean other entries, change the request, have the server close the connection, or get no answer. The last two
// arrive as one name in a list.
var oddNames = []string{"*", ">", "a.*", "a.>", "a~b", "\u00e9", `\u002a`, `x","filter":"$KV.mash-directory.y`, "a'b", "a\x01b", "a\xffb",
	strings.Repeat("x", 256), strings.Repeat("y", 4000), strings.Repeat("z", 4030), "\xff", "\xfe"}

// plant has the server store its answer about a message of the endpoint's own inbox under subj. Everything it does, the
// endpoint's credential may do.
func (d *damageWorld) plant(subj string, hdr nats.Header, body []byte) {
	d.t.Helper()
	nc, err := nats.Connect(d.url, nats.UserCredentials(d.kept), nats.CustomInboxPrefix("_INBOX_x"))
	if err != nil {
		d.t.Fatal(err)
	}
	defer nc.Close()
	last := func(stream string) uint64 {
		s, err := d.js.Stream(d.ctx, stream)
		if err != nil {
			d.t.Fatal(err)
		}
		return s.CachedInfo().State.LastSeq
	}
	grows := func(stream string, from uint64) {
		for end := time.Now().Add(10 * time.Second); last(stream) == from; time.Sleep(20 * time.Millisecond) {
			if time.Now().After(end) {
				d.t.Fatalf("%s: nothing was stored for %s", stream, subj)
			}
		}
	}
	inbox, bucket := d.addr.InboxStream(), "KV_"+strings.Split(subj, ".")[1]
	from := last(inbox)
	if err := nc.PublishMsg(&nats.Msg{Subject: d.addr.MailSubject(), Header: hdr, Data: body}); err != nil {
		d.t.Fatal(err)
	}
	grows(inbox, from)
	ask, err := json.Marshal(map[string]any{"seq": last(inbox)})
	if err != nil {
		d.t.Fatal(err)
	}
	from = last(bucket)
	if err := nc.PublishRequest("$JS.API.DIRECT.GET."+inbox, subj, ask); err != nil {
		d.t.Fatal(err)
	}
	grows(bucket, from)
}

// opens starts a session of name, an endpoint made here.
func (d *damageWorld) opens(name string) {
	d.t.Helper()
	env := map[string]string{"MASH_ENDPOINT": name, "MASH_CREDS": strings.Replace(d.creds(), "acme.demo.bad", name, 1), "MASH_SERVER": d.url, "MASH_DANGEROUSLY_SKIP_NATS_ENCRYPTION": "1"}
	cfg, err := config.Load(config.LookupFromFunc(func(k string) string { return env[k] }), d.t.TempDir())
	if err != nil {
		d.t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(d.ctx, 20*time.Second)
	defer cancel()
	ep, err := endpoint.Open(ctx, cfg)
	if err != nil {
		d.t.Errorf("a session of %s does not start: %v", name, err)
		return
	}
	ep.Close()
}

// Entries under names that no endpoint can have do not stop a command or a session, in whichever list they are.
func TestEntriesUnderOddNamesStopNothing(t *testing.T) {
	for _, bucket := range []string{store.DirectoryBucket, store.IssuedBucket, store.RetiredBucket, store.LeaseBucket} {
		t.Run(bucket, func(t *testing.T) {
			t.Parallel()
			d := newDamageWorld(t)
			d.do("endpoint", "create", "acme.demo.good")
			d.do("endpoint", "create", "acme.demo.old")
			for _, name := range oddNames {
				d.plant("$KV."+bucket+"."+name, nats.Header{"A": {"b"}}, []byte("x"))
			}
			d.opens("acme.demo.good")
			d.do("status")
			d.do("endpoint", "create", "acme.demo.new")
			d.do("endpoint", "delete", "acme.demo.old", "--yes")
			d.damage()
			if out, _ := d.signRecords(); !strings.Contains(out, "Signed 0 now, 2 signed before.") {
				t.Error("the script did not look at every record")
			}
			d.do("endpoint", "delete", "acme.demo.bad", "--yes")
			d.gone(d.key)
			if r := d.run("endpoint", "list"); r.code != 0 || !strings.Contains(r.out, "acme.demo.good") {
				t.Errorf("list: exit %d %q %q", r.code, r.out, r.errs)
			}
			r := d.run("doctor")
			if got := strings.Join(strings.Fields(r.out), " "); r.code != 0 || !strings.Contains(got, "keys ok") {
				t.Errorf("doctor: exit %d %q %q", r.code, r.out, r.errs)
			}
			t.Log("\n" + r.out)
		})
	}
}

// Such an entry in the directory cannot be removed alone, so no command fails because of it, and none sends the
// administrator to a removal that would take out other entries.
func TestAnOddNameInTheDirectoryIsNoFault(t *testing.T) {
	d := newDamageWorld(t)
	for _, name := range oddNames {
		d.plant("$KV."+store.DirectoryBucket+"."+name, nats.Header{"A": {"b"}}, []byte("x"))
	}
	for _, name := range []string{"a/b", strings.Repeat("w", 255)} { // these can be a name: they are damaged records
		d.plant("$KV."+store.DirectoryBucket+"."+name, nats.Header{"A": {"b"}}, []byte("x"))
	}
	s, err := d.js.Stream(d.ctx, "KV_"+store.DirectoryBucket)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteMsg(d.ctx, s.CachedInfo().State.LastSeq); err == nil {
		t.Error("the server deletes one message of the directory: docs/operations.md says that it does not")
	}
	flat := func(s string) string { return strings.Join(strings.Fields(s), " ") }
	if r := d.run("doctor"); r.code != 1 || !strings.Contains(flat(r.out), "; 15 entries with a name that no endpoint can have do no harm") || !strings.Contains(flat(r.out), "2 endpoint records are unreadable") {
		t.Errorf("doctor with two damaged records: exit %d %q %q", r.code, r.out, r.errs)
	}
	if out, code := d.signRecords(); code != 1 || strings.Count(out, "How to remove it") != 2 {
		t.Errorf("the script with two damaged records: exit %d", code)
	}
	for _, name := range []string{"a/b", strings.Repeat("w", 255)} { // as docs/operations.md says
		if err := s.Purge(d.ctx, jetstream.WithPurgeSubject("$KV."+store.DirectoryBucket+"."+name)); err != nil {
			t.Fatal(err)
		}
	}
	out, code := d.signRecords()
	if code != 0 || !strings.Contains(flat(out), "They do no harm. Leave them: ") || !strings.Contains(out, "a~b") || strings.Contains(out, "How to remove it") {
		t.Errorf("the script: exit %d", code)
	}
	r := d.run("endpoint", "list")
	if r.code != 0 || !strings.Contains(flat(r.errs), "skipping directory record a.*: not the name of an endpoint; it does no harm: leave it") {
		t.Errorf("list: exit %d %q", r.code, r.errs)
	}
	r = d.run("doctor")
	if r.code != 0 || !strings.Contains(flat(r.out), "endpoints ok 1 record, 1 inbox; 15 entries with a name that no endpoint can have do no harm") {
		t.Errorf("doctor: exit %d %q %q", r.code, r.out, r.errs)
	}
	t.Log("\n" + r.out)

	// Nor do they count when the directory has no other entry.
	d.do("endpoint", "delete", "acme.demo.bad", "--yes")
	if r := d.run("doctor"); r.code != 0 || !strings.Contains(flat(r.out), "endpoints ok 0 records") {
		t.Errorf("doctor without an endpoint: exit %d %q %q", r.code, r.out, r.errs)
	}
	if r := d.run("status"); r.code != 0 || strings.Contains(r.out+r.errs, "signature") {
		t.Errorf("status without an endpoint: exit %d %q %q", r.code, r.out, r.errs)
	}
}

// Whatever stands in the lease bucket, the commands go on: a name that no endpoint can have, and a value that the KV
// client takes for an answer of the server.
func TestALeaseThatCannotBeReadStopsNothing(t *testing.T) {
	d := newDamageWorld(t)
	d.do("endpoint", "create", "acme.demo.good")
	for _, name := range oddNames {
		d.plant("$KV."+store.LeaseBucket+"."+name, nats.Header{"A": {"b"}}, []byte("x"))
	}
	for _, name := range []string{"acme.demo.bad", "acme.demo.good", "acme.demo.new"} {
		addr, err := sap.ParseAddress(name)
		if err != nil {
			t.Fatal(err)
		}
		d.plant("$KV."+store.LeaseBucket+"."+addr.Flat(), nats.Header{"Status": {"100"}}, nil)
	}
	if r := d.run("endpoint", "list"); r.code != 0 || !strings.Contains(r.out, "acme.demo.good") {
		t.Errorf("list: exit %d %q %q", r.code, r.out, r.errs)
	}
	if r := d.run("endpoint", "show", "acme.demo.bad"); r.code != 0 {
		t.Errorf("show: exit %d %q %q", r.code, r.out, r.errs)
	}
	if r := d.run("doctor"); r.code != 0 || strings.Contains(r.out, "*") {
		t.Errorf("doctor: exit %d %q %q", r.code, r.out, r.errs)
	} else {
		t.Log("\n" + r.out)
	}
	d.do("endpoint", "create", "acme.demo.new")
	d.do("endpoint", "delete", "acme.demo.bad", "--yes")
	d.gone(d.key)
}
