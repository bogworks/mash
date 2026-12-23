// Package storedmsg reads the messages of an inbox stream as they were stored, and holds the one check that says
// whether a stored message is mail of that inbox. Delivery and every reader use both.
package storedmsg

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
)

// The headers a server adds to the answer of a direct get, after the headers the message was stored with. The first
// four are in every answer, the last two in the answers of a batch.
const (
	hdrStream       = "Nats-Stream"
	hdrSubject      = "Nats-Subject"
	hdrSequence     = "Nats-Sequence"
	hdrTime         = "Nats-Time-Stamp"
	hdrNumPending   = "Nats-Num-Pending"
	hdrLastSequence = "Nats-Last-Sequence"
)

// added is the headers of every answer to a direct get.
var added = []string{hdrStream, hdrSubject, hdrSequence, hdrTime}

// IsMail reports whether a message stored under subject with the headers hdr is mail of the inbox whose mail subject is
// mailSubject. Two things say it is not: it was stored with a header only a server's answer carries, or under another
// subject. This is asked before the sender header is looked at. hdr is the headers as stored: those
// of a delivery, or of a message Get returned.
func IsMail(mailSubject, subject string, hdr nats.Header) bool {
	for _, h := range append([]string{hdrNumPending, hdrLastSequence}, added...) {
		if len(hdr.Values(h)) > 0 {
			return false
		}
	}
	return subject == mailSubject
}

// ErrNotEntry says that the message at a KV key is no entry: it was stored with a header that a KV client never writes
// and only a server's answer carries, or with a status.
var ErrNotEntry = errors.New("it was not written as an entry")

// ParseKV reads the answer m to a direct get of one KV entry: its value, its subject and sequence as the server gives
// them, and its KV-Operation ("" for a put, "DEL" or "PURGE" for a marker). With ErrNotEntry the subject and sequence
// are still the server's. A 404 is jetstream.ErrKeyNotFound.
func ParseKV(m *nats.Msg) (data []byte, subject string, rev uint64, op string, err error) {
	subject = lastValue(m.Header, hdrSubject)
	rev, _ = strconv.ParseUint(lastValue(m.Header, hdrSequence), 10, 64)
	// The server adds each of these once, after the stored headers, and the batch headers never.
	for _, h := range added {
		if len(m.Header.Values(h)) > 1 {
			return nil, subject, rev, "", ErrNotEntry
		}
	}
	if len(m.Header.Values(hdrNumPending)) > 0 || len(m.Header.Values(hdrLastSequence)) > 0 {
		return nil, subject, rev, "", ErrNotEntry
	}
	if st := m.Header.Get("Status"); st != "" {
		switch {
		case len(m.Header.Values(hdrSequence)) > 0: // the server's own status has no sequence, so this one was stored with the status
			return nil, subject, rev, "", ErrNotEntry
		case st == "404":
			return nil, "", 0, "", jetstream.ErrKeyNotFound
		case st == "503":
			return nil, "", 0, "", nats.ErrNoResponders
		}
		return nil, "", 0, "", fmt.Errorf("mash: direct get: status %s %s", st, m.Header.Get("Description"))
	}
	if rev == 0 || subject == "" {
		return nil, "", 0, "", errors.New("mash: the answer to a direct get is not complete")
	}
	return m.Data, subject, rev, m.Header.Get("KV-Operation"), nil
}

// lastValue is the server's own value of a header the server adds last.
func lastValue(h nats.Header, k string) string {
	v := h.Values(k)
	if len(v) == 0 {
		return ""
	}
	return v[len(v)-1]
}

// Get reads the message seq of s or, with next set, the first message at or after seq on the subject next. The subject,
// sequence and time are the server's, and Header is what the message was stored with. jetstream's GetMsg does not give
// that: it takes the first value of each header the server adds, which is the message's own when it was stored with one,
// and it reads a Status header stored with an empty body as the server's. A message that is not there is
// jetstream.ErrMsgNotFound.
func Get(ctx context.Context, nc *nats.Conn, s jetstream.Stream, seq uint64, next string) (*jetstream.RawStreamMsg, error) {
	cfg := s.CachedInfo().Config
	if !cfg.AllowDirect {
		// Not a direct get: the server's values come beside the message, not among its headers.
		var opts []jetstream.GetMsgOpt
		if next != "" {
			opts = append(opts, jetstream.WithGetMsgSubject(next))
		}
		return s.GetMsg(ctx, seq, opts...)
	}
	req, err := json.Marshal(struct {
		Seq     uint64 `json:"seq"`
		NextFor string `json:"next_by_subj,omitempty"`
	}{seq, next})
	if err != nil {
		return nil, err
	}
	m, err := Request(ctx, nc, "$JS.API.DIRECT.GET."+cfg.Name, req)
	if err != nil {
		return nil, err
	}
	return parse(m)
}

// Request sends the direct get subj with body and returns the server's answer, a status included.
func Request(ctx context.Context, nc *nats.Conn, subj string, body []byte) (*nats.Msg, error) {
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 5*time.Second) // the JetStream API's default
		defer cancel()
	}
	m, err := nc.RequestWithContext(ctx, subj, body)
	if errors.Is(err, nats.ErrNoResponders) {
		// The client library says this too for a message stored with an empty body and "Status: 503".
		return requestRaw(ctx, nc, subj, body)
	}
	return m, err
}

// requestRaw is a request whose answer is not looked at by the client library.
func requestRaw(ctx context.Context, nc *nats.Conn, subj string, body []byte) (*nats.Msg, error) {
	inbox := nc.NewInbox()
	ch := make(chan *nats.Msg, 1)
	sub, err := nc.ChanSubscribe(inbox, ch)
	if err != nil {
		return nil, err
	}
	defer func() { _ = sub.Unsubscribe() }()
	if err := nc.PublishRequest(subj, inbox, body); err != nil {
		return nil, err
	}
	select {
	case m := <-ch:
		return m, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// parse reads the answer to a direct get. The server adds its headers after the stored ones, so its value is the last
// one; they are taken off again, which leaves the headers the message was stored with. An answer without a sequence
// is the server's status, not a message.
func parse(m *nats.Msg) (*jetstream.RawStreamMsg, error) {
	last := map[string]string{}
	for _, h := range added {
		if v := m.Header.Values(h); len(v) > 0 {
			last[h] = v[len(v)-1]
		}
	}
	if last[hdrSequence] == "" { // the server's status may name the subject it was asked for
		switch st := m.Header.Get("Status"); st {
		case "404":
			return nil, jetstream.ErrMsgNotFound
		case "503":
			return nil, nats.ErrNoResponders
		default:
			return nil, fmt.Errorf("nats: unable to get message: status %q", st)
		}
	}
	seq, err := strconv.ParseUint(last[hdrSequence], 10, 64)
	if err != nil || len(last) != len(added) {
		return nil, errors.New("nats: the answer to a direct get is not complete")
	}
	at, err := time.Parse(time.RFC3339Nano, last[hdrTime])
	if err != nil {
		return nil, errors.New("nats: the answer to a direct get has no valid time")
	}
	hdr := nats.Header{}
	for k, v := range m.Header {
		if _, ok := last[k]; ok {
			v = v[:len(v)-1]
		}
		if len(v) > 0 {
			hdr[k] = v
		}
	}
	return &jetstream.RawStreamMsg{Subject: last[hdrSubject], Sequence: seq, Header: hdr, Data: m.Data, Time: at}, nil
}
