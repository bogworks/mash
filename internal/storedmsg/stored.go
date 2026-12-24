package storedmsg

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
)

// StoredReader reads the signed entries of one bucket whose older entries matter too: the issue record and the list of
// retired names. It asks the server for the message as it was stored, so number, subject, header block and value come
// apart from each other, which a direct get does not give. Account is the account's public key, from the caller's own
// files, never from the server.
type StoredReader struct {
	Conn    *nats.Conn
	Bucket  string
	Account string
}

// StoredEntry is one stored message of a key. Err is nil for a signed entry and for a delete marker, and an ErrNotEntry
// for anything else: then only Key and Revision, which are the server's, are set, and Unproven.
type StoredEntry struct {
	Entry
	Err error
	// Unproven is the value of a message with Err: nobody's word. Only a check against another source may use it.
	Unproven []byte
}

// Newest is the newest message of key, whatever it is. A key without one is jetstream.ErrKeyNotFound. An error is a
// failed read.
func (r StoredReader) Newest(ctx context.Context, key string) (StoredEntry, error) {
	return r.get(ctx, key, map[string]any{"last_by_subj": r.subject(key)})
}

// History is every message kept of key, oldest first, up to the one that is the newest at the start: a writer that does
// not stop does not keep the read going. A key without a message has none.
func (r StoredReader) History(ctx context.Context, key string) ([]StoredEntry, error) {
	last, err := r.Newest(ctx, key)
	if errors.Is(err, jetstream.ErrKeyNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return r.HistoryTo(ctx, last)
}

// HistoryTo is the History of last's key up to last, which Newest gave.
func (r StoredReader) HistoryTo(ctx context.Context, last StoredEntry) ([]StoredEntry, error) {
	key := last.Key
	var all []StoredEntry
	for next := uint64(1); next < last.Revision; {
		e, err := r.get(ctx, key, map[string]any{"seq": next, "next_by_subj": r.subject(key)})
		if errors.Is(err, jetstream.ErrKeyNotFound) {
			break
		}
		if err != nil {
			return nil, err
		}
		if e.Revision < next {
			return nil, errors.New("mash: the server gave an older message than the one asked for")
		}
		if e.Revision >= last.Revision {
			break
		}
		all = append(all, e)
		next = e.Revision + 1
	}
	return append(all, last), nil
}

// All is the newest message of every key of the bucket, sorted by key, delete markers included. It is read in one stream:
// the number of requests does not grow with the number of keys. A stream or a context that ends before the last message
// is an error, so what it gives is always every key.
//
// When a delivery is lost, nats.go starts its ordered consumer again from that place with every old revision. So the
// newest revision of a key counts, and the end is a delivery after which the server had nothing left to send.
func (r StoredReader) All(ctx context.Context) ([]StoredEntry, error) {
	js, err := r.Conn.JetStream()
	if err != nil {
		return nil, err
	}
	sub, err := js.SubscribeSync(r.subject(">"), nats.BindStream("KV_"+r.Bucket), nats.OrderedConsumer(), nats.DeliverLastPerSubject(), nats.Context(ctx))
	if err != nil {
		return nil, err
	}
	defer func() { _ = sub.Unsubscribe() }()
	left, err := sub.InitialConsumerPending()
	if err != nil {
		return nil, err
	}
	newest := map[string]StoredEntry{}
	for left > 0 {
		m, err := sub.NextMsgWithContext(ctx)
		if err != nil {
			return nil, err
		}
		e, pending, err := r.delivered(m)
		if err != nil {
			return nil, err
		}
		left = pending
		if old, seen := newest[e.Key]; !seen || e.Revision > old.Revision {
			newest[e.Key] = e
		}
	}
	all := make([]StoredEntry, 0, len(newest))
	for _, k := range slices.Sorted(maps.Keys(newest)) {
		all = append(all, newest[k])
	}
	return all, nil
}

// delivered is the stored message in m, a consumer's delivery, and how many the server had left to send after it. The
// number comes from the delivery's reply subject and the headers are the stored ones: a server adds none.
func (r StoredReader) delivered(m *nats.Msg) (StoredEntry, uint64, error) {
	meta, err := m.Metadata()
	if err != nil {
		return StoredEntry{}, 0, err
	}
	key, ok := strings.CutPrefix(m.Subject, r.subject(""))
	if !ok {
		return StoredEntry{}, 0, fmt.Errorf("mash: the server gave a message of %s, not of bucket %s", m.Subject, r.Bucket)
	}
	e := StoredEntry{Entry: Entry{Key: key, Revision: meta.Sequence.Stream}}
	if n := headerSize(m); n > 0 && n != shownSize(m) {
		e.Err = ErrUnknownForm
		return e, meta.NumPending, nil
	}
	e.Deleted, err = checkStored(m.Header, r.Bucket, key, m.Data, r.Account)
	switch {
	case errors.Is(err, ErrNotEntry):
		e.Err = err
	case err != nil:
		return StoredEntry{}, 0, err
	case !e.Deleted:
		e.Value = m.Data
	}
	return e, meta.NumPending, nil
}

// ErrWildcard is the error of a read of a key that Wildcard reports.
var ErrWildcard = errors.New("a name with * or > in it stands for others and is not read")

// Wildcard reports whether key has a * or > in it. The server can hold an entry under such a name, but a request that names
// it means every entry it matches. No key of mash has one.
func Wildcard(key string) bool { return strings.ContainsAny(key, "*>") }

func (r StoredReader) subject(key string) string { return "$KV." + r.Bucket + "." + key }

// errNoMessage is the server's error code for a message that is not there.
const errNoMessage = 10037

// storedAnswer is a message as the stream API's own get gives it.
type storedAnswer struct {
	Subject string    `json:"subject"`
	Seq     uint64    `json:"seq"`
	Header  []byte    `json:"hdrs"`
	Data    []byte    `json:"data"`
	Time    time.Time `json:"time"`
}

// askStored asks the stream API for one message of stream. A message that is not there is jetstream.ErrMsgNotFound.
func askStored(ctx context.Context, nc *nats.Conn, stream string, ask map[string]any) (*storedAnswer, error) {
	body, err := json.Marshal(ask)
	if err != nil {
		return nil, err
	}
	m, err := Request(ctx, nc, "$JS.API.STREAM.MSG.GET."+stream, body)
	if err != nil {
		return nil, err
	}
	var a struct {
		Error   *jetstream.APIError `json:"error"`
		Message *storedAnswer       `json:"message"`
	}
	if err := json.Unmarshal(m.Data, &a); err != nil {
		return nil, fmt.Errorf("mash: the server's answer about a message of %s: %w", stream, err)
	}
	switch {
	case a.Error != nil && a.Error.ErrorCode == errNoMessage:
		return nil, jetstream.ErrMsgNotFound
	case a.Error != nil:
		return nil, a.Error
	case a.Message == nil || a.Message.Seq == 0:
		return nil, fmt.Errorf("mash: the server's answer about a message of %s is not complete", stream)
	}
	return a.Message, nil
}

func (r StoredReader) get(ctx context.Context, key string, ask map[string]any) (StoredEntry, error) {
	if Wildcard(key) {
		return StoredEntry{}, ErrWildcard
	}
	m, err := askStored(ctx, r.Conn, "KV_"+r.Bucket, ask)
	switch {
	case errors.Is(err, jetstream.ErrMsgNotFound):
		return StoredEntry{}, jetstream.ErrKeyNotFound
	case err != nil:
		return StoredEntry{}, err
	case m.Subject != r.subject(key):
		return StoredEntry{}, fmt.Errorf("mash: the server's answer about %s is not complete", key)
	}
	e := StoredEntry{Entry: Entry{Key: strings.TrimPrefix(m.Subject, "$KV."+r.Bucket+"."), Revision: m.Seq}}
	h, err := storedHeader(m.Header)
	if err == nil {
		e.Deleted, err = checkStored(h, r.Bucket, key, m.Data, r.Account)
	}
	switch {
	case errors.Is(err, ErrNotEntry):
		e.Err, e.Unproven = err, m.Data
	case err != nil:
		return StoredEntry{}, err
	case !e.Deleted:
		e.Value = m.Data
	}
	return e, nil
}

// storedHeader is the headers of a stored header block. A block that holds more than the headers it shows, or one of them
// twice, has not the form of an entry.
func storedHeader(block []byte) (nats.Header, error) {
	if len(block) == 0 {
		return nil, nil
	}
	h, err := nats.DecodeHeadersMsg(block)
	if err != nil {
		return nil, ErrUnknownForm
	}
	n := len("NATS/1.0\r\n") + len("\r\n")
	for k, v := range h {
		if len(v) != 1 {
			return nil, ErrUnknownForm
		}
		n += len(k) + len(": ") + len(v[0]) + len("\r\n")
	}
	if n != len(block) {
		return nil, ErrUnknownForm
	}
	return h, nil
}
