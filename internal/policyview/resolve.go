package policyview

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/bogworks/mash/internal/config"
	"github.com/bogworks/mash/internal/store"
	"github.com/bogworks/mash/internal/storedmsg"
)

// warnOut is where a directory record that fails store.ParseRecord is reported: the record is skipped, never fatal and
// never silent (one rule for every directory reader). Tests replace it.
var warnOut io.Writer = os.Stderr

// DirectoryResolver returns a ResolveAddress that reads mash's directory records: a record's user is the endpoint's
// user public key, and its address is the three-part owner.group.instance of its address. The key-to-address map is read over nc and
// kept for ttl (zero means ten seconds), so a burst of requests reads the directory once. account is
// the account's public key, which every record is signed with; it comes from the caller's own files.
func DirectoryResolver(nc *nats.Conn, account string, ttl time.Duration) func(ctx context.Context, userPub string) (string, bool, error) {
	if ttl <= 0 {
		ttl = 10 * time.Second
	}
	var (
		mu     sync.Mutex
		at     time.Time
		byKey  map[string]string
		warned = map[string]string{} // key -> the error last reported, so a reload does not repeat it
	)
	return func(ctx context.Context, userPub string) (string, bool, error) {
		mu.Lock()
		defer mu.Unlock()
		if byKey == nil || time.Since(at) > ttl {
			m, err := readAddresses(ctx, nc, account, func(key string, err error) {
				if warned[key] != err.Error() {
					warned[key] = err.Error()
					fmt.Fprintf(warnOut, "mash: warning: skipping directory record %s: %v\n", config.Clean(key), err)
				}
			})
			if err != nil {
				return "", false, err
			}
			byKey, at = m, time.Now()
		}
		a, ok := byKey[userPub]
		return a, ok, nil
	}
}

func readAddresses(ctx context.Context, nc *nats.Conn, account string, bad func(key string, err error)) (map[string]string, error) {
	js, err := jetstream.New(nc)
	if err != nil {
		return nil, err
	}
	kv, err := js.KeyValue(ctx, store.DirectoryBucket)
	if err != nil {
		return nil, err
	}
	keys, err := kv.Keys(ctx)
	if err != nil {
		if err == jetstream.ErrNoKeysFound {
			return map[string]string{}, nil
		}
		return nil, err
	}
	out := make(map[string]string, len(keys))
	ambiguous := map[string]bool{}
	for _, k := range keys {
		m, err := storedmsg.Request(ctx, nc, "$JS.API.DIRECT.GET.KV_"+store.DirectoryBucket+".$KV."+store.DirectoryBucket+"."+k, nil)
		if err != nil {
			return nil, err
		}
		e, err := storedmsg.ReadEntry(m, store.DirectoryBucket, k, account)
		if errors.Is(err, storedmsg.ErrNotEntry) {
			bad(k, err)
			continue
		}
		if err == nil && e.Deleted || errors.Is(err, jetstream.ErrKeyNotFound) {
			continue // a key deleted since the listing
		}
		if err != nil {
			return nil, err
		}
		rec, err := store.ParseRecord(k, e.Value)
		if err != nil {
			bad(k, err)
			continue
		}
		id, err := rec.Address()
		if err != nil {
			continue
		}
		if prev, dup := out[rec.User]; dup && prev != id.String() {
			ambiguous[rec.User] = true // one key under two addresses names no one
		}
		out[rec.User] = id.String()
	}
	for u := range ambiguous {
		delete(out, u)
	}
	return out, nil
}
