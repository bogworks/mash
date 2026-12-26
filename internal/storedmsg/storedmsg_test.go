package storedmsg

import (
	"errors"
	"testing"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
)

// answer is a direct get's answer for a message stored with the headers stored: the server's come after them.
func answer(stored nats.Header) nats.Header {
	h := nats.Header{}
	for k, v := range stored {
		h[k] = append([]string(nil), v...)
	}
	for k, v := range map[string]string{hdrStream: "KV_b", hdrSubject: "$KV.b.k", hdrSequence: "7", hdrTime: "2026-01-01T00:00:00Z"} {
		h[k] = append(h[k], v)
	}
	return h
}

func TestParseKV(t *testing.T) {
	for _, c := range []struct {
		name string
		hdr  nats.Header
		op   string
		rev  uint64
		err  error
	}{
		{name: "put", hdr: answer(nil), rev: 7},
		{name: "other header", hdr: answer(nats.Header{"X": {"y"}}), rev: 7},
		{name: "delete", hdr: answer(nats.Header{"KV-Operation": {"DEL"}}), op: "DEL", rev: 7},
		{name: "purge", hdr: answer(nats.Header{"KV-Operation": {"PURGE"}, "Nats-Rollup": {"sub"}}), op: "PURGE", rev: 7},
		{name: "stored stream", hdr: answer(nats.Header{hdrStream: {"s"}}), rev: 7, err: ErrNotEntry},
		{name: "stored subject", hdr: answer(nats.Header{hdrSubject: {"s"}}), rev: 7, err: ErrNotEntry},
		{name: "stored sequence", hdr: answer(nats.Header{hdrSequence: {"99"}}), rev: 7, err: ErrNotEntry},
		{name: "stored time", hdr: answer(nats.Header{hdrTime: {"x"}}), rev: 7, err: ErrNotEntry},
		{name: "stored pending", hdr: answer(nats.Header{hdrNumPending: {"1"}}), rev: 7, err: ErrNotEntry},
		{name: "stored last", hdr: answer(nats.Header{hdrLastSequence: {"1"}}), rev: 7, err: ErrNotEntry},
		{name: "stored status", hdr: answer(nats.Header{"Status": {"404"}}), rev: 7, err: ErrNotEntry},
		{name: "server 404", hdr: nats.Header{"Status": {"404"}}, err: jetstream.ErrKeyNotFound},
		{name: "server 503", hdr: nats.Header{"Status": {"503"}}, err: nats.ErrNoResponders},
		{name: "server 503 with the subject", hdr: nats.Header{"Status": {"503"}, hdrSubject: {"$JS.API.DIRECT.GET.KV_b.$KV.b.k"}}, err: nats.ErrNoResponders},
	} {
		t.Run(c.name, func(t *testing.T) {
			data, subject, rev, op, err := ParseKV(&nats.Msg{Header: c.hdr, Data: []byte("v")})
			if !errors.Is(err, c.err) || rev != c.rev || op != c.op {
				t.Fatalf("rev %d op %q err %v, want %d %q %v", rev, op, err, c.rev, c.op, c.err)
			}
			if c.rev != 0 && subject != "$KV.b.k" {
				t.Fatalf("subject %q", subject)
			}
			if (string(data) == "v") != (c.err == nil) {
				t.Fatalf("data %q with err %v", data, err)
			}
		})
	}
	if _, _, _, _, err := ParseKV(&nats.Msg{Header: nats.Header{"Status": {"408"}}}); err == nil || errors.Is(err, ErrNotEntry) {
		t.Fatalf("server 408: %v", err)
	}
}

func TestParseKVIncompleteAnswer(t *testing.T) {
	for _, h := range []nats.Header{nil, {hdrSubject: {"$KV.b.k"}}, {hdrSubject: {"$KV.b.k"}, hdrSequence: {"x"}}, {hdrSequence: {"7"}}} {
		if _, _, rev, _, err := ParseKV(&nats.Msg{Header: h, Data: []byte("v")}); err == nil || errors.Is(err, ErrNotEntry) || rev != 0 {
			t.Errorf("%v: revision %d, %v", h, rev, err)
		}
	}
}

func TestIsMail(t *testing.T) {
	const own = "agents.mail.o.g.n"
	if !IsMail(own, own, nats.Header{"X": {"y"}}) {
		t.Error("a plain message is mail")
	}
	if IsMail(own, "agents.mail.o.g.other", nil) {
		t.Error("another subject is not")
	}
	for _, h := range []string{hdrStream, hdrSubject, hdrSequence, hdrTime, hdrNumPending, hdrLastSequence} {
		if IsMail(own, own, nats.Header{h: {own}}) {
			t.Errorf("stored with %s: not mail", h)
		}
	}
}
