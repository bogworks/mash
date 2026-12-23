package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/nats-io/nats.go"

	"github.com/bogworks/mash/internal/apply"
)

// loneServer makes the account reads of the rest of the test end with the test server's reply. The real ones wait a
// fixed time for further servers (5 s for the stored record, 2 s for the applied one), which a server that is alone
// does not have. It is for a test on one real server that does not check those waits; TestKeyRevokedAtReadWindow and
// the tests of internal/apply do.
func loneServer(t *testing.T) {
	t.Helper()
	prev := accountResolver
	t.Cleanup(func() { accountResolver = prev })
	accountResolver = func(nc *nats.Conn, servers int) apply.Resolver {
		return loneResolver{apply.NATS{Conn: nc, Inventory: servers}}
	}
}

type loneResolver struct{ apply.NATS }

func (r loneResolver) LookupAll(ctx context.Context, account string, _ int) ([]string, error) {
	return r.NATS.LookupAll(ctx, account, 1)
}

func (r loneResolver) AppliedAll(ctx context.Context, account string) (map[string]apply.Applied, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	msg, err := r.Conn.RequestWithContext(ctx, fmt.Sprintf("$SYS.REQ.ACCOUNT.%s.INFO", account), nil)
	if err != nil {
		return nil, err
	}
	var info struct {
		Server struct{ Name, ID string }
		Data   struct{ JWT string }
	}
	if err := json.Unmarshal(msg.Data, &info); err != nil {
		return nil, err
	}
	if info.Server.ID == "" || info.Data.JWT == "" {
		return nil, errors.New("the test server gave no account record")
	}
	return map[string]apply.Applied{info.Server.ID: {Name: info.Server.Name, JWT: info.Data.JWT}}, nil
}
