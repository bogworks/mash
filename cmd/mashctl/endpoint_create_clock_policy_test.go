//go:build policy

package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bogworks/mash/internal/apply"
	"github.com/bogworks/mash/internal/config"
	"github.com/bogworks/mash/internal/policyapply"
)

// Under a policy, with this machine's clock behind a revocation of the whole account, a create of a supplied or staged
// key is refused before the account write, which is what changes the account and the policy ledger (#2764).
func TestCreateUnderPolicyClockBehindBeforeTheWrite(t *testing.T) {
	for _, mode := range []string{"public-key", "staged"} {
		t.Run(mode, func(t *testing.T) {
			s := newShowEnv(t, true)
			s.state(3, 0, policyapply.StateApplied)
			fake := useFakeCreate(t, s)
			var at time.Time // the revocation of the whole account; no entry of the key's own
			prev := keyRevokedAt
			keyRevokedAt = func(context.Context, config.Config, func(string) string, int, string, revRead) (apply.KeyRevocationTimes, error) {
				return apply.KeyRevocationTimes{Latest: at}, nil
			}
			t.Cleanup(func() { keyRevokedAt = prev })
			out := t.TempDir()
			join := filepath.Join(out, "k.join")
			addr := testenvOwnerAddr("dev", "clk")
			args := []string{"endpoint", "create", addr, "--out", join}
			pub := ""
			if mode == "public-key" {
				var file string
				pub, file, _ = epKey(t, out, "k")
				args = append(args, "--public-key", file)
			} else {
				// A write that reached some servers leaves the staged key for the rerun.
				fake.err = &policyapply.PartialWriteError{Took: []string{"nats1"}, NotTook: map[string]string{"nats2": "down"}}
				if _, se, code := s.run(args...); code != 1 {
					t.Fatalf("first run: exit %d, stderr %q", code, se)
				}
				fake.err, fake.calls = nil, nil
				if pub = epStagedPub(join + ".pending"); pub == "" {
					t.Fatal("no staged key")
				}
			}

			at = time.Now().Add(time.Hour)
			_, se, code := s.run(args...)
			if code != 1 || !strings.Contains(se, "clock is behind the revocation") {
				t.Fatalf("exit %d, stderr %q", code, se)
			}
			if len(fake.calls) != 0 || fake.finished != 0 {
				t.Errorf("the account write ran: %v", fake.calls)
			}
			if _, found, err := s.adminOf().IssuedByKey(context.Background(), pub); err != nil || found {
				t.Errorf("issue record: found %v, err %v", found, err)
			}
			if _, err := os.Lstat(join); err == nil {
				t.Error("a join file was written")
			}
			if mode == "staged" {
				if have := epStagedPub(join + ".pending"); have != pub {
					t.Errorf("the staged key was not kept: %q", have)
				}
			}
		})
	}
}
