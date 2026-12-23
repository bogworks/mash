package main

import (
	"context"
	"errors"
	"testing"

	"github.com/nats-io/jwt/v2"
	"github.com/nats-io/nkeys"

	"github.com/bogworks/mash/internal/apply"
	"github.com/bogworks/mash/internal/policyapply"
)

// writeCluster is two servers, each applying its own record. onServers runs during the server discovery.
type writeCluster struct {
	policyapply.Cluster
	held      [2]string
	onServers func()
	pushes    int
	answers   []string // the server IDs that answer AppliedAll; nil: the discovered ones
	notLoaded bool     // the last server has not loaded the account
	stored    []string // LookupAll's replies, one per server that answered
	asked     []int    // the expect of each LookupAll
}

func (c *writeCluster) LookupAll(_ context.Context, _ string, expect int) ([]string, error) {
	c.asked = append(c.asked, expect)
	return c.stored, nil
}

var writeNames = []string{"s1", "s2"}

func (c *writeCluster) Servers(context.Context) (apply.ServerSet, error) {
	if c.onServers != nil {
		c.onServers()
	}
	set := apply.ServerSet{Names: writeNames, Expected: len(writeNames)}
	for _, n := range writeNames {
		set.Servers = append(set.Servers, apply.ServerRef{ID: n, Name: n})
	}
	return set, nil
}

func (c *writeCluster) AppliedAll(context.Context, string) (map[string]apply.Applied, error) {
	out := map[string]apply.Applied{}
	ids := c.answers
	if ids == nil {
		ids = writeNames
	}
	for i, n := range ids {
		out[n] = apply.Applied{Name: n, JWT: c.held[min(i, len(c.held)-1)]}
	}
	if c.notLoaded {
		out[ids[len(ids)-1]] = apply.Applied{Name: ids[len(ids)-1], NotLoaded: true}
	}
	return out, nil
}

func (c *writeCluster) Push(_ context.Context, tok string, _ []string) ([]apply.ServerAck, error) {
	c.pushes++
	c.held = [2]string{tok, tok}
	var acks []apply.ServerAck
	for _, n := range writeNames {
		acks = append(acks, apply.ServerAck{Server: n, Code: 200})
	}
	return acks, nil
}

// writeRecords is a live account over two servers, with a signing base, the record signed from it, and a record someone
// else wrote meanwhile.
func writeRecords(t *testing.T) (l *liveAccount, c *writeCluster, base, target, other string) {
	t.Helper()
	op, _ := nkeys.CreateOperator()
	opub, _ := op.PublicKey()
	ak, _ := nkeys.CreateAccount()
	apub, _ := ak.PublicKey()
	trust, err := apply.NewTrust(opub, "")
	if err != nil {
		t.Fatal(err)
	}
	enc := func(name string) string {
		ac := jwt.NewAccountClaims(apub)
		ac.Name = name
		tok, err := ac.Encode(op)
		if err != nil {
			t.Fatal(err)
		}
		return tok
	}
	base, target, other = enc("base"), enc("target"), enc("other")
	c = &writeCluster{held: [2]string{base, base}}
	return &liveAccount{cl: c, account: apub, trust: trust, servers: 2}, c, base, target, other
}

func TestWriteRefusesARecordThatChanged(t *testing.T) {
	for _, tc := range []struct {
		name string
		held func(base, target, other string) [2]string
		push bool
	}{
		{"unchanged", func(b, _, _ string) [2]string { return [2]string{b, b} }, true},
		{"changed", func(_, _, o string) [2]string { return [2]string{o, o} }, false},
		{"changed on one server", func(b, _, o string) [2]string { return [2]string{b, o} }, false},
		{"resume", func(b, tg, _ string) [2]string { return [2]string{tg, b} }, true},
		{"resume, changed", func(_, tg, o string) [2]string { return [2]string{tg, o} }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l, c, base, target, other := writeRecords(t)
			c.held = tc.held(base, target, other)
			err := l.Write(context.Background(), base, target)
			if tc.push {
				if err != nil || c.pushes != 1 {
					t.Fatalf("err = %v, pushes = %d, want a push", err, c.pushes)
				}
				return
			}
			if !errors.Is(err, errRecordChanged) || c.pushes != 0 {
				t.Fatalf("err = %v, pushes = %d, want errRecordChanged and none", err, c.pushes)
			}
		})
	}
}

func TestWriteComparesAfterTheServerDiscovery(t *testing.T) {
	l, c, base, target, other := writeRecords(t)
	c.onServers = func() { c.held = [2]string{other, other} }
	err := l.Write(context.Background(), base, target)
	if !errors.Is(err, errRecordChanged) || c.pushes != 0 {
		t.Fatalf("err = %v, pushes = %d, want errRecordChanged and none", err, c.pushes)
	}
}

// As many replies as servers is not enough: every discovered server has to be among them.
func TestWriteNeedsAReplyFromEveryServer(t *testing.T) {
	l, c, base, target, _ := writeRecords(t)
	c.answers = []string{"s1", "s3"}
	err := l.Write(context.Background(), base, target)
	if err == nil || c.pushes != 0 {
		t.Fatalf("err = %v, pushes = %d, want a refusal and no push", err, c.pushes)
	}
}

// With a server that has not loaded the account, the stored records are read over the full window and counted: a
// server that did not answer the lookup may hold another record. Equal replies count once each. A reply too many is
// from a server that is not known, and is refused as apply.Prove does (#2729).
func TestRecordsNeedAStoredReplyFromEveryServer(t *testing.T) {
	for _, tc := range []struct {
		name    string
		servers int
		replies int
		ok      bool
	}{
		{"every server, the same record", 2, 2, true},
		{"one reply short", 2, 1, false},
		{"one reply short, no declared count", 0, 1, false},
		{"no reply", 2, 0, false},
		{"one reply too many", 2, 3, false},
		{"one reply too many, no declared count", 0, 3, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l, c, base, _, _ := writeRecords(t)
			l.servers = tc.servers
			c.notLoaded = true
			for range tc.replies {
				c.stored = append(c.stored, base)
			}
			held, err := l.Tokens(context.Background())
			if tc.ok != (err == nil) {
				t.Fatalf("held = %d, err = %v, want ok = %v", len(held), err, tc.ok)
			}
			if len(c.asked) != 1 || c.asked[0] != apply.LookupFullWindow {
				t.Fatalf("the lookup was asked with %v, not LookupFullWindow", c.asked)
			}
		})
	}
}

// A further server that answered AppliedAll and was not discovered raises what the stored record lookup needs: its
// stored record may be another one (#2709).
func TestRecordsCountAServerThatAnsweredButWasNotDiscovered(t *testing.T) {
	for _, tc := range []struct {
		name    string
		servers int
		replies int
		ok      bool
	}{
		{"a reply from each", 2, 3, true},
		{"the further server's missing", 2, 2, false},
		{"the further server's missing, no declared count", 0, 2, false},
		{"one reply more than servers that answered", 2, 4, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l, c, base, _, _ := writeRecords(t)
			l.servers = tc.servers
			c.answers = []string{"s1", "s2", "s3"}
			c.notLoaded = true // s3
			for range tc.replies {
				c.stored = append(c.stored, base)
			}
			held, err := l.Tokens(context.Background())
			if tc.ok != (err == nil) {
				t.Fatalf("held = %d, err = %v, want ok = %v", len(held), err, tc.ok)
			}
		})
	}
}
