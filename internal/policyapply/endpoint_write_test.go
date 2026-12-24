package policyapply

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/bogworks/mash/internal/listset"
)

// fakeAdder is an EndpointAdder that signs nothing: it returns the record it was given.
type fakeAdder struct {
	lost           *lostKeys
	tok, from, now string
	done           bool
}

func (f *fakeAdder) SignedFrom() string                         { return f.from }
func (f *fakeAdder) AppliedNow(context.Context) (string, error) { return f.now, nil }
func (f *fakeAdder) ReadBeforePush(context.Context, string) (string, string, error) {
	return f.now, f.lost.next(), nil
}
func (f *fakeAdder) LostRevocation(context.Context, string) (string, error) {
	return f.lost.next(), nil
}
func (f *fakeAdder) AddEndpoint(context.Context, listset.EndpointTemplate) (string, bool, error) {
	return f.tok, f.done, nil
}

var _ EndpointAdder = (*fakeAdder)(nil)

// runBoth runs the same world through WriteEndpoint (create) and DeleteEndpoint (delete), the two entry points of the
// tail they share. shape changes the world (the issuer's record and done flag are read after it runs).
func runBoth(t *testing.T, done bool, shape func(w *deleteWorld), check func(t *testing.T, w *deleteWorld, got EndpointWritten, err error)) {
	t.Helper()
	for _, who := range []string{"create", "delete"} {
		t.Run(who, func(t *testing.T) {
			w := newDeleteWorld(t)
			w.rm.done = done
			shape(w)
			ctx := context.Background()
			var got EndpointWritten
			var err error
			if who == "create" {
				ad := &fakeAdder{tok: w.rm.tok, from: w.rm.from, now: w.rm.now, done: done, lost: w.rm.lost}
				got, err = WriteEndpoint(ctx, WriteEndpointInput{
					Cluster: w.in.Cluster, Issuer: ad, Endpoint: listset.EndpointTemplate{Sender: "foo.c.core", Name: "core"},
					Owner: w.in.Owner, Account: w.in.Account, Trust: w.in.Trust, Limits: w.in.Limits, Servers: w.in.Servers, BeforePush: w.in.BeforePush,
				})
			} else {
				got, err = DeleteEndpoint(ctx, w.in)
			}
			check(t, w, got, err)
		})
	}
}

// The ledger-size refusal (BeforePush) and the account-size refusal stop before anything is pushed, for a create and a
// delete; the size error names the endpoint (create: Endpoint.Sender, delete: Sender).
func TestWriteAccountSizeRefusalPushesNothingAndNamesTheEndpoint(t *testing.T) {
	runBoth(t, false, func(w *deleteWorld) {
		w.in.Limits = []listset.ServerLimits{{Server: "s1", MaxAccountJWT: 10}}
	}, func(t *testing.T, w *deleteWorld, got EndpointWritten, err error) {
		var se *EndpointSizeError
		if !errors.As(err, &se) || se.Owner != "foo" || se.Subject != "foo.c.core" || len(se.Problems) == 0 {
			t.Fatalf("err = %v", err)
		}
		if len(w.cluster.pushes) != 0 {
			t.Fatal("pushed")
		}
	})
}

func TestWriteAccountBeforePushRefusalPushesNothing(t *testing.T) {
	var seen string
	runBoth(t, false, func(w *deleteWorld) {
		w.in.BeforePush = func(tok string) error { seen = tok; return errors.New("the ledger cannot store it") }
	}, func(t *testing.T, w *deleteWorld, got EndpointWritten, err error) {
		if err == nil || !strings.Contains(err.Error(), "ledger") || seen != w.new || len(w.cluster.pushes) != 0 {
			t.Fatalf("err = %v, seen the record = %v, pushes = %d", err, seen == w.new, len(w.cluster.pushes))
		}
		if got.Token != "" {
			t.Errorf("token %q came back for a write that stopped before the push", got.Token)
		}
	})
}

// Fewer servers answer than the configuration lists: nothing is pushed, on the push path and on the rerun path.
func TestWriteAccountIncompleteServerSetPushesNothing(t *testing.T) {
	for _, done := range []bool{false, true} {
		name := "push path"
		if done {
			name = "rerun path"
		}
		t.Run(name, func(t *testing.T) {
			runBoth(t, done, func(w *deleteWorld) {
				w.cluster.names = []string{"s1"} // one of the two listed servers answers
				w.in.Servers = 2
			}, func(t *testing.T, w *deleteWorld, got EndpointWritten, err error) {
				if err == nil || !strings.Contains(err.Error(), "nothing was pushed") {
					t.Fatalf("err = %v", err)
				}
				if len(w.cluster.pushes) != 0 {
					t.Fatal("pushed")
				}
				if got.Proved != 0 || got.Done != done {
					t.Errorf("got %+v", got)
				}
			})
		})
	}
}

// A record that fails the local check (CheckBeforePush) stops before the push.
func TestWriteAccountLocalCheckFailureStopsBeforeThePush(t *testing.T) {
	runBoth(t, false, func(w *deleteWorld) {
		// a record of another account, signed by another key: it decodes and fits, and the local check refuses it
		w.rm.tok = accountTok(t, newKeys(t), "other")
	}, func(t *testing.T, w *deleteWorld, got EndpointWritten, err error) {
		if err == nil || !strings.Contains(err.Error(), "fails the local check") {
			t.Fatalf("err = %v", err)
		}
		if len(w.cluster.pushes) != 0 {
			t.Fatal("pushed")
		}
	})
}

// REQ-011: every server that took the push is proved, or the write is partial and names it: one that another server,
// which holds the record, has replaced since, and one that answered without being listed.
func TestWriteAccountProvesEveryServerThatTookThePush(t *testing.T) {
	for _, c := range []struct {
		name      string
		shape     func(w *deleteWorld)
		notProved string // "" when the write is proved
	}{
		{"one is replaced", func(w *deleteWorld) {
			w.cluster.afterPush = func() { w.cluster.replace("s2", "s3", w.new) }
		}, "s2"},
		{"an unlisted one answered and is gone", func(w *deleteWorld) { w.cluster.extraAck = "s3" }, "s3"},
		{"an unlisted one refused and is gone", func(w *deleteWorld) {
			w.cluster.extraAck, w.cluster.extraCode = "s3", 500
		}, "s3"},
		{"an unlisted one is there and holds the record", func(w *deleteWorld) {
			w.cluster.extraAck = "s3"
			w.cluster.afterPush = func() {
				w.cluster.names = append(w.cluster.names, "s3")
				w.cluster.set("s3", w.new)
			}
		}, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			runBoth(t, false, c.shape, func(t *testing.T, w *deleteWorld, got EndpointWritten, err error) {
				if c.notProved == "" {
					if err != nil || got.Proved != 3 {
						t.Fatalf("err = %v, got %+v", err, got)
					}
					return
				}
				var pe *PartialWriteError
				if !errors.As(err, &pe) || len(pe.NotTook) != 1 || pe.NotTook[c.notProved] == "" || pe.KeptPrevious {
					t.Fatalf("err = %v (%+v), want %s not proved", err, pe, c.notProved)
				}
			})
		})
	}
}

// A stored copy that gained a revocation after the first read stops the push, and the record is built once more. A
// second loss is refused, with nothing pushed (#2903).
func TestWriteAccountBuildsAgainWhenARevocationWouldBeLost(t *testing.T) {
	for _, c := range []struct {
		name          string
		lost          []string
		reads, pushes int
	}{
		{"once", []string{"UKEY"}, 2, 1},
		{"twice", []string{"UKEY", "UKEY"}, 2, 0},
	} {
		check := func(t *testing.T, cl *fakeCluster, lost *lostKeys, got EndpointWritten, err error) {
			t.Helper()
			var le *LostRevocationError
			if c.pushes == 0 && (!errors.As(err, &le) || le.Key != "UKEY" || got.Token != "") || c.pushes > 0 && err != nil {
				t.Errorf("err = %v, got %+v", err, got)
			}
			if lost.reads != c.reads || len(cl.pushes) != c.pushes {
				t.Errorf("%d reads before a push and %d pushes, want %d and %d", lost.reads, len(cl.pushes), c.reads, c.pushes)
			}
		}
		t.Run(c.name, func(t *testing.T) {
			runBoth(t, false, func(w *deleteWorld) { w.rm.lost = &lostKeys{keys: c.lost} },
				func(t *testing.T, w *deleteWorld, got EndpointWritten, err error) {
					check(t, w.cluster, w.rm.lost, got, err)
				})
			t.Run("reissue", func(t *testing.T) {
				w := newRevokeWorld(t)
				w.rv.lost = &lostKeys{keys: c.lost}
				got, err := RevokeEndpointUsers(context.Background(), w.in)
				check(t, w.cluster, w.rv.lost, got, err)
			})
		})
	}
}

// A server set that is not complete after the push cannot prove the write.
func TestWriteAccountProofNeedsTheWholeServerSet(t *testing.T) {
	shape := func(w *deleteWorld) {
		w.cluster.extraAck = "s3"
		w.cluster.afterPush = func() {
			w.cluster.names = append(w.cluster.names, "s3")
			w.cluster.set("s3", w.new)
			w.cluster.expected = 4
		}
	}
	runBoth(t, false, shape, func(t *testing.T, _ *deleteWorld, got EndpointWritten, err error) {
		if err == nil || !strings.Contains(err.Error(), "the write could not be proved") || got.Proved != 0 {
			t.Fatalf("err = %v, got %+v", err, got)
		}
	})
}
