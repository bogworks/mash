package main

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/nats.go"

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
			if got := strings.Join(strings.Fields(r.out), " "); !strings.Contains(got, "keys ok") {
				t.Errorf("doctor: exit %d %q %q", r.code, r.out, r.errs)
			}
			t.Log("\n" + r.out)
		})
	}
}
