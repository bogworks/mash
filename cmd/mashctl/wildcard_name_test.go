package main

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/nats.go"

	"github.com/bogworks/mash/internal/sap"
	"github.com/bogworks/mash/internal/store"
)

// wildcardNames are names that the server stores an entry under and that mean other entries when they are asked for.
var wildcardNames = []string{"*", ">", "a.*", "a.>"}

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

// Entries under names that mean other entries do not stop a command, in whichever list they are.
func TestEntriesNamedWithAWildcardStopNothing(t *testing.T) {
	for _, bucket := range []string{store.DirectoryBucket, store.IssuedBucket, store.RetiredBucket} {
		t.Run(bucket, func(t *testing.T) {
			d := newDamageWorld(t)
			d.do("endpoint", "create", "acme.demo.good")
			d.do("endpoint", "create", "acme.demo.old")
			for _, name := range wildcardNames {
				d.plant("$KV."+bucket+"."+name, nats.Header{"A": {"b"}}, []byte("x"))
			}
			d.do("endpoint", "delete", "acme.demo.old", "--yes")
			d.damage()
			if out, _ := d.signRecords(); !strings.Contains(out, "Signed 0 now, 1 signed before.") {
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
func TestAWildcardNameInTheDirectoryIsNoFault(t *testing.T) {
	d := newDamageWorld(t)
	for _, name := range wildcardNames {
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
	out, code := d.signRecords()
	if code != 0 || !strings.Contains(flat(out), "Leave them: *, >, a.*, a.>") || strings.Contains(out, "How to remove it") {
		t.Errorf("the script: exit %d", code)
	}
	r := d.run("endpoint", "list")
	if r.code != 0 || !strings.Contains(flat(r.errs), "skipping directory record a.*: not the name of an endpoint; it does no harm and cannot be removed by itself: leave it") {
		t.Errorf("list: exit %d %q", r.code, r.errs)
	}
	r = d.run("doctor")
	if r.code != 0 || !strings.Contains(flat(r.out), "endpoints ok 1 record, 1 inbox; 4 with * or > in the name do no harm") {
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

// Whatever stands in the lease bucket, the commands go on: a name that means other entries, and a value that the KV
// client takes for an answer of the server.
func TestALeaseThatCannotBeReadStopsNothing(t *testing.T) {
	d := newDamageWorld(t)
	d.do("endpoint", "create", "acme.demo.good")
	for _, name := range wildcardNames {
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
