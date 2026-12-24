package policyapply

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/jwt/v2"

	"github.com/bogworks/mash/internal/listset"
)

// fakeRemover is an EndpointRemover (and ChangeNamer) that signs nothing: it returns the record it was given.
type fakeRemover struct {
	lost           *lostKeys
	tok, from, now string
	done           bool
	err, nowErr    error
	changes        []string
	gotSender      string
	gotUser        string
	gotAt          time.Time
}

func (f *fakeRemover) SignedFrom() string                         { return f.from }
func (f *fakeRemover) AppliedNow(context.Context) (string, error) { return f.now, f.nowErr }
func (f *fakeRemover) ReadBeforePush(context.Context, string) (string, string, error) {
	return f.now, f.lost.next(), f.nowErr
}
func (f *fakeRemover) LostRevocation(context.Context, string) (string, error) {
	return f.lost.next(), nil
}
func (f *fakeRemover) Changes(context.Context) ([]string, error) { return f.changes, nil }
func (f *fakeRemover) RemoveEndpoint(_ context.Context, sender, user string, at time.Time, _ []string, _ bool, _ []string, _ OwedRevocations) (string, bool, error) {
	f.gotSender, f.gotUser, f.gotAt = sender, user, at
	return f.tok, f.done, f.err
}

var _ EndpointRemover = (*fakeRemover)(nil)

// accountTok is a signed account record of the test account; names make distinct records.
func accountTok(t *testing.T, k keys, name string) string {
	t.Helper()
	c := jwt.NewAccountClaims(k.acctPub)
	c.Name = name
	tok, err := c.Encode(k.acct)
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

type deleteWorld struct {
	old, new string
	cluster  *fakeCluster
	rm       *fakeRemover
	in       DeleteEndpointInput
}

func newDeleteWorld(t *testing.T) *deleteWorld {
	t.Helper()
	k := newKeys(t)
	w := &deleteWorld{old: accountTok(t, k, "old"), new: accountTok(t, k, "new")}
	w.cluster = newCluster(w.old, "s1", "s2")
	w.rm = &fakeRemover{tok: w.new, from: "AAAAAAAA1111", now: "AAAAAAAA1111"}
	w.in = DeleteEndpointInput{
		Cluster: w.cluster, Issuer: w.rm, Sender: "foo.c.core", User: "alice", At: fixedNow(),
		Owner: "foo", Account: k.acctPub, Trust: k.trust(t), Servers: 2,
	}
	return w
}

func TestDeleteEndpointWritesOnceAndProvesEveryServer(t *testing.T) {
	w := newDeleteWorld(t)
	got, err := DeleteEndpoint(context.Background(), w.in)
	if err != nil {
		t.Fatal(err)
	}
	if got.Token != w.new || got.Done || got.Proved != 2 {
		t.Fatalf("got %+v", got)
	}
	if len(w.cluster.pushes) != 1 || w.cluster.pushes[0] != w.new {
		t.Fatalf("pushes = %d", len(w.cluster.pushes))
	}
	if w.rm.gotSender != "foo.c.core" || w.rm.gotUser != "alice" || !w.rm.gotAt.Equal(fixedNow()) {
		t.Fatalf("remover got %q %q %v", w.rm.gotSender, w.rm.gotUser, w.rm.gotAt)
	}
}

func TestDeleteEndpointIssuerError(t *testing.T) {
	w := newDeleteWorld(t)
	w.rm.err = errors.New("no such user")
	_, err := DeleteEndpoint(context.Background(), w.in)
	if err == nil || !strings.Contains(err.Error(), "no such user") || len(w.cluster.pushes) != 0 {
		t.Fatalf("err = %v pushes = %d", err, len(w.cluster.pushes))
	}
}

// AT-015: a co-tenant write between the signing and the push stops the write, and the change is named.
func TestDeleteEndpointRefusesACoTenantWrite(t *testing.T) {
	w := newDeleteWorld(t)
	w.rm.now = "BBBBBBBB2222"
	w.rm.changes = []string{"signing keys"}
	_, err := DeleteEndpoint(context.Background(), w.in)
	if err == nil {
		t.Fatal("no error")
	}
	for _, want := range []string{"AAAAAAAA", "BBBBBBBB", "signing keys changed", "nothing was pushed"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("err = %v, want %q", err, want)
		}
	}
	if strings.Contains(err.Error(), "1111") || strings.Contains(err.Error(), "eyJ") {
		t.Fatalf("err = %v", err)
	}
	if len(w.cluster.pushes) != 0 {
		t.Fatal("pushed")
	}
}

func TestDeleteEndpointStopsWhenTheServersDisagreeOnTheBase(t *testing.T) {
	w := newDeleteWorld(t)
	w.rm.nowErr = errors.New("servers disagree")
	_, err := DeleteEndpoint(context.Background(), w.in)
	if err == nil || !strings.Contains(err.Error(), "disagree") || len(w.cluster.pushes) != 0 {
		t.Fatalf("err = %v pushes = %d", err, len(w.cluster.pushes))
	}
}

func TestDeleteEndpointPartialWrite(t *testing.T) {
	w := newDeleteWorld(t)
	w.cluster.failPush["s2"] = true
	got, err := DeleteEndpoint(context.Background(), w.in)
	var pe *PartialWriteError
	if !errors.As(err, &pe) {
		t.Fatalf("err = %v", err)
	}
	if len(pe.Took) != 1 || pe.Took[0] != "s1" || len(pe.NotTook) != 1 || pe.NotTook["s2"] == "" {
		t.Fatalf("partial = %+v", pe)
	}
	if got.Token != w.new || got.Done {
		t.Fatalf("got %+v", got)
	}
}

// A rerun: the agreed record already lacks the key. Nothing is pushed; every server is proved, the one that holds the
// record only as its stored copy included.
func TestDeleteEndpointRerunProvesEveryServer(t *testing.T) {
	w := newDeleteWorld(t)
	w.cluster.jwts["s1"] = w.new
	w.cluster.jwts["s2"] = ""
	w.cluster.stored = map[string]string{"s1": w.new, "s2": w.new}
	w.rm.done = true
	got, err := DeleteEndpoint(context.Background(), w.in)
	if err != nil {
		t.Fatal(err)
	}
	if !got.Done || got.Token != w.new || got.Proved != 2 || len(w.cluster.pushes) != 0 {
		t.Fatalf("got %+v pushes = %d", got, len(w.cluster.pushes))
	}
}

func TestDeleteEndpointRerunPartial(t *testing.T) {
	w := newDeleteWorld(t)
	w.cluster.jwts["s1"] = w.new // s2 still applies the old record
	w.rm.done = true
	got, err := DeleteEndpoint(context.Background(), w.in)
	var pe *PartialWriteError
	if !errors.As(err, &pe) || len(pe.Took) != 1 || pe.NotTook["s2"] == "" {
		t.Fatalf("err = %v", err)
	}
	if !got.Done || len(w.cluster.pushes) != 0 {
		t.Fatalf("got %+v pushes = %d", got, len(w.cluster.pushes))
	}
}

func TestDeleteEndpointSizeRefusalPushesNothing(t *testing.T) {
	w := newDeleteWorld(t)
	w.in.Limits = []listset.ServerLimits{{Server: "s1", MaxAccountJWT: 10}}
	_, err := DeleteEndpoint(context.Background(), w.in)
	var se *EndpointSizeError
	if !errors.As(err, &se) || se.Owner != "foo" || se.Subject != "foo.c.core" || len(se.Problems) == 0 {
		t.Fatalf("err = %v", err)
	}
	if len(w.cluster.pushes) != 0 {
		t.Fatal("pushed")
	}
}

func TestDeleteEndpointBeforePushErrorStopsTheWrite(t *testing.T) {
	w := newDeleteWorld(t)
	var seen string
	w.in.BeforePush = func(tok string) error { seen = tok; return errors.New("the ledger cannot store it") }
	_, err := DeleteEndpoint(context.Background(), w.in)
	if err == nil || !strings.Contains(err.Error(), "ledger") || seen != w.new || len(w.cluster.pushes) != 0 {
		t.Fatalf("err = %v seen = %v pushes = %d", err, seen == w.new, len(w.cluster.pushes))
	}
}
