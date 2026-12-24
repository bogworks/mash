package policyapply

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/bogworks/mash/internal/listset"
)

// fakeUserRevoker is a UserRevoker (and ChangeNamer) that signs nothing: it returns the record it was given.
type fakeUserRevoker struct {
	lost           *lostKeys
	tok, from, now string
	done           bool
	err, nowErr    error
	changes        []string
	gotSender      string
	gotUser        string
	gotAt          time.Time
}

func (f *fakeUserRevoker) SignedFrom() string                         { return f.from }
func (f *fakeUserRevoker) AppliedNow(context.Context) (string, error) { return f.now, f.nowErr }
func (f *fakeUserRevoker) ReadBeforePush(context.Context, string) (string, string, error) {
	return f.now, f.lost.next(), f.nowErr
}
func (f *fakeUserRevoker) LostRevocation(context.Context, string) (string, error) {
	return f.lost.next(), nil
}
func (f *fakeUserRevoker) Changes(context.Context) ([]string, error) { return f.changes, nil }
func (f *fakeUserRevoker) RevokeUsers(_ context.Context, sender string, users []string, at time.Time, _ bool, _ OwedRevocations) (string, bool, error) {
	f.gotSender, f.gotUser, f.gotAt = sender, strings.Join(users, ","), at
	return f.tok, f.done, f.err
}

var _ UserRevoker = (*fakeUserRevoker)(nil)

type revokeWorld struct {
	old, new string
	cluster  *fakeCluster
	rv       *fakeUserRevoker
	in       RevokeUsersInput
}

func newRevokeWorld(t *testing.T) *revokeWorld {
	t.Helper()
	k := newKeys(t)
	w := &revokeWorld{old: accountTok(t, k, "old"), new: accountTok(t, k, "new")}
	w.cluster = newCluster(w.old, "s1", "s2")
	w.rv = &fakeUserRevoker{tok: w.new, from: "AAAAAAAA1111", now: "AAAAAAAA1111"}
	w.in = RevokeUsersInput{
		Cluster: w.cluster, Issuer: w.rv, Sender: "foo.c.core", Users: []string{"alice"}, At: fixedNow(),
		Owner: "foo", Account: k.acctPub, Trust: k.trust(t), Servers: 2,
	}
	return w
}

func TestRevokeEndpointUserWritesOnceAndProvesEveryServer(t *testing.T) {
	w := newRevokeWorld(t)
	got, err := RevokeEndpointUsers(context.Background(), w.in)
	if err != nil {
		t.Fatal(err)
	}
	if got.Token != w.new || got.Done || got.Proved != 2 {
		t.Fatalf("got %+v", got)
	}
	if len(w.cluster.pushes) != 1 || w.cluster.pushes[0] != w.new {
		t.Fatalf("pushes = %d", len(w.cluster.pushes))
	}
	if w.rv.gotSender != "foo.c.core" || w.rv.gotUser != "alice" || !w.rv.gotAt.Equal(fixedNow()) {
		t.Fatalf("revoker got %q %q %v", w.rv.gotSender, w.rv.gotUser, w.rv.gotAt)
	}
}

func TestRevokeEndpointUserIssuerError(t *testing.T) {
	w := newRevokeWorld(t)
	w.rv.err = errors.New("no such user")
	_, err := RevokeEndpointUsers(context.Background(), w.in)
	if err == nil || !strings.Contains(err.Error(), "no such user") || len(w.cluster.pushes) != 0 {
		t.Fatalf("err = %v pushes = %d", err, len(w.cluster.pushes))
	}
}

// AT-015: a co-tenant write between the signing and the push stops the write, and the change is named.
func TestRevokeEndpointUserRefusesACoTenantWrite(t *testing.T) {
	w := newRevokeWorld(t)
	w.rv.now = "BBBBBBBB2222"
	w.rv.changes = []string{"signing keys"}
	_, err := RevokeEndpointUsers(context.Background(), w.in)
	if err == nil {
		t.Fatal("no error")
	}
	for _, want := range []string{"AAAAAAAA", "BBBBBBBB", "signing keys changed", "nothing was pushed"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("err = %v, want %q", err, want)
		}
	}
	if len(w.cluster.pushes) != 0 {
		t.Fatal("pushed")
	}
}

func TestRevokeEndpointUserPartialWrite(t *testing.T) {
	w := newRevokeWorld(t)
	w.cluster.failPush["s2"] = true
	got, err := RevokeEndpointUsers(context.Background(), w.in)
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

// A rerun: the agreed record already revokes the key. Nothing is pushed; every server is proved, the one that holds
// the record only as its stored copy included.
func TestRevokeEndpointUserRerunProvesEveryServer(t *testing.T) {
	w := newRevokeWorld(t)
	w.cluster.jwts["s1"] = w.new
	w.cluster.jwts["s2"] = ""
	w.cluster.stored = map[string]string{"s1": w.new, "s2": w.new}
	w.rv.done = true
	got, err := RevokeEndpointUsers(context.Background(), w.in)
	if err != nil {
		t.Fatal(err)
	}
	if !got.Done || got.Token != w.new || got.Proved != 2 || len(w.cluster.pushes) != 0 {
		t.Fatalf("got %+v pushes = %d", got, len(w.cluster.pushes))
	}
}

func TestRevokeEndpointUserSizeRefusalPushesNothing(t *testing.T) {
	w := newRevokeWorld(t)
	w.in.Limits = []listset.ServerLimits{{Server: "s1", MaxAccountJWT: 10}}
	_, err := RevokeEndpointUsers(context.Background(), w.in)
	var se *EndpointSizeError
	if !errors.As(err, &se) || se.Owner != "foo" || se.Subject != "foo.c.core" || len(se.Problems) == 0 {
		t.Fatalf("err = %v", err)
	}
	if len(w.cluster.pushes) != 0 {
		t.Fatal("pushed")
	}
}
