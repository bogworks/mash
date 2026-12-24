package storedmsg_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/bogworks/mash/internal/storedmsg"
	"github.com/bogworks/mash/internal/testenv"
)

// bucket makes the bucket b on a server and gives the administrator's connection.
func bucket(t *testing.T) *nats.Conn {
	t.Helper()
	e := testenv.Start(t)
	nc := e.Conn(t, e.AdminCreds)
	js, err := jetstream.New(nc)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := js.CreateKeyValue(context.Background(), jetstream.KeyValueConfig{Bucket: "b"}); err != nil {
		t.Fatal(err)
	}
	return nc
}

// Names that differ only in bytes that are no UTF-8 arrive as one name. The list still takes one request.
func TestListWithNamesThatArriveAsOne(t *testing.T) {
	ctx := context.Background()
	nc := bucket(t)
	const same = 2000
	for i := range same {
		if err := nc.Publish("$KV.b."+string([]byte{0x80 + byte(i/64), 0x80 + byte(i%64)}), []byte("x")); err != nil {
			t.Fatal(err)
		}
	}
	for _, k := range []string{"a", "z"} {
		if _, err := nc.Request("$KV.b."+k, []byte("x"), nats.DefaultTimeout); err != nil {
			t.Fatal(err)
		}
	}
	asked := 0
	l, err := storedmsg.List(ctx, "b", func(ctx context.Context, subj string, body []byte) (*nats.Msg, error) {
		if asked++; asked > 5 {
			return nil, errors.New("it does not end")
		}
		return storedmsg.Request(ctx, nc, subj, body)
	})
	if err != nil || asked != 1 || !slices.Equal(l.Keys, []string{"a", "z", "\uFFFD\uFFFD"}) || l.LastSeq != same+2 || l.Created.IsZero() {
		t.Errorf("%d requests, %+v, %v", asked, l, err)
	}
}

// More names than one answer holds: every page is asked for once, also when names of a page arrive as one.
func TestListPages(t *testing.T) {
	const total, page = 25, 10
	name := func(i int) string {
		if i >= 3 && i < 18 {
			return "same"
		}
		return fmt.Sprintf("k%02d", i)
	}
	var offsets []int
	l, err := storedmsg.List(context.Background(), "b", func(_ context.Context, subj string, body []byte) (*nats.Msg, error) {
		var q struct {
			Offset int    `json:"offset"`
			Filter string `json:"subjects_filter"`
		}
		if err := json.Unmarshal(body, &q); err != nil || q.Filter != "$KV.b.>" || subj != "$JS.API.STREAM.INFO.KV_b" {
			t.Fatalf("%s %s %v", subj, body, err)
		}
		if offsets = append(offsets, q.Offset); len(offsets) > 5 {
			return nil, errors.New("it does not end")
		}
		subjects := map[string]uint64{}
		for i := q.Offset; i < min(q.Offset+page, total); i++ {
			subjects["$KV.b."+name(i)] = 1
		}
		data, err := json.Marshal(map[string]any{"total": total, "offset": q.Offset, "limit": page, "state": map[string]any{"last_seq": 7, "subjects": subjects}})
		return &nats.Msg{Data: data}, err
	})
	want := []string{"k00", "k01", "k02", "k18", "k19", "k20", "k21", "k22", "k23", "k24", "same"}
	if err != nil || !slices.Equal(offsets, []int{0, 10, 20}) || !slices.Equal(l.Keys, want) || l.LastSeq != 7 {
		t.Errorf("asked at %v: %+v, %v", offsets, l, err)
	}
}

func TestListOfNoBucket(t *testing.T) {
	nc := bucket(t)
	ask := func(ctx context.Context, subj string, body []byte) (*nats.Msg, error) {
		return storedmsg.Request(ctx, nc, subj, body)
	}
	if _, err := storedmsg.List(context.Background(), "none", ask); !errors.Is(err, jetstream.ErrStreamNotFound) {
		t.Errorf("no bucket: %v", err)
	}
	if l, err := storedmsg.List(context.Background(), "b", ask); err != nil || len(l.Keys) != 0 {
		t.Errorf("an empty one: %+v, %v", l, err)
	}
}
