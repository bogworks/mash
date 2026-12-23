package main

import (
	"strings"
	"testing"
)

// A file name is printed on one line as it is typed: folding it would change its double spaces, and the line would name
// no file. A long relative name has nothing but the row's own mark to say it is a path.
func TestEndpointPrintsAFileNameAsTyped(t *testing.T) {
	h := newFleetEnv(t)
	fakeRevoke(t, nil)
	t.Chdir(t.TempDir())
	const tail = "  has  double  spaces  and  is  far  longer  than  the  eighty  cells  of  a  line.creds"
	printed := func(row, name string, args ...string) {
		t.Helper()
		so, se, code := h.run(args...)
		if code != 0 || !strings.Contains(so, row) || !strings.Contains(so, name) {
			t.Errorf("%v: %d, want %q and %q whole in %q %q", args, code, row, name, so, se)
		}
	}
	printed("Join file", "join"+tail, "endpoint", "create", ad("p1").String(), "--out", "join"+tail)
	printed("Join file", "again"+tail, "endpoint", "reissue", ad("p1").String(), "--out", "again"+tail)
}
