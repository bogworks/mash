package storedmsg_test

import (
	"context"
	"errors"
	"testing"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/bogworks/mash/internal/storedmsg"
	"github.com/bogworks/mash/internal/testenv"
)

// A name that means other entries is not asked for: the answer would be about one of them.
func TestStoredReaderAsksForNoWildcard(t *testing.T) {
	ctx := context.Background()
	e := testenv.Start(t)
	nc := e.Conn(t, e.AdminCreds)
	js, err := jetstream.New(nc)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := js.CreateKeyValue(ctx, jetstream.KeyValueConfig{Bucket: "b"}); err != nil {
		t.Fatal(err)
	}
	r := storedmsg.StoredReader{Conn: nc, Bucket: "b", Account: e.Account}
	for _, key := range []string{"*", ">", "a.*", "a.>"} {
		if _, err := r.Newest(ctx, key); !errors.Is(err, storedmsg.ErrWildcard) {
			t.Errorf("Newest(%q): %v", key, err)
		}
		if _, err := r.History(ctx, key); !errors.Is(err, storedmsg.ErrWildcard) {
			t.Errorf("History(%q): %v", key, err)
		}
	}
	if _, err := r.Newest(ctx, "a"); !errors.Is(err, jetstream.ErrKeyNotFound) {
		t.Errorf("Newest(a): %v", err)
	}
}
