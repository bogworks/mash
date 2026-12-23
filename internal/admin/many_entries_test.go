package admin_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/nats-io/nkeys"

	"github.com/bogworks/mash/internal/admin"
	"github.com/bogworks/mash/internal/store"
	"github.com/bogworks/mash/internal/testenv"
)

// An endpoint can add keys to the three buckets. A reader of a whole bucket does not ask for them one after the other, and
// a reader of one address asks for none of them.
func TestManyEntriesAreReadTogether(t *testing.T) {
	const n = 1000
	e, a, js := setup(t)
	ctx := context.Background()
	_, user := e.Mint(t, ep(t, "box"))
	if _, err := a.Provision(ctx, ep(t, "box"), user, e.Account, "", admin.Meta{}); err != nil {
		t.Fatal(err)
	}
	for i := range n {
		kp, err := nkeys.CreateUser()
		if err != nil {
			t.Fatal(err)
		}
		pub, _ := kp.PublicKey()
		for _, subj := range []string{store.DirectoryBucket + fmt.Sprintf(".o_dev_z%d", i), store.IssuedBucket + "." + pub, store.RetiredBucket + fmt.Sprintf(".o_dev_z%d", i)} {
			if _, err := js.PublishAsync("$KV."+subj, []byte("{}")); err != nil {
				t.Fatal(err)
			}
		}
	}
	select {
	case <-js.PublishAsyncComplete():
	case <-time.After(30 * time.Second):
		t.Fatal("not stored")
	}

	px := testenv.NewRTTProxy(t, e.URL, 10*time.Millisecond)
	far := *e
	far.URL = px.URL()
	f, err := admin.New(far.Conn(t, e.AdminCreds), e.Owner, e.AccountKey())
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		what  string
		waves int
		read  func() (int, error)
	}{
		{"the directory", 200, func() (int, error) { recs, bad, err := f.List(ctx); return len(recs) + len(bad), err }},
		{"the stored records", 200, func() (int, error) { recs, err := f.StoredRecords(ctx); return len(recs), err }},
		{"the issue record", 400, func() (int, error) { recs, bad, _, err := f.IssuedUnsigned(ctx); return len(recs) + bad, err }},
		{"the audit", 400, func() (int, error) {
			s, err := f.Audit(ctx)
			if len(s.Retired.Markers) != n {
				t.Errorf("%d retired names", len(s.Retired.Markers))
			}
			return len(s.Records) + len(s.BadRecords), err
		}},
		{"one record", 10, func() (int, error) {
			if _, found, err := f.Record(ctx, ep(t, "box")); err != nil || !found {
				return 0, fmt.Errorf("found %v: %w", found, err)
			}
			return n, nil
		}},
	} {
		px.Reset()
		got, err := c.read()
		if err != nil || got < n {
			t.Fatalf("%s: %d %v", c.what, got, err)
		}
		if w := px.Waves(); w > c.waves {
			t.Errorf("%s: %d round trips one after the other for %d entries", c.what, w, n)
		} else {
			t.Logf("%s: %d round trips", c.what, w)
		}
	}
}
