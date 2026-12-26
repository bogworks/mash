// Package storedmsg reads the messages of an inbox stream as they were stored, and holds the one check that says
// whether a stored message is mail of that inbox. Delivery and every reader use both.
package storedmsg

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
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
// of a message Get returned, or of a delivery whose message Get returned: a delivery alone does not say whether its headers
// are all there are.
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

// ErrHidden says that a stored message holds header lines that the client library does not show, or a header block it
// cannot read. It is not mail: what is hidden may be a server's answer. A failed read is another error.
var ErrHidden = errors.New("mash: the message has headers that cannot be shown")

// Get reads the message seq of s or, with next set, the first message at or after seq on the subject next. The subject,
// sequence and time are the server's, and Header is what the message was stored with. jetstream's GetMsg does not give
// that: it takes the first value of each header the server adds, which is the message's own when it was stored with one,
// and it reads a Status header stored with an empty body as the server's. A message that is not there is
// jetstream.ErrMsgNotFound, and one that hides something is ErrHidden, without a message: nothing in it is known to be
// the server's.
func Get(ctx context.Context, nc *nats.Conn, s jetstream.Stream, seq uint64, next string) (*jetstream.RawStreamMsg, error) {
	return GetFrom(ctx, nc, s.CachedInfo().Config, seq, next)
}

// GetFrom is Get for a caller that holds the stream's configuration.
func GetFrom(ctx context.Context, nc *nats.Conn, cfg jetstream.StreamConfig, seq uint64, next string) (*jetstream.RawStreamMsg, error) {
	if !cfg.AllowDirect {
		m, err := GetStored(ctx, nc, cfg.Name, seq, next)
		if err != nil {
			return nil, err
		}
		return m, nil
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
	return parse(m, cfg.Name)
}

// GetStored is Get with the stream API's own get, which an endpoint may not use. The server's values come beside the
// message there, so with ErrHidden the message is given too, without its headers.
func GetStored(ctx context.Context, nc *nats.Conn, stream string, seq uint64, next string) (*jetstream.RawStreamMsg, error) {
	ask := map[string]any{"seq": seq}
	if next != "" {
		ask["next_by_subj"] = next
	}
	a, err := askStored(ctx, nc, stream, ask)
	if err != nil {
		return nil, err
	}
	m := &jetstream.RawStreamMsg{Subject: a.Subject, Sequence: a.Seq, Data: a.Data, Time: a.Time}
	if len(a.Header) == 0 {
		return m, nil
	}
	if !oneBlock(a.Header) {
		return m, ErrHidden
	}
	if m.Header, err = nats.DecodeHeadersMsg(a.Header); err != nil {
		return m, ErrHidden
	}
	return m, nil
}

// oneBlock reports whether the first empty line of a header block is its end.
func oneBlock(block []byte) bool {
	for {
		line, rest, ok := bytes.Cut(block, []byte("\n"))
		if !ok {
			return false
		}
		if len(bytes.TrimSuffix(line, []byte("\r"))) == 0 {
			return len(rest) == 0
		}
		block = rest
	}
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
	inbox := Inbox(nc, rand.Reader)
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

// serverLines is the least size of the four header lines a server puts at the end of its answer about stream.
func serverLines(stream string) int {
	n := len(stream) + len("s") + len("1") + len("2006-01-02T15:04:05Z") // the shortest values
	for _, h := range added {
		n += len(h) + len(": \r\n")
	}
	return n
}

// unshown is how many bytes of m's header block are not in the names and values m shows, when every line that is shown
// was written in the shortest form: no space after the colon, and a line feed alone at the end.
func unshown(m *nats.Msg) int {
	n := headerSize(m) - len("NATS/1.0\n") - len("\n")
	for h, vs := range m.Header {
		for _, v := range vs {
			n -= len(v)
			if h != "Status" && h != "Description" { // those two may stand in the first line, without a name
				n -= len(h) + len(":\n")
			}
		}
	}
	return n
}

// parse reads the answer to a direct get of stream. The server adds its headers after the stored ones, so its value is
// the last one; they are taken off again, which leaves the headers the message was stored with. An answer with a status
// and no sequence is the server's own, not a message.
//
// The client library stops at the first empty line. The server's four lines are the end of the block, so when anything is
// hidden they are, and the four that are shown are the sender's. Then the block has at least their size more than what is
// shown. A sender may write "Name:value" or "Name: value", so the sizes are not compared for being equal: what is not
// shown has to be less than the server's four lines. That holds for any client up to about 40 headers; a message with
// more is ErrHidden too.
func parse(m *nats.Msg, stream string) (*jetstream.RawStreamMsg, error) {
	if len(m.Header["Status"]) > 0 && len(m.Header[hdrSequence]) == 0 {
		switch err := serverStatus(m); {
		case errors.Is(err, ErrNotEntry):
			return nil, ErrHidden
		case errors.Is(err, jetstream.ErrKeyNotFound):
			return nil, jetstream.ErrMsgNotFound
		default:
			return nil, err
		}
	}
	for _, h := range added {
		if len(m.Header[h]) == 0 {
			return nil, ErrHidden
		}
	}
	if unshown(m) >= serverLines(stream) {
		return nil, ErrHidden
	}
	seq, err := strconv.ParseUint(lastValue(m.Header, hdrSequence), 10, 64)
	if err != nil {
		return nil, errors.New("mash: the answer to a direct get has no valid sequence")
	}
	at, err := time.Parse(time.RFC3339Nano, lastValue(m.Header, hdrTime))
	if err != nil {
		return nil, errors.New("mash: the answer to a direct get has no valid time")
	}
	hdr := nats.Header{}
	for k, v := range m.Header {
		if slices.Contains(added, k) {
			v = v[:len(v)-1]
		}
		if len(v) > 0 {
			hdr[k] = v
		}
	}
	return &jetstream.RawStreamMsg{Subject: lastValue(m.Header, hdrSubject), Sequence: seq, Header: hdr, Data: m.Data, Time: at}, nil
}
