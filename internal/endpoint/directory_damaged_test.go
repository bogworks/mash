package endpoint

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/bogworks/mash/internal/sap"
	"github.com/bogworks/mash/internal/store"
)

// damageEntry stores a message at name's directory key that is no entry: the current value with a server's header.
func (f *fixture) damageEntry(t *testing.T, name string) {
	t.Helper()
	f.damageAfter(t, name, func() error { return nil })
}

// damageAfter is damageEntry with the value the key had before change.
func (f *fixture) damageAfter(t *testing.T, name string, change func() error) {
	t.Helper()
	ctx := context.Background()
	js, err := jetstream.New(f.e.Conn(t, f.e.AdminCreds))
	if err != nil {
		t.Fatal(err)
	}
	kv, err := js.KeyValue(ctx, store.DirectoryBucket)
	if err != nil {
		t.Fatal(err)
	}
	rec, err := kv.Get(ctx, tkey(name))
	if err != nil {
		t.Fatal(err)
	}
	if err := change(); err != nil {
		t.Fatal(err)
	}
	if _, err := js.PublishMsg(ctx, &nats.Msg{Subject: "$KV." + store.DirectoryBucket + "." + tkey(name),
		Header: nats.Header{"Nats-Stream": {"s"}}, Data: rec.Value()}); err != nil {
		t.Fatal(err)
	}
}

// One damaged directory entry does not stop a client that reads only the records it needs: the other senders' mail
// is listed as before and the mail of the endpoint whose entry is damaged is not verified.
func TestListingWithOneDamagedDirectoryEntry(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t, "a", "b", "c")
	for _, n := range []string{"b", "c"} {
		if _, err := f.client(t, n).Send(ctx, tdot("a"), "from "+n, 0); err != nil {
			t.Fatal(err)
		}
	}
	f.damageEntry(t, "b")
	r, err := f.leanClient(t, "a", ClientOptions{Inbox: true}).ReadInbox(ctx, InboxQuery{Limit: 20})
	if err != nil {
		t.Fatal(err)
	}
	if r.Partial || r.State.Total != 2 || len(r.Mail) != 2 {
		t.Fatalf("listing %+v", r)
	}
	got := map[string]sap.Trust{}
	for _, m := range r.Mail {
		got[string(m.Body)] = m.Trust
	}
	if got["from c"] != sap.TrustVerified || got["from b"] != sap.TrustUnknownSigner {
		t.Fatalf("labels %v", got)
	}
}

// A key that was replaced or removed does not stay trusted when the entry is damaged right after the change.
func TestOldKeyIsDroppedWhenTheEntryIsDamaged(t *testing.T) {
	setPoll(t, 100*time.Millisecond, time.Hour)
	for _, change := range []string{"replaced", "removed"} {
		t.Run(change, func(t *testing.T) {
			ctx := context.Background()
			f := newFixture(t, "a", "b", "c")
			_, ev := f.run(t, "a")
			subj := taddr("a").MailSubject()
			nc, id := f.e.ConnAs(t, f.creds["b"], tkey("b")), identity(t, f.creds["b"])
			send := func(body string) {
				t.Helper()
				h, err := id.Sign(subj, []byte(body), tkey("b"), time.Now(), "")
				if err != nil {
					t.Fatal(err)
				}
				publishRaw(t, nc, subj, h.Encode(), body)
			}
			send("before")
			if got := ev.waitFor(t, 1, 5*time.Second); !strings.Contains(got[0], "[verified]") {
				t.Fatalf("event %s", got[0])
			}
			_, newUser := f.e.Mint(t, taddr("b"))
			f.damageAfter(t, "b", func() error {
				if change == "removed" {
					return f.adm.Deprovision(ctx, taddr("b"))
				}
				_, err := f.adm.SetUser(ctx, taddr("b"), f.e.Account, f.users["b"], newUser)
				return err
			})
			time.Sleep(time.Second)
			send("after")
			if got := ev.waitFor(t, 2, 5*time.Second); !strings.Contains(got[1], "after") || strings.Contains(got[1], "[verified]") {
				t.Fatalf("event %s", got[1])
			}
		})
	}
}

// A read that fails is not a damaged entry: it is an error, and the listing says so.
func TestFailedDirectoryReadIsAnError(t *testing.T) {
	f := newFixture(t, "a", "b")
	c := f.leanClient(t, "a", ClientOptions{Inbox: true})
	setFetchHook(t, func(string) error { return errors.New("timeout") })
	r := c.fetchRecord(context.Background(), tkey("b"))
	if r.err == nil || r.gone || r.bad {
		t.Fatalf("a failed read: %+v", r)
	}
	fetchRecordHook.Store(nil)
	f.damageEntry(t, "b")
	r = c.fetchRecord(context.Background(), tkey("b"))
	if r.err == nil || !r.gone || !r.bad {
		t.Fatalf("a damaged entry: %+v", r)
	}
}

// A message without a sender header is refused with the default settings, a server's JSON answer like any other.
func TestServerAnswerWithoutSenderIsRefusedByDefault(t *testing.T) {
	f := newFixture(t, "a", "b")
	cfg := f.cfgState("a", t.TempDir(), false)
	_, ev, _ := serveCfg(t, cfg)
	nc := f.e.ConnAs(t, f.creds["b"], tkey("b"))
	if err := nc.PublishRequest("$JS.API.STREAM.INFO.KV_"+store.DirectoryBucket, taddr("a").MailSubject(), nil); err != nil {
		t.Fatal(err)
	}
	waitRefused(t, cfg, 1)
	if _, err := f.client(t, "b").Send(context.Background(), tdot("a"), "mail", 0); err != nil {
		t.Fatal(err)
	}
	if got := ev.waitFor(t, 1, 5*time.Second); len(got) != 1 || !strings.Contains(got[0], "mail") || strings.Contains(got[0], "stream_info_response") {
		t.Fatalf("events %q", got)
	}
}
