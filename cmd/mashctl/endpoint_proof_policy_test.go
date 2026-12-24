//go:build policy

package main

import (
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/bogworks/mash/internal/policyapply"
)

// wantProof checks that detail names the servers as proved by the record they apply and by the record they store, as
// text or as JSON, and that plain does not.
func wantProof(t *testing.T, detail, plain, applied, stored string, asJSON bool) {
	t.Helper()
	if strings.Contains(plain, "proved") {
		t.Errorf("without --detail: %q", plain)
	}
	if !asJSON {
		flat := strings.Join(strings.Fields(detail), " ")
		if !strings.Contains(flat, "proved by applied record: "+applied) || !strings.Contains(flat, "proved by stored record: "+stored) {
			t.Errorf("with --detail: %q", detail)
		}
		return
	}
	var j struct {
		Applied []string `json:"proved_by_applied_record"`
		Stored  []string `json:"proved_by_stored_record"`
	}
	if err := json.Unmarshal([]byte(detail), &j); err != nil || !slices.Equal(j.Applied, []string{applied}) || !slices.Equal(j.Stored, []string{stored}) {
		t.Errorf("with --detail --json: %q (%v)", detail, err)
	}
}

// REQ-011: with --detail, delete and reissue under a policy say how each server was proved, as they do with none.
func TestDeleteAndReissueUnderPolicyReportProofKinds(t *testing.T) {
	for _, asJSON := range []bool{false, true} {
		name, extra := "text", []string(nil)
		if asJSON {
			name, extra = "json", []string{"--json"}
		}
		runs := func(t *testing.T, s *showEnv, args ...string) string {
			t.Helper()
			so, se, code := s.run(append(args, extra...)...)
			if code != 0 {
				t.Fatalf("%v: exit %d, stdout %q, stderr %q", args, code, so, se)
			}
			return so
		}
		t.Run("reissue "+name, func(t *testing.T) {
			s := newShowEnv(t, true)
			s.state(3, 0, policyapply.StateApplied)
			dir, _ := createUnderPolicy(t, s, "rei")
			fakeReissue(t, s, true)
			var out []string
			for i, more := range [][]string{{"--detail"}, nil} {
				_, file, _ := epKey(t, dir, "new"+string(rune('a'+i)))
				out = append(out, runs(t, s, append([]string{"endpoint", "reissue", ad("rei").String(), "--out", filepath.Join(dir, "n"+string(rune('a'+i))+".join"), "--public-key", file}, more...)...))
			}
			wantProof(t, out[0], out[1], "nats-2", "nats-10", asJSON)
		})
		t.Run("delete "+name, func(t *testing.T) {
			s := newShowEnv(t, true)
			s.state(3, 0, policyapply.StateApplied)
			createUnderPolicy(t, s, "gus")
			createUnderPolicy(t, s, "hal")
			fakeDelete(t, s, true)
			wantProof(t, runs(t, s, "endpoint", "delete", ad("gus").String(), "--yes", "--detail"),
				runs(t, s, "endpoint", "delete", ad("hal").String(), "--yes"), "nats-2", "nats-10", asJSON)
		})
		t.Run("delete again "+name, func(t *testing.T) {
			var out []string
			for _, more := range [][]string{{"--detail"}, nil} {
				s := deletedWithALostKey(t)
				s.state(1, 0, policyapply.StateApplied)
				fakeDelete(t, s, true)
				fakeRevocations(t, onOneServerOnly) // fakeDelete's revoke sets another
				out = append(out, runs(t, s, append([]string{"endpoint", "delete", "o.g.a"}, more...)...))
			}
			wantProof(t, out[0], out[1], "nats-1", "nats-3", asJSON)
		})
	}
}
