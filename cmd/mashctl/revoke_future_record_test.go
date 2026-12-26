package main

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/bogworks/mash/internal/admin"
	"github.com/bogworks/mash/internal/ctl"
	"github.com/bogworks/mash/internal/store"
	"github.com/bogworks/mash/internal/testenv"
	"github.com/nats-io/nats.go/jetstream"
)

// recordIssuedAt rewrites the issue record of pub so its issued_at is at.
func (h *fleetEnv) recordIssuedAt(pub string, at time.Time) {
	h.t.Helper()
	adm, err := admin.New(h.e.Conn(h.t, h.e.AdminCreds), h.e.Owner, h.e.AccountKey())
	if err != nil {
		h.t.Fatal(err)
	}
	rec := h.issued()[pub]
	rec.IssuedAt = at.UTC().Format(time.RFC3339)
	if err := adm.RecordIssued(context.Background(), rec); err != nil {
		h.t.Fatal(err)
	}
}

func TestEndpointDeleteRefusesAKeyTheRecordDatesInTheFuture(t *testing.T) {
	h := newFleetEnv(t)
	h.seedMeta(ad("n"), admin.Meta{Labels: map[string]string{"env": "green"}}, nil)
	_, pub := h.credsClaims(ad("n"))
	h.recordIssuedAt(pub, time.Now().Add(clockBehind))
	calls := fakeRevoke(t, nil)
	recs := h.records()

	out, errb, code := h.run("endpoint", "delete", "o.g.n", "--yes")
	if code != 1 || out != "" || !strings.Contains(errb, "n's current creds JWT claims it was issued in the future (") || !strings.Contains(errb, "fix this machine's clock") || !strings.Contains(errb, "nothing was changed") {
		t.Fatalf("%d %q %q", code, out, errb)
	}
	noSecrets(t, out, errb)
	if len(*calls) != 0 || len(h.records()) != len(recs) || h.issued()[pub].RevokedAt != "" {
		t.Fatalf("something changed: calls %+v records %v", *calls, h.records())
	}

	// Re-recording the key with a time in the past does not clear the future-dated revision: still refused.
	h.recordIssuedAt(pub, time.Now().Add(-clockBehind))
	out, errb, code = h.run("endpoint", "delete", "o.g.n", "--yes")
	if code != 1 || len(*calls) != 0 || !strings.Contains(errb, "an earlier credential of this key was dated in the future") {
		t.Fatalf("%d %q %q calls %+v", code, out, errb, *calls)
	}
}

func TestEndpointDeleteWarnsAndRevokesWithoutARecord(t *testing.T) {
	h := newFleetEnv(t)
	u := h.provisionDeclared("a") // not minted through the issue path: no issue record
	calls := fakeRevoke(t, nil)
	out, errb, code := h.run("endpoint", "delete", "o.g.a", "--yes")
	if code != 0 || len(*calls) != 1 || (*calls)[0].users[0] != u {
		t.Fatalf("%d %q %q calls %+v", code, out, errb, *calls)
	}
	if want := "warning: user key " + u + " has no issue record, so a future-dated credential cannot be ruled out; revoking anyway\n"; !strings.Contains(unfold(errb), want) {
		t.Fatalf("stderr %q lacks %q", errb, want)
	}
	if strings.Count(errb, "no issue record") != 1 {
		t.Fatalf("want one warning: %q", errb)
	}
}

func TestCheckNotFutureIssued(t *testing.T) {
	h := newFleetEnv(t)
	var pubs []string
	for _, n := range []string{"p", "q", "r"} {
		h.seedMeta(ad(n), admin.Meta{Labels: map[string]string{"env": "green"}}, nil)
		_, pub := h.credsClaims(ad(n))
		pubs = append(pubs, pub)
	}
	adm, err := admin.New(h.e.Conn(h.t, h.e.AdminCreds), h.e.Owner, h.e.AccountKey())
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	now := time.Now().Add(time.Hour)
	targets := []ctl.RevokeTarget{{Name: "p", Key: pubs[0]}, {Name: "q", Key: pubs[1]}, {Name: "r", Key: pubs[2]}}

	var errb strings.Builder
	if _, err := ctl.CheckNotFutureIssued(ctx, adm, targets, now, &errb); err != nil || errb.String() != "" {
		t.Fatalf("all in the past: %v %q", err, errb.String())
	}

	// One future-dated key refuses the whole set, and an unrecorded key beside it only warns.
	h.recordIssuedAt(pubs[1], now.Add(time.Hour))
	unrecorded := testenvKey(t, h.e)
	errb.Reset()
	_, err = ctl.CheckNotFutureIssued(ctx, adm, append([]ctl.RevokeTarget{{Key: unrecorded}}, targets...), now, &errb)
	if err == nil || !strings.HasPrefix(err.Error(), "q's current creds JWT claims it was issued in the future (") || !strings.Contains(err.Error(), "nothing was changed") {
		t.Fatalf("one future key: %v", err)
	}
	if !strings.Contains(unfold(errb.String()), "user key "+unrecorded+" has no issue record") {
		t.Fatalf("no warning for the unrecorded key: %q", errb.String())
	}
	// Without a name the short key is shown.
	_, err = ctl.CheckNotFutureIssued(ctx, adm, []ctl.RevokeTarget{{Key: pubs[1]}}, now, &errb)
	if err == nil || !strings.HasPrefix(err.Error(), pubs[1]+"'s current creds JWT") {
		t.Fatalf("unnamed: %v", err)
	}
}

// A missing bucket is an absent record: warn and go on.
func TestCheckNotFutureIssuedMissingBucketWarns(t *testing.T) {
	e := testenv.Start(t) // no issue-record bucket at all
	adm, err := admin.New(e.Conn(t, e.AdminCreds), e.Owner, e.AccountKey())
	if err != nil {
		t.Fatal(err)
	}
	var errb strings.Builder
	if _, err := ctl.CheckNotFutureIssued(context.Background(), adm, []ctl.RevokeTarget{{Key: testenvKey(t, e)}}, time.Now(), &errb); err != nil || !strings.Contains(unfold(errb.String()), "has no issue record") {
		t.Fatalf("missing bucket: %v %q", err, errb.String())
	}
}

// A lookup that fails for any other reason refuses.
func TestCheckNotFutureIssuedLookupErrorRefuses(t *testing.T) {
	e := testenv.Start(t)
	adm, err := admin.New(e.Conn(t, e.AdminCreds), e.Owner, e.AccountKey())
	if err != nil {
		t.Fatal(err)
	}
	key := testenvKey(t, e)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var errb strings.Builder
	_, err = ctl.CheckNotFutureIssued(ctx, adm, []ctl.RevokeTarget{{Key: key}}, time.Now(), &errb)
	if err == nil || !strings.Contains(err.Error(), "user key "+key+": its issue record could not be read") || !strings.Contains(err.Error(), "mashctl endpoint reissue <address>") || !strings.Contains(err.Error(), "nothing was changed") || errb.String() != "" {
		t.Fatalf("failed lookup: %v %q", err, errb.String())
	}
}

// A record whose issued_at is missing or not a time refuses endpoint delete before anything is revoked or removed.
func TestEndpointDeleteRefusesAMalformedIssueTime(t *testing.T) {
	for _, bad := range []string{"", "yesterday-ish"} {
		h := newFleetEnv(t)
		h.seedMeta(ad("n"), admin.Meta{Labels: map[string]string{"env": "green"}}, nil)
		_, pub := h.credsClaims(ad("n"))
		js, err := jetstream.New(h.e.Conn(h.t, h.e.AdminCreds))
		if err != nil {
			t.Fatal(err)
		}
		kv, err := testenv.Signed(context.Background(), js, store.IssuedBucket)
		if err != nil {
			t.Fatal(err)
		}
		rec := h.issued()[pub]
		rec.IssuedAt = bad // written straight to the bucket: RecordIssued fills an empty time
		raw, err := json.Marshal(rec)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := kv.Put(context.Background(), pub, raw); err != nil {
			t.Fatal(err)
		}
		calls := fakeRevoke(t, nil)
		recs := h.records()
		out, errb, code := h.run("endpoint", "delete", "o.g.n", "--yes")
		if code != 1 || out != "" || !strings.Contains(errb, "user key "+pub) || !strings.Contains(errb, "missing or malformed issued_at") || !strings.Contains(errb, "mashctl endpoint reissue <address>") || !strings.Contains(errb, "nothing was changed") {
			t.Fatalf("%q: %d %q %q", bad, code, out, errb)
		}
		if len(*calls) != 0 || len(h.records()) != len(recs) || h.issued()[pub].RevokedAt != "" {
			t.Fatalf("%q: something changed: calls %+v records %v", bad, *calls, h.records())
		}
	}
}

func testenvKey(t *testing.T, e *testenv.Env) string {
	t.Helper()
	_, pub := e.Mint(t, ad("x"))
	return pub
}

// recordRevisions writes one revision of pub's issue record per issued_at, in order, through the admin helper.
func (h *fleetEnv) recordRevisions(pub string, ats ...time.Time) {
	h.t.Helper()
	adm, err := admin.New(h.e.Conn(h.t, h.e.AdminCreds), h.e.Owner, h.e.AccountKey())
	if err != nil {
		h.t.Fatal(err)
	}
	rec := h.issued()[pub]
	for _, at := range ats {
		rec.IssuedAt = at.UTC().Format(time.RFC3339)
		if err := adm.RecordIssued(context.Background(), rec); err != nil {
			h.t.Fatal(err)
		}
	}
}

// recordOldRevisions is recordRevisions as an older mashctl wrote them: no max_issued_at.
func (h *fleetEnv) recordOldRevisions(pub string, ats ...time.Time) {
	h.t.Helper()
	rec := h.issued()[pub]
	for _, at := range ats {
		rec.IssuedAt = at.UTC().Format(time.RFC3339)
		h.putOldIssued(rec)
	}
}

func deleteAfterRevisions(t *testing.T, ats func() []time.Time) (h *fleetEnv, pub string, calls *[]revokeCall, out, errb string, code int) {
	return deleteAfter(t, false, ats)
}

// deleteAfter is deleteAfterRevisions with the revisions written as an older mashctl did when old is set.
func deleteAfter(t *testing.T, old bool, ats func() []time.Time) (h *fleetEnv, pub string, calls *[]revokeCall, out, errb string, code int) {
	t.Helper()
	h = newFleetEnv(t)
	h.seedMeta(ad("n"), admin.Meta{Labels: map[string]string{"env": "green"}}, nil)
	_, pub = h.credsClaims(ad("n"))
	if old {
		h.recordOldRevisions(pub, ats()...)
	} else {
		h.recordRevisions(pub, ats()...)
	}
	calls = fakeRevoke(t, nil)
	out, errb, code = h.run("endpoint", "delete", "o.g.n", "--yes")
	return
}

// A reissue that keeps the key after a clock rollback leaves the latest revision in the past while an older JWT is
// dated in the future: endpoint delete still refuses.
func TestEndpointDeleteRefusesWhenAnEarlierRevisionIsFutureDated(t *testing.T) {
	h, pub, calls, out, errb, code := deleteAfterRevisions(t, func() []time.Time {
		return []time.Time{time.Now().Add(clockBehind), time.Now().Add(-clockBehind)}
	})
	if code != 1 || out != "" || !strings.Contains(errb, "n: an earlier credential of this key was dated in the future (") || !strings.Contains(errb, "nothing was changed") {
		t.Fatalf("%d %q %q", code, out, errb)
	}
	if len(*calls) != 0 || h.issued()[pub].RevokedAt != "" {
		t.Fatalf("something changed: %+v", *calls)
	}
}

func TestEndpointDeleteRevokesWhenEveryRevisionIsPast(t *testing.T) {
	h, pub, calls, out, errb, code := deleteAfterRevisions(t, func() []time.Time {
		return []time.Time{time.Now().Add(-3 * time.Hour), time.Now().Add(-2 * time.Hour), time.Now().Add(-time.Hour)}
	})
	if code != 0 || len(*calls) != 1 || (*calls)[0].users[0] != pub || h.issued()[pub].RevokedAt == "" {
		t.Fatalf("%d %q %q calls %+v", code, out, errb, *calls)
	}
}

// A key at the history cap whose entries carry max_issued_at is checked by the newest issue time they hold: all past,
// the revocation goes on.
func TestEndpointDeleteCoveredHistoryAtTheCap(t *testing.T) {
	h, pub, calls, out, errb, code := deleteAfter(t, false, func() []time.Time {
		var ats []time.Time
		for i := 0; i < store.IssuedHistory+1; i++ {
			ats = append(ats, time.Now().Add(-time.Hour))
		}
		return ats
	})
	if h.issuedHistory(pub) != store.IssuedHistory {
		t.Fatalf("history holds %d, want the cap", h.issuedHistory(pub))
	}
	if code != 0 || len(*calls) != 1 || h.issued()[pub].RevokedAt == "" {
		t.Fatalf("%d %q %q calls %+v", code, out, errb, *calls)
	}
}

// At the history cap the oldest revisions are gone: all retained past cannot show the older ones were not future-dated,
// when no entry carries max_issued_at.
func TestEndpointDeleteRefusesAtTheHistoryCap(t *testing.T) {
	past := func() []time.Time {
		var ats []time.Time
		for i := 0; i < store.IssuedHistory+1; i++ {
			ats = append(ats, time.Now().Add(-time.Hour))
		}
		return ats
	}
	h, pub, calls, out, errb, code := deleteAfter(t, true, past)
	if h.issuedHistory(pub) != store.IssuedHistory {
		t.Fatalf("history holds %d, want the cap", h.issuedHistory(pub))
	}
	if code != 1 || out != "" || !strings.Contains(errb, "the key has been re-recorded 64 times or more; its oldest issue times are no longer kept; cannot show that no earlier credential is dated in the future") || !strings.Contains(errb, "nothing was changed") {
		t.Fatalf("%d %q %q", code, out, errb)
	}
	if len(*calls) != 0 || h.issued()[pub].RevokedAt != "" {
		t.Fatalf("something changed: %+v", *calls)
	}

	// With a retained future-dated revision the usual message is given instead.
	_, _, _, out, errb, code = deleteAfter(t, true, func() []time.Time {
		ats := past()
		ats[10] = time.Now().Add(clockBehind)
		return ats
	})
	if code != 1 || out != "" || !strings.Contains(errb, "an earlier credential of this key was dated in the future (") || strings.Contains(errb, "re-recorded") {
		t.Fatalf("%d %q %q", code, out, errb)
	}
}

// A malformed older revision refuses even when the latest is fine.
func TestEndpointDeleteRefusesAMalformedOlderRevision(t *testing.T) {
	h := newFleetEnv(t)
	h.seedMeta(ad("n"), admin.Meta{Labels: map[string]string{"env": "green"}}, nil)
	_, pub := h.credsClaims(ad("n"))
	js, err := jetstream.New(h.e.Conn(h.t, h.e.AdminCreds))
	if err != nil {
		t.Fatal(err)
	}
	kv, err := testenv.Signed(context.Background(), js, store.IssuedBucket)
	if err != nil {
		t.Fatal(err)
	}
	rec := h.issued()[pub]
	rec.IssuedAt = "yesterday-ish"
	raw, _ := json.Marshal(rec)
	if _, err := kv.Put(context.Background(), pub, raw); err != nil {
		t.Fatal(err)
	}
	h.recordRevisions(pub, time.Now().Add(-time.Hour))
	calls := fakeRevoke(t, nil)
	out, errb, code := h.run("endpoint", "delete", "o.g.n", "--yes")
	if code != 1 || out != "" || !strings.Contains(errb, "missing or malformed issued_at") || !strings.Contains(errb, "nothing was changed") || len(*calls) != 0 {
		t.Fatalf("%d %q %q", code, out, errb)
	}
}

// Entries nobody signed may have pushed a key's signed ones out: a key that is given up is then cancelled for every issue
// time. A key the endpoint keeps (renew) is not, nor one whose signed entry carries max_issued_at.
func TestTheTimeOfARevocationWithAPushedOutHistory(t *testing.T) {
	h := newFleetEnv(t)
	ctx, now := context.Background(), time.Now().Add(time.Hour)
	key := func(name string, covered bool) string {
		h.seed(ad(name))
		_, pub := h.credsClaims(ad(name))
		rec := h.issued()[pub]
		for range store.IssuedHistory - 1 {
			h.putUnsignedIssued(pub)
		}
		if covered { // the first signed entry is still there, so this one can say what the latest time is
			if err := h.adminOf().RecordIssued(ctx, rec); err != nil {
				t.Fatal(err)
			}
		} else {
			h.putOldIssued(rec)
		}
		return pub // the first signed entry is pushed out
	}
	open, covered := key("open", false), key("covered", true)
	for _, c := range []struct {
		target ctl.RevokeTarget
		want   time.Time
		warns  bool
	}{
		{ctl.RevokeTarget{Key: open}, ctl.RevokedForAll, false},
		{ctl.RevokeTarget{Key: open, Kept: true}, now, true},
		{ctl.RevokeTarget{Key: covered}, now, false},
	} {
		var errb strings.Builder
		at, err := ctl.CheckNotFutureIssued(ctx, h.adminOf(), []ctl.RevokeTarget{c.target}, now, &errb)
		if err != nil || !at[c.target.Key].Equal(c.want) || strings.Contains(unfold(errb.String()), "did not sign") != c.warns {
			t.Errorf("%+v: %v %v %q", c.target, at, err, errb.String())
		}
	}
}
