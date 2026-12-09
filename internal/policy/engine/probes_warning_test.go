package engine

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/bogworks/mash/internal/policyapply"
)

type fakeMinted []string

func (f fakeMinted) Minted() []string { return f }

type fakeRevoker struct{ err error }

func (f fakeRevoker) Revoke(context.Context, []string) (string, error) { return "", f.err }

func TestRevokeAfterGate(t *testing.T) {
	ctx := context.Background()
	rec := nopRecord{}
	srcs := []policyapply.MintedSource{fakeMinted{"B", "A"}, nil, fakeMinted{"A", "C"}}
	boom := errors.New("push failed")

	t.Run("revoke fails after a passing apply", func(t *testing.T) {
		err := revokeAfterGate(ctx, fakeRevoker{boom}, rec, nil, srcs...)
		var pe *ProbesNotRevokedError
		if !errors.As(err, &pe) {
			t.Fatalf("no ProbesNotRevokedError: %v", err)
		}
		if got := pe.Credentials; len(got) != 3 || got[0] != "A" || got[1] != "B" || got[2] != "C" {
			t.Errorf("Credentials = %v, want [A B C]", got)
		}
		if !errors.Is(err, boom) || err.Error() != "revoke the probes: push failed" {
			t.Errorf("error = %q", err)
		}
	})
	t.Run("apply and revoke both fail", func(t *testing.T) {
		applyErr := errors.New("gate refused")
		err := revokeAfterGate(ctx, fakeRevoker{boom}, rec, applyErr, srcs...)
		var pe *ProbesNotRevokedError
		if !errors.As(err, &pe) || len(pe.Credentials) == 0 {
			t.Fatalf("no ProbesNotRevokedError: %v", err)
		}
		if !errors.Is(err, applyErr) {
			t.Errorf("apply error lost: %v", err)
		}
	})
	t.Run("record update fails after the servers revoked", func(t *testing.T) {
		err := revokeAfterGate(ctx, fakeRevoker{}, failMarkRecord{}, nil, srcs...)
		var pe *ProbesNotRevokedError
		if !errors.As(err, &pe) {
			t.Fatalf("no ProbesNotRevokedError: %v", err)
		}
		if len(pe.Credentials) != 0 {
			t.Errorf("Credentials = %v, want none", pe.Credentials)
		}
		if got := pe.NotRecorded; len(got) != 3 || got[0] != "A" || got[1] != "B" || got[2] != "C" {
			t.Errorf("NotRecorded = %v, want [A B C]", got)
		}
	})
	t.Run("server failure leaves NotRecorded empty", func(t *testing.T) {
		var pe *ProbesNotRevokedError
		if err := revokeAfterGate(ctx, fakeRevoker{boom}, failMarkRecord{}, nil, srcs...); !errors.As(err, &pe) ||
			len(pe.Credentials) != 3 || len(pe.NotRecorded) != 0 {
			t.Errorf("err = %v, pe = %+v", err, pe)
		}
	})
	t.Run("revoke succeeds", func(t *testing.T) {
		applyErr := errors.New("gate refused")
		if err := revokeAfterGate(ctx, fakeRevoker{}, rec, nil, srcs...); err != nil {
			t.Errorf("unexpected error: %v", err)
		}
		err := revokeAfterGate(ctx, fakeRevoker{}, rec, applyErr, srcs...)
		var pe *ProbesNotRevokedError
		if errors.As(err, &pe) || err != applyErr {
			t.Errorf("error = %v, want the apply error alone", err)
		}
	})
}

type nopRecord struct{}

func (nopRecord) Add(context.Context, policyapply.IssueEntry) error    { return nil }
func (nopRecord) MarkRevoked(context.Context, string, time.Time) error { return nil }
func (nopRecord) ByAddress(context.Context, string) ([]policyapply.IssueEntry, error) {
	return nil, nil
}

type failMarkRecord struct{ nopRecord }

func (failMarkRecord) MarkRevoked(context.Context, string, time.Time) error {
	return errors.New("disk full")
}
