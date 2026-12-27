package main

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"
	"github.com/nats-io/nkeys"

	"github.com/bogworks/mash/internal/store"
	"github.com/bogworks/mash/internal/storedmsg"
)

// sign stores the named endpoints' directory entries again as they are, signed with account.
func (w *world) sign(t *testing.T, account nkeys.KeyPair, names ...string) {
	t.Helper()
	ctx := context.Background()
	js, err := jetstream.New(w.e.Conn(t, w.e.AdminCreds))
	if err != nil {
		t.Fatal(err)
	}
	kv, err := js.KeyValue(ctx, store.DirectoryBucket)
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range names {
		e, err := kv.Get(ctx, tAddr(n).Flat())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := storedmsg.PutEntry(ctx, js, account, store.DirectoryBucket, e.Key(), e.Value(), e.Revision()); err != nil {
			t.Fatal(err)
		}
	}
}

// otherAccount is a key that is not the deployment's: what it signs has a bad signature.
func otherAccount(t *testing.T) nkeys.KeyPair {
	t.Helper()
	k, err := nkeys.CreateAccount()
	if err != nil {
		t.Fatal(err)
	}
	return k
}

// #3076: status --detail --json names records that are not signed with a reason_code of their own, whether the whole
// directory is unsigned or only the endpoint's own record. Records unusable for another reason keep their code.
func TestStatusReasonCodeRecordsUnsigned(t *testing.T) {
	for _, c := range []struct {
		name             string
		unsigned, forged []string
		want             string
	}{
		{"every record unsigned", []string{"a", "b"}, nil, "records_unsigned"},
		{"only its own unsigned", []string{"a"}, nil, "records_unsigned"},
		{"another unsigned, its own signature bad", []string{"b"}, []string{"a"}, "records_unsigned"},
		{"every signature bad", nil, []string{"a", "b"}, "unknown"},
		{"only its own signature bad", nil, []string{"a"}, "unknown"},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := newWorld(t, "a", "b")
			w.unsign(t, c.unsigned...)
			w.sign(t, otherAccount(t), c.forged...)
			code, rc, _, ready := detailOf(t, w.env["a"])
			if code != 1 || ready || rc != c.want {
				t.Errorf("shell: exit %d ready %v reason_code %q, want %q", code, ready, rc, c.want)
			}
			s := startServe(t, w.env["a"])
			s.initialize(t)
			sc, _ := s.call(t, 50, "status", `{"detail":true}`)["structuredContent"].(map[string]any)
			if sc["ready"] != false || sc["reason_code"] != c.want {
				t.Errorf("session: %v, want reason_code %q", sc, c.want)
			}
		})
	}
}

// #3076: a session that started while the records were unsigned does not recover when they are signed: what it then says,
// that it could not take its endpoint and why, has the same code, and says to restart the session, so that nobody signs
// again. doctor's delivery row says the same. A bad signature keeps endpoint_not_taken and its own words.
func TestStatusReasonCodeSessionStartedBeforeSigning(t *testing.T) {
	const restart = "; if that is done, restart this session"
	for _, c := range []struct {
		name             string
		unsigned, forged []string
		want             string
	}{
		{"every record unsigned", []string{"a", "b"}, nil, "records_unsigned"},
		{"only its own unsigned", []string{"a"}, nil, "records_unsigned"},
		{"every signature bad", nil, []string{"a", "b"}, "endpoint_not_taken"},
	} {
		t.Run(c.name, func(t *testing.T) {
			setTiming(t, 50*time.Millisecond, 20*time.Second)
			w := newWorld(t, "a", "b")
			w.unsign(t, c.unsigned...)
			w.sign(t, otherAccount(t), c.forged...)
			s := startServe(t, w.env["a"])
			s.initialize(t)
			before, _ := s.call(t, 50, "status", `{}`)["structuredContent"].(map[string]any) // serve's first open has been made
			if reason, _ := before["reason"].(string); reason == "" || strings.Contains(reason, "restart this session") {
				t.Errorf("before signing: %q", reason)
			}
			account, err := w.e.AccountKey().Open()
			if err != nil {
				t.Fatal(err)
			}
			w.sign(t, account, "a", "b")
			time.Sleep(20 * leaseRetry) // a session that would take its endpoint by itself has done so by now
			sc, _ := s.call(t, 51, "status", `{"detail":true}`)["structuredContent"].(map[string]any)
			reason, _ := sc["reason"].(string)
			if sc["ready"] != false || !strings.HasPrefix(reason, "this session could not take this endpoint: ") || sc["reason_code"] != c.want {
				t.Errorf("after signing: %v, want reason_code %q", sc, c.want)
			}
			if got, want := strings.HasSuffix(reason, restart), c.want == "records_unsigned"; got != want {
				t.Errorf("after signing: reason %q, ends with the restart words: %v, want %v", reason, got, want)
			}
			doc, _ := s.call(t, 52, "doctor", `{}`)["structuredContent"].(map[string]any)
			checks, _ := doc["checks"].([]any)
			detail := ""
			for _, row := range checks {
				if m, _ := row.(map[string]any); m["name"] == "delivery" {
					detail, _ = m["detail"].(string)
				}
			}
			if detail != reason {
				t.Errorf("doctor's delivery row %q, want status's reason %q", detail, reason)
			}
		})
	}
}
