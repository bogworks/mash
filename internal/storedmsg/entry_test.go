package storedmsg_test

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/nats-io/nkeys"

	"github.com/bogworks/mash/internal/storedmsg"
	"github.com/bogworks/mash/internal/testenv"
)

// ReadEntry takes the administrator's entry and a delete marker, and nothing else that can be stored under the key.
func TestReadEntry(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	e := testenv.Start(t)
	nc := e.Conn(t, e.AdminCreds)
	js, err := jetstream.New(nc)
	if err != nil {
		t.Fatal(err)
	}
	const bucket, key = "ENTRIES", "acme.dev.alice"
	subj := "$KV." + bucket + "." + key
	kv, err := js.CreateKeyValue(ctx, jetstream.KeyValueConfig{Bucket: bucket})
	if err != nil {
		t.Fatal(err)
	}
	acct, pub := accountKey(t)
	other, otherPub := accountKey(t)
	sign := func(kp nkeys.KeyPair, bucket, key, value string) string {
		raw, err := kp.Sign([]byte("MASH-SIGNED-ENTRY-V1\n" + bucket + "\n" + key + "\n" + value))
		if err != nil {
			t.Fatal(err)
		}
		return base64.StdEncoding.EncodeToString(raw)
	}
	get := func(last string) *nats.Msg {
		m, err := storedmsg.Request(ctx, nc, "$JS.API.DIRECT.GET.KV_"+bucket+".$KV."+bucket+"."+last, nil)
		if err != nil {
			t.Fatal(err)
		}
		return m
	}
	rev := uint64(0)
	store := func(hdr nats.Header, value string) *nats.Msg {
		t.Helper()
		m := &nats.Msg{Subject: subj, Header: nats.Header{}, Data: []byte(value)}
		for h, v := range hdr {
			m.Header[h] = v
		}
		if _, ok := hdr["Nats-Expected-Last-Subject-Sequence"]; !ok {
			m.Header.Set("Nats-Expected-Last-Subject-Sequence", fmt.Sprint(rev))
		} else if hdr.Get("Nats-Expected-Last-Subject-Sequence") == "" {
			m.Header.Del("Nats-Expected-Last-Subject-Sequence")
		}
		ack, err := js.PublishMsg(ctx, m)
		if err != nil {
			t.Fatal(err)
		}
		rev = ack.Sequence
		return get(key)
	}

	if _, err := storedmsg.ReadEntry(get(key), bucket, key, pub); !errors.Is(err, jetstream.ErrKeyNotFound) || errors.Is(err, storedmsg.ErrNotEntry) {
		t.Errorf("no entry: %v", err)
	}
	for _, value := range []string{"one", "", "two"} { // a create and two updates, one of them empty
		if rev, err = storedmsg.PutEntry(ctx, js, acct, bucket, key, []byte(value), rev); err != nil {
			t.Fatal(err)
		}
		for _, k := range []string{key, ""} {
			last := key
			if k == "" {
				last = ">"
			}
			if got, err := storedmsg.ReadEntry(get(last), bucket, k, pub); err != nil || string(got.Value) != value || got.Key != key || got.Revision != rev || got.Deleted {
				t.Errorf("entry %q asked by %q: %+v %v", value, k, got, err)
			}
		}
	}
	stored := storedmsg.StoredReader{Conn: nc, Bucket: bucket, Account: pub}
	if got, err := stored.Newest(ctx, key); err != nil || got.Err != nil || string(got.Value) != "two" || got.Revision != rev || got.Key != key {
		t.Errorf("as stored: %+v %v", got, err)
	}
	if _, err := storedmsg.PutEntry(ctx, js, acct, bucket, key, []byte("late"), rev-1); err == nil {
		t.Error("a write over a newer revision passed")
	}

	const v = "value"
	sig := nats.Header{storedmsg.SignatureHeader: {sign(acct, bucket, key, v)}}
	with := func(extra nats.Header) nats.Header {
		h := nats.Header{storedmsg.SignatureHeader: sig[storedmsg.SignatureHeader]}
		for k, v := range extra {
			h[k] = v
		}
		return h
	}
	if got, err := storedmsg.ReadEntry(store(sig, v), bucket, key, pub); err != nil || string(got.Value) != v {
		t.Fatalf("the signature this test makes: %+v %v", got, err)
	}
	for _, c := range []struct {
		name string
		hdr  nats.Header
		want error
	}{
		{"no signature", nil, storedmsg.ErrUnsigned},
		{"another account's signature", nats.Header{storedmsg.SignatureHeader: {sign(other, bucket, key, v)}}, storedmsg.ErrBadSignature},
		{"another bucket's", nats.Header{storedmsg.SignatureHeader: {sign(acct, "OTHER", key, v)}}, storedmsg.ErrBadSignature},
		{"another key's", nats.Header{storedmsg.SignatureHeader: {sign(acct, bucket, "acme.dev.bob", v)}}, storedmsg.ErrBadSignature},
		{"another value's", nats.Header{storedmsg.SignatureHeader: {sign(acct, bucket, key, "x")}}, storedmsg.ErrBadSignature},
		{"no base64", nats.Header{storedmsg.SignatureHeader: {"!"}}, storedmsg.ErrBadSignature},
		{"two signatures", nats.Header{storedmsg.SignatureHeader: {sig.Get(storedmsg.SignatureHeader), "x"}}, storedmsg.ErrUnknownForm},
		{"one more header", with(nats.Header{"X": {"y"}}), storedmsg.ErrUnknownForm},
		{"no replaced revision", with(nats.Header{"Nats-Expected-Last-Subject-Sequence": {""}}), storedmsg.ErrUnknownForm},
		{"the server's headers twice", with(nats.Header{"Nats-Stream": {"KV_" + bucket}, "Nats-Subject": {subj}, "Nats-Sequence": {"1"}, "Nats-Time-Stamp": {"2026-01-01T00:00:00Z"}}), storedmsg.ErrNotEntry},
		{"one of the server's headers twice", with(nats.Header{"Nats-Sequence": {"1"}}), storedmsg.ErrNotEntry},
		{"a status", with(nats.Header{"Status": {"404"}}), storedmsg.ErrUnknownForm},
		{"a signed delete marker", with(nats.Header{"KV-Operation": {"DEL"}}), storedmsg.ErrUnknownForm},
		{"a delete marker with a value", nats.Header{"KV-Operation": {"DEL"}}, storedmsg.ErrUnknownForm},
	} {
		got, err := storedmsg.ReadEntry(store(c.hdr, v), bucket, key, pub)
		if !errors.Is(err, c.want) || !errors.Is(err, storedmsg.ErrNotEntry) || got.Value != nil || got.Deleted {
			t.Errorf("%s: %+v %v, want %v", c.name, got, err, c.want)
		}
		if got, err := stored.Newest(ctx, key); err != nil || !errors.Is(got.Err, c.want) || !errors.Is(got.Err, storedmsg.ErrNotEntry) || got.Value != nil || got.Deleted || got.Revision != rev || got.Key != key {
			t.Errorf("%s, as stored: %+v %v, want %v", c.name, got, err, c.want)
		}
	}

	// The reader's own side: another key, another bucket and no usable account key.
	good := store(sig, v)
	if _, err := storedmsg.ReadEntry(good, bucket, "acme.dev.bob", pub); !errors.Is(err, storedmsg.ErrNotEntry) {
		t.Errorf("read as another key: %v", err)
	}
	if _, err := storedmsg.ReadEntry(good, "OTHER", key, pub); !errors.Is(err, storedmsg.ErrNotEntry) {
		t.Errorf("read as another bucket's: %v", err)
	}
	if _, err := storedmsg.ReadEntry(good, bucket, key, otherPub); !errors.Is(err, storedmsg.ErrBadSignature) {
		t.Errorf("read with another account's key: %v", err)
	}
	for _, k := range []string{"", "x"} {
		if got, err := storedmsg.ReadEntry(good, bucket, key, k); err == nil || errors.Is(err, storedmsg.ErrNotEntry) || got.Value != nil {
			t.Errorf("read with the account key %q: %+v %v", k, got, err)
		}
	}

	// Bytes after the block's end are not shown; the size tells. Nothing the hidden block shows is given.
	raw := *good
	raw.Header = nats.Header{}
	for h, v := range good.Header {
		if h != "Nats-Time-Stamp" {
			raw.Header[h] = v
		}
	}
	raw.Header["Nats-Time-Stamp"] = []string{"2026"}
	if got, err := storedmsg.ReadEntry(&raw, bucket, key, pub); !errors.Is(err, storedmsg.ErrUnknownForm) || got.Key != "" || got.Revision != 0 {
		t.Errorf("a block with hidden bytes: %+v %v", got, err)
	}

	for _, c := range []struct {
		name string
		do   func() error
	}{{"delete", func() error { return kv.Delete(ctx, key) }}, {"purge", func() error { return kv.Purge(ctx, key) }}} {
		if err := c.do(); err != nil {
			t.Fatal(err)
		}
		if got, err := storedmsg.ReadEntry(get(key), bucket, key, pub); err != nil || !got.Deleted || got.Revision == 0 || got.Value != nil {
			t.Errorf("%s: %+v %v", c.name, got, err)
		}
		if got, err := stored.Newest(ctx, key); err != nil || got.Err != nil || !got.Deleted || got.Value != nil {
			t.Errorf("%s, as stored: %+v %v", c.name, got, err)
		}
	}
}

// History gives every message kept of a key and only of it, each judged by itself, and ends while a writer goes on.
func TestStoredReaderHistory(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	e := testenv.Start(t)
	nc := e.Conn(t, e.AdminCreds)
	js, err := jetstream.New(nc)
	if err != nil {
		t.Fatal(err)
	}
	const bucket = "ENTRIES"
	kv, err := js.CreateKeyValue(ctx, jetstream.KeyValueConfig{Bucket: bucket, History: 64})
	if err != nil {
		t.Fatal(err)
	}
	acct, pub := accountKey(t)
	r := storedmsg.StoredReader{Conn: nc, Bucket: bucket, Account: pub}
	if _, err := r.Newest(ctx, "a"); !errors.Is(err, jetstream.ErrKeyNotFound) {
		t.Errorf("newest of nothing: %v", err)
	}
	if h, err := r.History(ctx, "a"); err != nil || len(h) != 0 {
		t.Errorf("history of nothing: %+v %v", h, err)
	}
	if _, err := storedmsg.PutEntry(ctx, js, acct, bucket, "a", []byte("one"), 0); err != nil {
		t.Fatal(err)
	}
	if _, err := storedmsg.PutEntry(ctx, js, acct, bucket, "a.b", []byte("other"), 0); err != nil {
		t.Fatal(err)
	}
	rev, err := kv.Put(ctx, "a", []byte("false"))
	if err != nil {
		t.Fatal(err)
	}
	if rev, err = storedmsg.PutEntry(ctx, js, acct, bucket, "a", []byte("two"), rev); err != nil {
		t.Fatal(err)
	}
	h, err := r.History(ctx, "a")
	if err != nil || len(h) != 3 || string(h[0].Value) != "one" || !errors.Is(h[1].Err, storedmsg.ErrUnsigned) || h[1].Value != nil || string(h[2].Value) != "two" || h[2].Revision != rev {
		t.Fatalf("history: %+v %v", h, err)
	}

	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			default:
				_, _ = js.PublishAsync("$KV."+bucket+".a", []byte("false"))
			}
		}
	}()
	for range 20 {
		if h, err := r.History(ctx, "a"); err != nil || len(h) > 64 {
			t.Errorf("history under a writer: %d %v", len(h), err)
		}
	}
	close(stop)
	<-done
}

func accountKey(t *testing.T) (nkeys.KeyPair, string) {
	t.Helper()
	kp, err := nkeys.CreateAccount()
	if err != nil {
		t.Fatal(err)
	}
	pub, err := kp.PublicKey()
	if err != nil {
		t.Fatal(err)
	}
	return kp, pub
}

func TestNoneUsable(t *testing.T) {
	for _, c := range []struct {
		name string
		errs []error
		want string
	}{
		{"none", nil, ""},
		{"unsigned", []error{storedmsg.ErrUnsigned, storedmsg.ErrUnsigned}, "not signed yet"},
		{"unsigned and damaged", []error{storedmsg.ErrNotEntry, storedmsg.ErrUnsigned}, "not signed yet"},
		{"form", []error{storedmsg.ErrUnknownForm, storedmsg.ErrUnknownForm}, "does not know the form"},
		{"signatures", []error{storedmsg.ErrBadSignature, storedmsg.ErrUnknownForm}, "none has a good signature"},
	} {
		got := storedmsg.NoneUsable(c.errs, "9.9.9")
		if c.want == "" {
			if got != "" {
				t.Errorf("%s: %q", c.name, got)
			}
			continue
		}
		if !strings.Contains(got, c.want) || !strings.Contains(got, "9.9.9") || strings.Contains(got, "\n") {
			t.Errorf("%s: %q", c.name, got)
		}
	}
}
