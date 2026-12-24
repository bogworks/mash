package storedmsg

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
)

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
