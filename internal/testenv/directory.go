package testenv

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/bogworks/mash/internal/admin"
	"github.com/bogworks/mash/internal/store"
	"github.com/bogworks/mash/internal/storedmsg"
)

// envs is every running Env by its server's URL.
var envs sync.Map

// Directory is the directory bucket of the test server js is connected to, whose Create, Put and Update sign the entry
// as mashctl does. js.KeyValue gives the plain bucket, whose entries no reader takes.
func Directory(ctx context.Context, js jetstream.JetStream) (jetstream.KeyValue, error) {
	return Signed(ctx, js, store.DirectoryBucket)
}

// Signed is Directory for another bucket whose entries mashctl signs.
func Signed(ctx context.Context, js jetstream.JetStream, bucket string) (jetstream.KeyValue, error) {
	e, ok := envs.Load(js.Conn().ConnectedUrl())
	if !ok {
		return nil, errors.New("testenv: no test server at " + js.Conn().ConnectedUrl())
	}
	return SignedBy(ctx, js, bucket, e.(*Env).AccountKey())
}

// SignedBy is Signed for a server that is no Env: key is its account's.
func SignedBy(ctx context.Context, js jetstream.JetStream, bucket string, key admin.AccountKey) (jetstream.KeyValue, error) {
	kv, err := js.KeyValue(ctx, bucket)
	if err != nil {
		return nil, err
	}
	return signedKV{kv, js, key, bucket}, nil
}

type signedKV struct {
	jetstream.KeyValue
	js     jetstream.JetStream
	key    admin.AccountKey
	bucket string
}

// Create writes over a delete marker, as the KV client does.
func (k signedKV) Create(ctx context.Context, key string, val []byte, _ ...jetstream.KVCreateOpt) (uint64, error) {
	rev, deleted, err := k.last(ctx, key)
	if err != nil {
		return 0, err
	}
	if rev > 0 && !deleted {
		return 0, fmt.Errorf("%w: %s", jetstream.ErrKeyExists, key)
	}
	return k.Update(ctx, key, val, rev)
}

func (k signedKV) Put(ctx context.Context, key string, val []byte) (uint64, error) {
	rev, _, err := k.last(ctx, key)
	if err != nil {
		return 0, err
	}
	return k.Update(ctx, key, val, rev)
}

func (k signedKV) Update(ctx context.Context, key string, val []byte, rev uint64) (uint64, error) {
	kp, err := k.key.Open()
	if err != nil {
		return 0, err
	}
	defer kp.Wipe()
	return storedmsg.PutEntry(ctx, k.js, kp, k.bucket, key, val, rev)
}

// last is the revision of the newest message of key, 0 when there is none. It asks the stream API, whose answer has the
// server's number in its body: a direct get's answer shows a stored message's own headers in that place.
func (k signedKV) last(ctx context.Context, key string) (rev uint64, deleted bool, err error) {
	body, err := json.Marshal(map[string]string{"last_by_subj": "$KV." + k.bucket + "." + key})
	if err != nil {
		return 0, false, err
	}
	m, err := k.js.Conn().RequestWithContext(ctx, "$JS.API.STREAM.MSG.GET.KV_"+k.bucket, body)
	if err != nil {
		return 0, false, err
	}
	var r struct {
		Error *struct {
			Code        int    `json:"code"`
			Description string `json:"description"`
		} `json:"error"`
		Message struct {
			Seq  uint64 `json:"seq"`
			Hdrs []byte `json:"hdrs"`
		} `json:"message"`
	}
	if err := json.Unmarshal(m.Data, &r); err != nil {
		return 0, false, err
	}
	switch {
	case r.Error != nil && r.Error.Code == 404:
		return 0, false, nil
	case r.Error != nil:
		return 0, false, errors.New("testenv: " + r.Error.Description)
	}
	return r.Message.Seq, bytes.Contains(r.Message.Hdrs, []byte("KV-Operation:")), nil
}
