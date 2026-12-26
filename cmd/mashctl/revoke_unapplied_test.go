package main

import (
	"context"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/bogworks/mash/internal/apply"
	"github.com/bogworks/mash/internal/config"
)

// unappliedRevoke makes every revocation fail as one the servers answered OK and did not apply.
func unappliedRevoke(t *testing.T) {
	t.Helper()
	old := revokeUsers
	t.Cleanup(func() { revokeUsers = old })
	revokeUsers = func(context.Context, config.Config, func(string) string, int, []string, io.Writer, func(string) time.Time, func(context.Context) error) (int, error) {
		return 0, &apply.ConfirmError{Listed: 1, Confirmed: 1, Msg: "long text", Unapplied: true}
	}
}

func TestEndpointNoServerAppliedNamesTheCause(t *testing.T) {
	for _, verb := range []string{"delete", "reissue"} {
		t.Run(verb, func(t *testing.T) {
			h := newFleetEnv(t)
			h.provisionDeclared("b")
			fakeRevoke(t, nil)
			unappliedRevoke(t)
			args := []string{"endpoint", verb, "o.g.b"}
			if verb == "delete" {
				args = append(args, "--yes")
			}
			out, errb, code := h.run(args...)
			all := out + errb
			for _, want := range []string{"no server applied the cancellation", "operator key", "do not restart a server", "repair:", "mashctl endpoint " + verb} {
				if !strings.Contains(all, want) {
					t.Errorf("%q not in %q", want, all)
				}
			}
			if code != 1 || strings.Contains(all, "long text") {
				t.Errorf("%d %q", code, all)
			}
		})
	}
}
