package endpoint

import (
	"context"
	"testing"
	"time"

	"github.com/bogworks/mash/internal/admin"
	"github.com/bogworks/mash/internal/sap"
)

// A directory load installs the sender between classify's first look and the end of reloadSender.
// NEEDS A NATS SERVER (testenv.Start, in process).
func TestClassifySenderInstalledByALoad(t *testing.T) {
	for _, c := range []struct {
		name  string
		newer string // "": the load is made before reloadSender's read; else after it, with a newer record
		want  sap.Trust
	}{
		{"before the read", "", sap.TrustVerified},
		{"newer revision, same key", "same key", sap.TrustVerified},
		{"newer revision, other key", "other key", sap.TrustUnknownSigner},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t, "a", "b")
			a := f.client(t, "a")
			a.mu.Lock() // the cache predates the sender
			delete(a.byUser, a.dir[tkey("b")].User)
			delete(a.dir, tkey("b"))
			delete(a.dirRev, tkey("b"))
			a.mu.Unlock()
			ctx := context.Background()
			load := func() {
				if err := a.loadDirectory(ctx); err != nil {
					t.Error(err)
				}
			}
			if c.newer == "" {
				h := func(key string) error {
					if key == tkey("b") {
						fetchRecordHook.Store(nil) // the load reads records too
						load()
					}
					return nil
				}
				fetchRecordHook.Store(&h)
				t.Cleanup(func() { fetchRecordHook.Store(nil) })
			} else {
				setAfterFetchHook(t, func(key string) {
					if key != tkey("b") {
						return
					}
					afterFetchRecordHook.Store(nil)
					if c.newer == "same key" { // a newer revision of the same key
						role := "newer"
						if _, err := f.adm.SetMeta(ctx, taddr("b"), admin.MetaUpdate{Role: &role}); err != nil {
							t.Error(err)
						}
					} else if _, err := f.adm.SetUser(ctx, taddr("b"), f.e.Account, f.users["b"],
						newFormIdentity(t).User); err != nil {
						t.Error(err)
					}
					load()
				})
			}
			subj, body := taddr("a").MailSubject(), []byte("hello")
			h, err := identity(t, f.creds["b"]).Sign(subj, body, tkey("b"), time.Now(), "")
			if err != nil {
				t.Fatal(err)
			}
			if _, trust, _, ok := a.classify(subj, []string{h.Encode()}, body, time.Now()); !ok || trust != c.want {
				t.Errorf("classify: %v, ok %v; want %v", trust, ok, c.want)
			}
		})
	}
}
