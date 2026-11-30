package main

// Regression tests for #1817 piece 5: mash no longer makes a "mash-adoption" bucket, and a server that still has one
// from an older mash is not flagged for it. Nothing here reads that bucket; the tests only check that init does not
// make it and that doctor does not notice it.

import (
	"context"
	"strings"
	"testing"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/bogworks/mash/internal/natsauth"
)

const oldAdoptionBucket = "mash-adoption"

// adoptionNames returns every stream on js whose name mentions "adoption" (a bucket's stream is KV_<bucket>).
func adoptionNames(t *testing.T, js jetstream.JetStream) []string {
	t.Helper()
	var got []string
	names := js.StreamNames(context.Background())
	for n := range names.Name() {
		if strings.Contains(strings.ToLower(n), "adoption") {
			got = append(got, n)
		}
	}
	if err := names.Err(); err != nil {
		t.Fatal(err)
	}
	return got
}

// requireOldValue fails unless the old bucket still holds the value the test put in it.
func requireOldValue(t *testing.T, js jetstream.JetStream) {
	t.Helper()
	kv, err := js.KeyValue(context.Background(), oldAdoptionBucket)
	if err != nil {
		t.Fatalf("the old bucket is gone: %v", err)
	}
	e, err := kv.Get(context.Background(), "old-key")
	if err != nil || string(e.Value()) != "old-value" {
		t.Fatalf("the old bucket's data changed: %v", err)
	}
}

// After init, Alice's server has no adoption bucket, and a second init does not make one. An old bucket that is
// already there stays.
func TestInitMakesNoAdoptionBucket(t *testing.T) {
	e := newApplyEnv(t)
	a := newIniter(t, e)
	for i := 1; i <= 2; i++ {
		if out, errb, code := a.init(); code != 0 {
			t.Fatalf("init %d: %d\n%s\n%s", i, code, out, errb)
		}
		js, err := jetstream.New(e.connect(natsauth.UserCredentials(e.pl.Creds)))
		if err != nil {
			t.Fatal(err)
		}
		if got := adoptionNames(t, js); len(got) != 0 {
			t.Fatalf("after init %d, streams mention adoption: %q", i, got)
		}
		if _, err := js.KeyValue(context.Background(), oldAdoptionBucket); err == nil {
			t.Fatalf("after init %d, bucket %s exists", i, oldAdoptionBucket)
		}
	}
	// A server that already has the old bucket, as after an upgrade: the real init succeeds and leaves it alone.
	js, err := jetstream.New(e.connect(natsauth.UserCredentials(e.pl.Creds)))
	if err != nil {
		t.Fatal(err)
	}
	kv, err := js.CreateKeyValue(context.Background(), jetstream.KeyValueConfig{Bucket: oldAdoptionBucket})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := kv.Put(context.Background(), "old-key", []byte("old-value")); err != nil {
		t.Fatal(err)
	}
	if out, errb, code := a.init(); code != 0 {
		t.Fatalf("init over an old bucket: %d\n%s\n%s", code, out, errb)
	}
	requireOldValue(t, js)
}

// A server that already has an old mash-adoption bucket (Bob's, from an older mash): init succeeds and leaves it
// alone, and doctor (plain, --strict, --audit-users, text and JSON) prints and returns what it does without the
// bucket, and never says adoption.
func TestDoctorIgnoresAnOldAdoptionBucket(t *testing.T) {
	f := newAuditEnv(t)
	f.endpoint(t, ad("a"))
	f.endpoint(t, ad("b"))
	ctx := context.Background()

	type result struct {
		out, errb string
		code      int
	}
	argSets := [][]string{
		{"doctor"}, {"doctor", "--json"}, {"doctor", "--strict"},
		{"doctor", "--audit-users"}, {"doctor", "--audit-users", "--json"},
	}
	run := func() []result {
		var rs []result
		for _, args := range argSets {
			out, errb, code := ctlRun(t, f.e, args...)
			rs = append(rs, result{out, errb, code})
		}
		return rs
	}
	without := run()

	kv, err := f.js.CreateKeyValue(ctx, jetstream.KeyValueConfig{Bucket: oldAdoptionBucket})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := kv.Put(ctx, "old-key", []byte("old-value")); err != nil {
		t.Fatal(err)
	}
	if got := adoptionNames(t, f.js); len(got) != 1 || got[0] != "KV_"+oldAdoptionBucket {
		t.Fatalf("setup: streams mentioning adoption: %q", got)
	}
	// Init over it, as after an upgrade: it succeeds and does not delete the bucket.
	makeStorageFor(t, f.e)
	requireOldValue(t, f.js)

	with := run()
	for i, args := range argSets {
		w, g := without[i], with[i]
		if g != w {
			t.Errorf("%v differs with an adoption bucket:\nwithout: %d %q %q\nwith:    %d %q %q", args, w.code, w.out, w.errb, g.code, g.out, g.errb)
		}
		if s := strings.ToLower(g.out + g.errb); strings.Contains(s, "adoption") {
			t.Errorf("%v mentions adoption:\n%s\n%s", args, g.out, g.errb)
		}
	}
	// The plain run has no problem, and its one warning is the fixture's missing system credentials, not the bucket.
	if with[0].code != 0 || !strings.Contains(with[0].out, "No problems, 1 warning.") {
		t.Errorf("doctor with an old bucket: exit %d\n%s", with[0].code, with[0].out)
	}
	requireOldValue(t, f.js) // doctor, run five ways above, did not touch the data either
	rep, by, code := doctorJSON(t, f.run(t))
	if code != 0 || rep.Problems != 0 || rep.Warnings != 1 || by["storage"].State != "ok" || by["keys"].State != "warn" {
		t.Errorf("doctor --json with an old bucket: %d %+v", code, rep)
	}
}
