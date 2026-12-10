package enroll_test

import (
	"context"
	"errors"
	"testing"

	"github.com/nats-io/jwt/v2"
	"github.com/nats-io/nkeys"

	"github.com/bogworks/mash/internal/enroll"
)

// scopedKey returns a Deps.Scoped over one fresh account-signing key.
func scopedKey(t *testing.T) func(context.Context) (nkeys.KeyPair, error) {
	t.Helper()
	kp, err := nkeys.CreateAccount()
	if err != nil {
		t.Fatal(err)
	}
	return func(context.Context) (nkeys.KeyPair, error) { return kp, nil }
}

func TestScopedGenerationStampsAndSignsWithScopedKey(t *testing.T) {
	h := newEnv(t)
	ctx := context.Background()
	h.d.Generation = func(context.Context) (int, error) { return 3, nil }
	h.d.Scoped = scopedKey(t)
	kp, _ := h.d.Scoped(ctx)
	spub, _ := kp.PublicKey()
	a := addr("scoped")
	_, pub := newKey(t)
	res, err := enroll.Create(ctx, h.d, enroll.Request{Addr: a, PublicKey: pub})
	if err != nil {
		t.Fatal(err)
	}
	uc, err := jwt.DecodeUserClaims(res.JWT)
	if err != nil {
		t.Fatal(err)
	}
	if uc.Issuer != spub || uc.IssuerAccount != h.e.Account || !uc.HasEmptyPermissions() || uc.Name != a.String() {
		t.Errorf("claims: issuer %s (want %s) issuer_account %s scoped %v name %s", uc.Issuer, spub, uc.IssuerAccount, uc.HasEmptyPermissions(), uc.Name)
	}
	rec, found, err := h.adm.IssuedByKey(ctx, pub)
	if err != nil {
		t.Fatal(err)
	}
	if !found || rec.Generation != 3 {
		t.Fatalf("record: found %v generation %d, want 3", found, rec.Generation)
	}
}

func TestGenerationWithoutScopedStampsZero(t *testing.T) {
	h := newEnv(t)
	ctx := context.Background()
	h.d.Generation = func(context.Context) (int, error) { return 3, nil }
	a := addr("legacy")
	_, old := newKey(t)
	if _, err := enroll.Create(ctx, h.d, enroll.Request{Addr: a, PublicKey: old}); err != nil {
		t.Fatal(err)
	}
	_, nw := newKey(t)
	if _, err := enroll.Reissue(ctx, h.d, a, nw); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{old, nw} {
		rec, found, err := h.adm.IssuedByKey(ctx, k)
		if err != nil {
			t.Fatal(err)
		}
		if !found || rec.Generation != 0 {
			t.Errorf("record of %.8s: found %v generation %d, want 0 (no Scoped)", k, found, rec.Generation)
		}
	}
}

func TestGenerationStampedOnIssueRecords(t *testing.T) {
	h := newEnv(t)
	ctx := context.Background()
	h.d.Generation = func(context.Context) (int, error) { return 7, nil }
	h.d.Scoped = scopedKey(t)
	a := addr("gen")
	_, old := newKey(t)
	if _, err := enroll.Create(ctx, h.d, enroll.Request{Addr: a, PublicKey: old}); err != nil {
		t.Fatal(err)
	}
	_, nw := newKey(t)
	if _, err := enroll.Reissue(ctx, h.d, a, nw); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{old, nw} {
		rec, found, err := h.adm.IssuedByKey(ctx, k)
		if err != nil {
			t.Fatal(err)
		}
		if !found || rec.Generation != 7 {
			t.Errorf("record of %.8s: found %v generation %d, want 7", k, found, rec.Generation)
		}
	}
}

func TestGenerationZeroWhenNil(t *testing.T) {
	h := newEnv(t)
	ctx := context.Background()
	_, pub := newKey(t)
	if _, err := enroll.Create(ctx, h.d, enroll.Request{Addr: addr("nogen"), PublicKey: pub}); err != nil {
		t.Fatal(err)
	}
	rec, found, err := h.adm.IssuedByKey(ctx, pub)
	if err != nil {
		t.Fatal(err)
	}
	if !found || rec.Generation != 0 {
		t.Fatalf("record: found %v generation %d, want 0", found, rec.Generation)
	}
}

func TestGenerationErrorRecordsNothing(t *testing.T) {
	h := newEnv(t)
	ctx := context.Background()
	boom := errors.New("ledger unreadable")
	a := addr("boom")
	_, old := newKey(t)
	if _, err := enroll.Create(ctx, h.d, enroll.Request{Addr: a, PublicKey: old}); err != nil {
		t.Fatal(err)
	}
	h.d.Generation = func(context.Context) (int, error) { return 0, boom }
	_, fresh := newKey(t)
	if _, err := enroll.Create(ctx, h.d, enroll.Request{Addr: addr("boom2"), PublicKey: fresh}); !errors.Is(err, boom) {
		t.Fatalf("create err = %v, want the generation error", err)
	}
	_, nw := newKey(t)
	if _, err := enroll.Reissue(ctx, h.d, a, nw); !errors.Is(err, boom) {
		t.Fatalf("reissue err = %v, want the generation error", err)
	}
	for _, k := range []string{fresh, nw} {
		if _, found, err := h.adm.IssuedByKey(ctx, k); err != nil {
			t.Fatal(err)
		} else if found {
			t.Errorf("key %.8s was recorded despite the error", k)
		}
	}
}
