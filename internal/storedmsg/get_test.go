package storedmsg_test

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/bogworks/mash/internal/storedmsg"
	"github.com/bogworks/mash/internal/testenv"
)

// Get gives the server's subject, sequence and time, and the headers and body the message was stored with, with a
// direct get and with the stream API's own get.
func TestGet(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	e := testenv.Start(t)
	nc := e.Conn(t, e.AdminCreds)
	js, err := jetstream.New(nc)
	if err != nil {
		t.Fatal(err)
	}
	server := nats.Header{"Nats-Stream": {"other"}, "Nats-Subject": {"other.subject"}, "Nats-Sequence": {"999"}, "Nats-Time-Stamp": {"2001-01-01T00:00:00Z"}}
	for _, direct := range []bool{true, false} {
		name, base := "GETDIRECT", "getdirect."
		if !direct {
			name, base = "GETPLAIN", "getplain."
		}
		t.Run(name, func(t *testing.T) {
			s, err := js.CreateStream(ctx, jetstream.StreamConfig{Name: name, Subjects: []string{base + ">"}, AllowDirect: direct})
			if err != nil {
				t.Fatal(err)
			}
			msgs := []struct {
				what, subj string
				hdr        nats.Header
				body       string
			}{
				{"no header", base + "a", nil, "one"},
				{"own header", base + "b", nats.Header{"X": {"y", "z"}}, "two"},
				{"the server's headers", base + "a", server, "three"},
				{"one of the server's headers", base + "b", nats.Header{"Nats-Sequence": {"5"}}, "four"},
				{"empty body", base + "a", nil, ""},
				{"a status and a body", base + "b", nats.Header{"Status": {"404"}}, "six"},
				{"a delete marker", base + "a", nats.Header{"Kv-Operation": {"DEL"}}, ""},
			}
			start := time.Now().Add(-time.Minute)
			for _, m := range msgs {
				if _, err := js.PublishMsg(ctx, &nats.Msg{Subject: m.subj, Header: m.hdr, Data: []byte(m.body)}); err != nil {
					t.Fatal(err)
				}
			}
			check := func(t *testing.T, i int, got *jetstream.RawStreamMsg, err error) {
				t.Helper()
				m := msgs[i]
				if err != nil {
					t.Fatalf("%s: %v", m.what, err)
				}
				if got.Subject != m.subj || got.Sequence != uint64(i+1) || got.Time.Before(start) || string(got.Data) != m.body {
					t.Errorf("%s: subject %q sequence %d time %s body %q", m.what, got.Subject, got.Sequence, got.Time, got.Data)
				}
				if len(got.Header)+len(m.hdr) > 0 && !reflect.DeepEqual(got.Header, m.hdr) {
					t.Errorf("%s: header %v, stored with %v", m.what, got.Header, m.hdr)
				}
			}
			for i := range msgs {
				got, err := storedmsg.Get(ctx, nc, s, uint64(i+1), "")
				check(t, i, got, err)
			}
			got, err := storedmsg.Get(ctx, nc, s, 2, base+"a") // the first on a at or after 2
			check(t, 2, got, err)
			for _, q := range []struct {
				seq  uint64
				next string
			}{{99, ""}, {99, base + "a"}, {1, base + "none"}} {
				if _, err := storedmsg.Get(ctx, nc, s, q.seq, q.next); !errors.Is(err, jetstream.ErrMsgNotFound) {
					t.Errorf("get %d %q: %v, want ErrMsgNotFound", q.seq, q.next, err)
				}
			}
		})
	}
	t.Run("status and empty body", func(t *testing.T) {
		s, err := js.CreateStream(ctx, jetstream.StreamConfig{Name: "GETSTATUS", Subjects: []string{"getstatus"}, AllowDirect: true})
		if err != nil {
			t.Fatal(err)
		}
		for i, st := range []string{"404", "408", "503"} {
			if _, err := js.PublishMsg(ctx, &nats.Msg{Subject: "getstatus", Header: nats.Header{"Status": {st}}}); err != nil {
				t.Fatal(err)
			}
			got, err := storedmsg.Get(ctx, nc, s, uint64(i+1), "")
			if err != nil || got.Header.Get("Status") != st || got.Sequence != uint64(i+1) {
				t.Errorf("status %s: %+v %v", st, got, err)
			}
		}
	})
	t.Run("no stream", func(t *testing.T) {
		m, err := storedmsg.Request(ctx, nc, "$JS.API.DIRECT.GET.NOSUCHSTREAM", []byte(`{"seq":1}`))
		if err == nil {
			_, _, _, _, err = storedmsg.ParseKV(m)
		}
		if !errors.Is(err, nats.ErrNoResponders) {
			t.Errorf("%v, want ErrNoResponders", err)
		}
	})
}
