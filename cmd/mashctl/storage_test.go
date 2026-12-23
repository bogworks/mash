package main

import (
	"context"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nkeys"

	"github.com/bogworks/mash/internal/admin"
	"github.com/bogworks/mash/internal/config"
	"github.com/bogworks/mash/internal/ctl"
	"github.com/bogworks/mash/internal/ctlkeys"
	"github.com/bogworks/mash/internal/natsauth"
	"github.com/bogworks/mash/internal/testenv"
)

// keysAccountKey is the account key of the key store ks, as mashctl opens it to sign the directory's entries.
func keysAccountKey(t *testing.T, ks *ctlkeys.Authority) admin.AccountKey {
	t.Helper()
	kp, pub, err := ks.Account()
	if err != nil {
		t.Fatal(err)
	}
	kp.Wipe()
	return admin.AccountKey{Public: pub, Open: func() (nkeys.KeyPair, error) { kp, _, err := ks.Account(); return kp, err }}
}

// makeStorage makes mash's storage on the server nc is connected to, and records the admin user of adminCreds, as
// `mashctl init` does: for tests that need the storage but are not about init.
func makeStorage(t *testing.T, nc *nats.Conn, owner, adminCreds string, key admin.AccountKey) {
	t.Helper()
	a, err := admin.New(nc, owner, key)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := a.Init(ctx); err != nil {
		t.Fatal(err)
	}
	raw, err := config.ReadCredsFile(adminCreds)
	if err != nil {
		t.Fatal(err)
	}
	if err := ctl.RecordAdminCreds(ctx, a, owner, raw); err != nil {
		t.Fatal(err)
	}
}

// makeStorageFor is makeStorage on the server of e, as its admin.
func makeStorageFor(t *testing.T, e *testenv.Env) {
	t.Helper()
	makeStorage(t, e.Conn(t, e.AdminCreds), e.Owner, e.AdminCreds, e.AccountKey())
}

// makeStorage is makeStorage on the server of e, as the admin whose creds are given.
func (e *applyEnv) makeStorage(creds string) {
	e.t.Helper()
	makeStorage(e.t, e.connect(natsauth.UserCredentials(creds)), "alice", creds, keysAccountKey(e.t, e.ks))
}
