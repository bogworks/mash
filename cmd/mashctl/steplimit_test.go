package main

import (
	"context"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/bogworks/mash/internal/apply"
	"github.com/bogworks/mash/internal/config"
)

// slowSteps makes the read of the earlier keys' revocations and the revocation itself take that long each, unless their context
// ends before.
func slowSteps(t *testing.T, read, revoke time.Duration) {
	t.Helper()
	wait := func(ctx context.Context, d time.Duration) error {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(d):
			return nil
		}
	}
	prevKeys, prevRevoke := keysRevokedAt, revokeUsers
	t.Cleanup(func() { keysRevokedAt, revokeUsers = prevKeys, prevRevoke })
	keysRevokedAt = func(ctx context.Context, cfg config.Config, env func(string) string, n int, ks []string) (map[string]apply.KeyRevocationTimes, error) {
		if err := wait(ctx, read); err != nil {
			return nil, err
		}
		return prevKeys(ctx, cfg, env, n, ks)
	}
	revokeUsers = func(ctx context.Context, cfg config.Config, env func(string) string, n int, users []string, out io.Writer, at func(string) time.Time, check func(context.Context) error) (int, error) {
		if err := wait(ctx, revoke); err != nil {
			return 0, err
		}
		return prevRevoke(ctx, cfg, env, n, users, out, at, check)
	}
}

// The reads before a revocation do not use up its time: a reissue whose read and whose revocation together take longer
// than admin_timeout finishes, with the old key cancelled, the directory on the new key and the file written.
func TestEndpointReissueRevocationHasItsOwnTime(t *testing.T) {
	for _, supplied := range []bool{false, true} {
		t.Run(map[bool]string{true: "public-key", false: "own key"}[supplied], func(t *testing.T) {
			w, old, calls := reissuedAlice(t)
			cur := w.key(againAlice)
			fakeRevocations(t, lostOnly(old))
			out, args := w.credsPath(againAlice), []string{"endpoint", "reissue", againAlice}
			if supplied {
				pub := newUserPub(t)
				fakeRevocations(t, func(k string) (apply.KeyRevocationTimes, error) {
					if k == pub {
						return apply.KeyRevocationTimes{}, nil
					}
					return lostOnly(old)(k)
				})
				out = out + ".join"
				args = append(args, "--out", out, "--public-key", pubFile(t, pub))
			}
			slowSteps(t, 5*time.Second, 5*time.Second)
			w.a.env["MASH_ADMIN_TIMEOUT"] = "8s"
			if r := w.run(args...); r.code != 0 {
				t.Fatalf("%d %q %q", r.code, r.out, r.errs)
			}
			if len(*calls) != 1 || len((*calls)[0].users) != 2 || w.key(againAlice) == cur {
				t.Errorf("calls %v, the directory names %s", *calls, w.key(againAlice))
			}
			if _, err := os.Stat(out); err != nil {
				t.Error(err)
			}
		})
	}
}

// The same for a delete that is run again and cancels a lost key.
func TestEndpointDeleteAgainRevocationHasItsOwnTime(t *testing.T) {
	w, key, _, calls := deletedAlice(t)
	fakeRevocations(t, lostOnly(key))
	slowSteps(t, 5*time.Second, 5*time.Second)
	w.a.env["MASH_ADMIN_TIMEOUT"] = "8s"
	if r := w.run("endpoint", "delete", againAlice, "--yes"); r.code != 0 || !strings.Contains(r.out, againLine) {
		t.Fatalf("%d %q %q", r.code, r.out, r.errs)
	}
	if len(*calls) != 1 {
		t.Errorf("calls %v", *calls)
	}
}

// The hint names a time that the config accepts, three times the one that was too short.
func TestStepLimitHintIsAConfigValue(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 0)
	defer cancel()
	for _, tc := range []struct {
		limit time.Duration
		want  string
	}{{100 * time.Millisecond, "300ms"}, {2 * time.Second, "6s"}, {0, "1m30s"}} {
		got, slow := (&stepLimit{cfg: config.Config{AdminTimeout: tc.limit}, cur: ctx}).hint("mashctl again")
		if !slow || got != "MASH_ADMIN_TIMEOUT="+tc.want+" mashctl again" {
			t.Errorf("%v: %q %v, want %s", tc.limit, got, slow, tc.want)
		}
		value, _, _ := strings.Cut(strings.TrimPrefix(got, "MASH_ADMIN_TIMEOUT="), " ")
		env := map[string]string{"MASH_ADMIN_TIMEOUT": value, "MASH_CONFIG_DIR": t.TempDir(), "HOME": t.TempDir()}
		get := func(k string) string { return env[k] }
		cfg, err := loadCtlConfig(get, config.LookupFromFunc(get), false)
		want := 3 * tc.limit
		if tc.limit == 0 {
			want = 3 * config.DefaultAdminTimeout
		}
		if err != nil || cfg.AdminTimeout != want {
			t.Errorf("%s: the config reads %v, %v", value, cfg.AdminTimeout, err)
		}
	}
}

// A step that still runs out of time says how to give it more. A failure for another reason keeps its own hint.
func TestEndpointStepLimitHint(t *testing.T) {
	const more = "hint: MASH_ADMIN_TIMEOUT=6s mashctl endpoint "
	w, _, _ := reissuedAlice(t)
	w.a.env["MASH_ADMIN_TIMEOUT"] = "2s"
	slowSteps(t, 0, time.Minute)
	r := w.run("endpoint", "reissue", againAlice)
	if r.code != 1 || !strings.Contains(unkept(flat(r.errs)), "may be partly reissued "+more+"reissue "+againAlice) {
		t.Errorf("reissue: %d %q %q", r.code, r.out, r.errs)
	}
	r = w.run("endpoint", "delete", againAlice, "--yes")
	if r.code != 1 || !strings.Contains(flat(r.errs), more+"delete "+againAlice) {
		t.Errorf("delete: %d %q %q", r.code, r.out, r.errs)
	}
	w.a.env["MASH_ADMIN_TIMEOUT"] = "30s"
	fakeRevoke(t, io.ErrUnexpectedEOF)
	if r = w.run("endpoint", "reissue", againAlice); r.code != 1 || strings.Contains(r.errs, "MASH_ADMIN_TIMEOUT") {
		t.Errorf("another failure: %d %q %q", r.code, r.out, r.errs)
	}
}
