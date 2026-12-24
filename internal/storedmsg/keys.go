package storedmsg

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
)

// ErrNotName is the error of a read of a key that is no Name.
var ErrNotName = errors.New("the name of no entry that mash writes; it is not read")

// maxName is the most bytes a Name has. A server closes the connection of a client that sends it a line over 4,096 bytes,
// and the name is a part of one.
const maxName = 255

// Name reports whether key can be the name of an entry that mash writes: 1 to 255 bytes, all of them letters, digits or
// one of - / _ = . and no empty part between dots. The server stores entries under other names too, and anyone who may
// store a message there chooses them. Such a name is never put into a request, nor into a command to copy: * and > stand
// for other entries, and a long one or one with an empty part gets no answer.
func Name(key string) bool {
	if key == "" || len(key) > maxName || key[0] == '.' || key[len(key)-1] == '.' || strings.Contains(key, "..") {
		return false
	}
	for i := range len(key) {
		switch c := key[i]; {
		case 'a' <= c && c <= 'z', 'A' <= c && c <= 'Z', '0' <= c && c <= '9', strings.IndexByte("-/_=.", c) >= 0:
		default:
			return false
		}
	}
	return true
}

// Listing is the keys that have a message in a bucket, sorted, deleted ones too. LastSeq and Created are the stream's, as
// the last answer gave them.
type Listing struct {
	Keys    []string
	LastSeq uint64
	Created time.Time
}

// List lists the keys of bucket. ask sends one request to the JetStream API.
//
// The server gives its own sorted list in pages. The next page is found by the size of the page, not by the number of
// names received: names that differ only in bytes that are no UTF-8 arrive as one.
func List(ctx context.Context, bucket string, ask func(ctx context.Context, subj string, body []byte) (*nats.Msg, error)) (Listing, error) {
	prefix := "$KV." + bucket + "."
	seen := map[string]bool{}
	for offset := 0; ; {
		body, err := json.Marshal(map[string]any{"offset": offset, "subjects_filter": prefix + ">"})
		if err != nil {
			return Listing{}, err
		}
		m, err := ask(ctx, "$JS.API.STREAM.INFO.KV_"+bucket, body)
		if err != nil {
			return Listing{}, err
		}
		var a struct {
			Error   *jetstream.APIError `json:"error"`
			Created time.Time           `json:"created"`
			Total   int                 `json:"total"`
			Limit   int                 `json:"limit"`
			State   struct {
				LastSeq  uint64            `json:"last_seq"`
				Subjects map[string]uint64 `json:"subjects"`
			} `json:"state"`
		}
		if err := json.Unmarshal(m.Data, &a); err != nil {
			return Listing{}, fmt.Errorf("mash: the server's list of %s: %w", bucket, err)
		}
		if a.Error != nil {
			return Listing{}, a.Error
		}
		for s := range a.State.Subjects {
			seen[strings.TrimPrefix(s, prefix)] = true
		}
		offset += a.Limit
		if a.Limit <= 0 || offset >= a.Total {
			l := Listing{Keys: make([]string, 0, len(seen)), LastSeq: a.State.LastSeq, Created: a.Created}
			for k := range seen {
				l.Keys = append(l.Keys, k)
			}
			slices.Sort(l.Keys)
			return l, nil
		}
	}
}
