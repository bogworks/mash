package enroll_test

import (
	"context"
	"testing"
	"time"

	"github.com/nats-io/jwt/v2"

	"github.com/bogworks/mash/internal/enroll"
)

func TestIssuedLater(t *testing.T) {
	at := time.Unix(1_000_000, 900_000_000)
	for _, c := range []struct {
		iat  int64
		want bool
	}{{999_999, false}, {1_000_000, false}, {1_000_001, true}} {
		if got := enroll.IssuedLater(c.iat, at); got != c.want {
			t.Errorf("iat %d: %v", c.iat, got)
		}
	}
	if !enroll.IssuedLater(1, time.Time{}) {
		t.Error("an iat is not later than the zero time")
	}
}

// A credential that is not issued later than Deps.IssuedAfter is refused before anything is recorded or revoked.
func TestIssuedAfterRefusesBeforeTheIssueRecord(t *testing.T) {
	h := newEnv(t)
	ctx := context.Background()
	_, pub := newKey(t)
	a := addr("cb")
	nothing := func() {
		t.Helper()
		if _, found, err := h.adm.IssuedByKey(ctx, pub); err != nil || found {
			t.Fatalf("an issue record: %v %v", found, err)
		}
		if h.directoryKeys() != 0 {
			t.Fatal("a directory record")
		}
	}
	d := h.d
	d.IssuedAfter = time.Now().Add(time.Hour)
	_, err := enroll.Create(ctx, d, enroll.Request{Addr: a, PublicKey: pub})
	wantCode(t, err, enroll.CodeClockBehind)
	nothing()

	d.IssuedAfter = time.Unix(time.Now().Unix()-1, 0)
	res, err := enroll.Create(ctx, d, enroll.Request{Addr: a, PublicKey: pub})
	if err != nil {
		t.Fatal(err)
	}
	if uc, err := jwt.DecodeUserClaims(res.JWT); err != nil || uc.IssuedAt <= d.IssuedAfter.Unix() {
		t.Fatalf("iat: %v", err)
	}

	before, _, err := h.adm.IssuedByKey(ctx, pub)
	if err != nil {
		t.Fatal(err)
	}
	d.IssuedAfter = time.Now().Add(time.Hour)
	_, other := newKey(t)
	for _, key := range []string{pub, other} {
		_, err = enroll.Reissue(ctx, d, a, key)
		wantCode(t, err, enroll.CodeClockBehind)
	}
	if _, found, err := h.adm.IssuedByKey(ctx, other); err != nil || found || len(h.revoked) != 0 {
		t.Fatalf("recorded %v, revoked %v, %v", found, h.revoked, err)
	}
	if after, _, err := h.adm.IssuedByKey(ctx, pub); err != nil || after.IssuedAt != before.IssuedAt || after.Purpose != before.Purpose {
		t.Fatalf("the record changed: %+v %v", after, err)
	}
}
