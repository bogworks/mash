package endpoint

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/jwt/v2"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/bogworks/mash/internal/sap"
	"github.com/bogworks/mash/internal/store"
	"github.com/bogworks/mash/internal/storedmsg"
)

const testDirSubject = "$KV." + store.DirectoryBucket + "."

// adminJS is the administrator's JetStream context.
func (f *fixture) adminJS(t *testing.T) jetstream.JetStream {
	t.Helper()
	js, err := jetstream.New(f.e.Conn(t, f.e.AdminCreds))
	if err != nil {
		t.Fatal(err)
	}
	return js
}

// entryNow is name's directory entry as it is stored now: its value and its signature.
func (f *fixture) entryNow(t *testing.T, name string) (value []byte, sig string) {
	t.Helper()
	s, err := f.adminJS(t).Stream(context.Background(), "KV_"+store.DirectoryBucket)
	if err != nil {
		t.Fatal(err)
	}
	m, err := s.GetLastMsgForSubject(context.Background(), testDirSubject+tkey(name))
	if err != nil {
		t.Fatal(err)
	}
	return m.Data, m.Header.Get(storedmsg.SignatureHeader)
}

// storeEntry stores value at name's key with exactly the headers h.
func (f *fixture) storeEntry(t *testing.T, name string, value []byte, h nats.Header) {
	t.Helper()
	if _, err := f.adminJS(t).PublishMsg(context.Background(), &nats.Msg{Subject: testDirSubject + tkey(name), Header: h, Data: value}); err != nil {
		t.Fatal(err)
	}
}

// putBack has the server send value and sig to name's key as its answer to a request by the endpoint from: a direct get,
// one without headers, or one for its consumer's next message.
func (f *fixture) putBack(t *testing.T, from, name string, value []byte, sig, route string) {
	t.Helper()
	ctx, js := context.Background(), f.adminJS(t)
	nc := f.e.ConnAs(t, f.creds[from], tkey(from))
	inbox := taddr(from).InboxStream()
	seq := func(stream string) uint64 {
		s, err := js.Stream(ctx, stream)
		if err != nil {
			t.Fatal(err)
		}
		return s.CachedInfo().State.LastSeq
	}
	after := func(stream string, n uint64) {
		for end := time.Now().Add(5 * time.Second); seq(stream) <= n; time.Sleep(10 * time.Millisecond) {
			if time.Now().After(end) {
				t.Fatalf("nothing was stored in %s", stream)
			}
		}
	}
	n := seq(inbox)
	if err := nc.PublishMsg(&nats.Msg{Subject: taddr(from).MailSubject(), Header: nats.Header{storedmsg.SignatureHeader: {sig}}, Data: value}); err != nil {
		t.Fatal(err)
	}
	after(inbox, n)
	api, ask := "$JS.API.DIRECT.GET."+inbox, map[string]any{"seq": seq(inbox), "no_hdr": route == "direct, no_hdr"}
	if route == "consumer" {
		api, ask = "$JS.API.CONSUMER.MSG.NEXT."+inbox+"."+store.Consumer, map[string]any{"batch": 1, "expires": 5 * time.Second}
	}
	body, _ := json.Marshal(ask)
	n = seq("KV_" + store.DirectoryBucket)
	if err := nc.PublishRequest(api, testDirSubject+tkey(name), body); err != nil {
		t.Fatal(err)
	}
	after("KV_"+store.DirectoryBucket, n)
}

// An entry that was good once is not good again when it is stored a second time: the key it names stays untrusted, for a
// session that runs and for one that starts afterwards.
func TestOldEntryPutBackIsNotTaken(t *testing.T) {
	setPoll(t, 100*time.Millisecond, time.Hour)
	for _, change := range []string{"replaced", "removed"} {
		for _, route := range []string{"direct", "direct, no_hdr", "consumer"} {
			t.Run(change+", "+route, func(t *testing.T) {
				ctx := context.Background()
				f := newFixture(t, "a", "b", "c")
				_, ev := f.run(t, "a")
				oldValue, oldSig := f.entryNow(t, "b")
				if oldSig == "" {
					t.Fatal("the entry has no signature")
				}
				oldID := identity(t, f.creds["b"])
				nc, subj := f.e.ConnAs(t, f.creds["c"], tkey("c")), taddr("a").MailSubject()
				if change == "removed" {
					if err := f.adm.Deprovision(ctx, taddr("b")); err != nil {
						t.Fatal(err)
					}
				} else {
					_, newUser := f.e.Mint(t, taddr("b"))
					if _, err := f.adm.SetUser(ctx, taddr("b"), f.e.Account, f.users["b"], newUser); err != nil {
						t.Fatal(err)
					}
				}
				f.putBack(t, "c", "b", oldValue, oldSig, route)
				time.Sleep(time.Second)
				h, err := oldID.Sign(subj, []byte("old key"), tkey("b"), time.Now(), "")
				if err != nil {
					t.Fatal(err)
				}
				publishRaw(t, nc, subj, h.Encode(), "old key")
				if got := ev.waitFor(t, 1, 5*time.Second); len(got) == 0 || !strings.Contains(got[0], "old key") || strings.Contains(got[0], "[verified]") {
					t.Fatalf("the running session: %q", got)
				}
				c := f.leanClient(t, "a", ClientOptions{FullDirectory: true, Inbox: true})
				// the server stores a consumer's message at its own subject, so the entry is still the newest one there
				if got, want := hasName(c.Who(), "b"), change == "replaced" && route == "consumer"; got != want {
					t.Errorf("a new session lists the endpoint: %v, want %v", got, want)
				}
				r, err := c.ReadInbox(ctx, InboxQuery{Limit: 5})
				if err != nil {
					t.Fatal(err)
				}
				for _, m := range r.Mail {
					if m.Trust == sap.TrustVerified {
						t.Errorf("a new session shows %q as verified", m.Body)
					}
				}
			})
		}
	}
}

// While one entry is damaged a running session still takes the others' key changes and a new endpoint.
func TestOthersArriveWhileOneEntryIsDamaged(t *testing.T) {
	setPoll(t, 100*time.Millisecond, time.Hour)
	ctx := context.Background()
	f := newFixture(t, "a", "b", "c")
	_, ev := f.run(t, "a")
	f.damageEntry(t, "b")
	creds, newUser := f.e.Mint(t, taddr("c"))
	if _, err := f.adm.SetUser(ctx, taddr("c"), f.e.Account, f.users["c"], newUser); err != nil {
		t.Fatal(err)
	}
	f.creds["c"] = creds
	f.add(t, "d")
	time.Sleep(time.Second)
	for i, n := range []string{"c", "d"} {
		if _, err := f.client(t, n).Send(ctx, tdot("a"), "from "+n, 0); err != nil {
			t.Fatal(err)
		}
		if got := ev.waitFor(t, i+1, 5*time.Second); !strings.Contains(got[i], "from "+n) || !strings.Contains(got[i], "[verified]") {
			t.Errorf("mail from %s: %q", n, got[i])
		}
	}
}

// A directory with entries and none that is usable is one cause, said once with the server's version. One damaged entry
// among good ones is not.
func TestNoUsableEntryNamesTheCause(t *testing.T) {
	ctx := context.Background()
	open := func(t *testing.T, f *fixture) error {
		c, err := OpenClient(ctx, f.cfg("a"))
		if err == nil {
			c.Close()
		}
		return err
	}
	for _, c := range []struct {
		name, want string
		header     func(sig string) nats.Header
	}{
		{"not signed", "not signed yet", func(string) nats.Header { return nil }},
		{"one header more", "does not know the form of the server's answers", func(sig string) nats.Header {
			return nats.Header{storedmsg.SignatureHeader: {sig}, "Nats-Something-New": {"1"}}
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t, "a", "b")
			for _, n := range []string{"a", "b"} {
				v, sig := f.entryNow(t, n)
				f.storeEntry(t, n, v, c.header(sig))
			}
			err := open(t, f)
			if !errors.Is(err, ErrDirectoryUnusable) || !strings.Contains(err.Error(), c.want) ||
				!strings.Contains(err.Error(), "(server "+f.e.Conn(t, f.e.AdminCreds).ConnectedServerVersion()+")") || strings.Contains(err.Error(), "\n") {
				t.Fatalf("open: %v", err)
			}
		})
	}
	t.Run("one of two", func(t *testing.T) {
		f := newFixture(t, "a", "b")
		f.damageEntry(t, "b")
		if err := open(t, f); err != nil {
			t.Fatalf("another endpoint's entry is damaged: %v", err)
		}
		f = newFixture(t, "a", "b")
		f.damageEntry(t, "a")
		if err := open(t, f); !errors.Is(err, ErrRecordDamaged) || errors.Is(err, ErrDirectoryUnusable) {
			t.Fatalf("its own entry is damaged: %v", err)
		}
	})
}

// Whichever key of the account signed a session's credential, the session checks the directory with the same key, so a
// new signing key leaves every entry usable.
func TestEverySignerLeadsToTheSameDirectoryKey(t *testing.T) {
	f := newFixture(t, "a", "b")
	added := f.e.AddSigningKey(t)
	account, err := f.e.AccountKey().Open()
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(f.creds["a"])
	if err != nil {
		t.Fatal(err)
	}
	tok, err := jwt.ParseDecoratedJWT(raw)
	if err != nil {
		t.Fatal(err)
	}
	kp, err := jwt.ParseDecoratedNKey(raw)
	if err != nil {
		t.Fatal(err)
	}
	seed, err := kp.Seed()
	if err != nil {
		t.Fatal(err)
	}
	for name, sign := range map[string]func(*jwt.UserClaims) (string, error){
		"account key":     func(uc *jwt.UserClaims) (string, error) { uc.IssuerAccount = ""; return uc.Encode(account) },
		"signing key":     func(uc *jwt.UserClaims) (string, error) { return uc.Encode(f.e.SigningKey(t)) },
		"new signing key": func(uc *jwt.UserClaims) (string, error) { return uc.Encode(added) },
	} {
		uc, err := jwt.DecodeUserClaims(tok)
		if err != nil {
			t.Fatal(err)
		}
		signed, err := sign(uc)
		if err != nil {
			t.Fatal(err)
		}
		creds, err := jwt.FormatUserConfig(signed, seed)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(f.creds["a"], creds, 0o600); err != nil {
			t.Fatal(err)
		}
		if id := identity(t, f.creds["a"]); id.Account != f.e.Account {
			t.Errorf("%s: account %s", name, id.Account)
		}
		c := f.leanClient(t, "a", ClientOptions{FullDirectory: true})
		if !hasName(c.Who(), "a") || !hasName(c.Who(), "b") {
			t.Errorf("%s: the directory is %+v", name, c.Who())
		}
	}
}
