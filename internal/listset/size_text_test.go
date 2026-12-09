package listset

import (
	"strings"
	"testing"

	"github.com/bogworks/mash/internal/policy"
	"github.com/nats-io/jwt/v2"
)

func TestLimitMirrorsAgree(t *testing.T) {
	if DefaultMaxAccountJWT != jwt.MaxTokenSize {
		t.Errorf("DefaultMaxAccountJWT = %d, jwt.MaxTokenSize = %d", DefaultMaxAccountJWT, jwt.MaxTokenSize)
	}
	if DefaultMaxAccountJWT != policy.AccountJWTLimit {
		t.Errorf("DefaultMaxAccountJWT = %d, policy.AccountJWTLimit = %d", DefaultMaxAccountJWT, policy.AccountJWTLimit)
	}
}

func TestKiB(t *testing.T) {
	for _, tc := range []struct {
		n    int
		want string
	}{
		{-5, "0 KiB"},
		{0, "0 KiB"},
		{1, "0.1 KiB"},
		{50, "0.1 KiB"},
		{1023, "1.0 KiB"},
		{1024, "1 KiB"},
		{1025, "1.0 KiB"},
		{1024 + 51, "1.0 KiB"},
		{1024 + 52, "1.1 KiB"},
		{16 * 1024, "16 KiB"},
		{1048576, "1,024 KiB"},
		{1048986, "1,024.4 KiB"},
		{1048577, "1,024.0 KiB"},
		{1024 * 1024 * 1024, "1,048,576 KiB"},
	} {
		got := KiB(tc.n)
		if got != tc.want {
			t.Errorf("KiB(%d) = %q, want %q", tc.n, got, tc.want)
		}
	}
	for n := 1; n < 4096; n++ {
		if strings.HasPrefix(KiB(n), "0.0") {
			t.Fatalf("KiB(%d) = %q", n, KiB(n))
		}
	}
}

func TestRoom(t *testing.T) {
	for _, tc := range []struct {
		ceiling, endpoints, want int
	}{{486, 28, 458}, {486, 486, 0}, {486, 500, 0}, {0, 0, 0}} {
		if got := (EndpointSize{Ceiling: tc.ceiling, Endpoints: tc.endpoints}).Room(); got != tc.want {
			t.Errorf("Room(ceiling %d, endpoints %d) = %d, want %d", tc.ceiling, tc.endpoints, got, tc.want)
		}
	}
}

func TestSizeLine(t *testing.T) {
	for _, tc := range []struct {
		es   EndpointSize
		want string
	}{
		{EndpointSize{Endpoints: 28, Ceiling: 486, AccountBytes: 16 * 1024, Limit: 1 << 20},
			"size: 16 KiB of 1,024 KiB; room for about 458 more endpoints"},
		{EndpointSize{Endpoints: 485, Ceiling: 486, AccountBytes: 1 << 20, Limit: 1 << 20},
			"size: 1,024 KiB of 1,024 KiB; room for about 1 more endpoint"},
		{EndpointSize{Endpoints: 486, Ceiling: 486, AccountBytes: 1048986, Limit: 1 << 20},
			"size: 1,024.4 KiB of 1,024 KiB; no room for another endpoint"},
		{EndpointSize{Endpoints: 600, Ceiling: 486, AccountBytes: 0, Limit: 1 << 20},
			"size: 0 KiB of 1,024 KiB; no room for another endpoint"},
	} {
		if got := tc.es.SizeLine(); got != tc.want {
			t.Errorf("SizeLine() = %q, want %q", got, tc.want)
		}
		if strings.Contains(tc.es.SizeLine(), "\n") {
			t.Errorf("SizeLine is not one line")
		}
	}
}

func TestFullWarning(t *testing.T) {
	es := EndpointSize{Endpoints: 424, Ceiling: 466, AccountBytes: 960000, Limit: 1 << 20}
	got, ok := es.FullWarning("acme")
	want := "warning: the account that holds acme is 91% full: room for about 42 more endpoints"
	if !ok || got != want {
		t.Errorf("FullWarning = %q, %v; want %q, true", got, ok, want)
	}

	// Singular.
	one := EndpointSize{Endpoints: 485, Ceiling: 486, AccountBytes: 1 << 19, Limit: 1 << 20}
	got, ok = one.FullWarning("acme")
	if !ok || !strings.HasSuffix(got, "room for about 1 more endpoint") {
		t.Errorf("singular: %q, %v", got, ok)
	}

	// No room: still a warning, and still one line.
	full := EndpointSize{Endpoints: 486, Ceiling: 486, AccountBytes: 1 << 20, Limit: 1 << 20}
	got, ok = full.FullWarning("acme")
	if !ok || got != "warning: the account that holds acme is 100% full: room for about 0 more endpoints" {
		t.Errorf("full: %q, %v", got, ok)
	}

	// Exactly 10% of the ceiling is not a warning; one less is.
	at := EndpointSize{Endpoints: 900, Ceiling: 1000, AccountBytes: 1000, Limit: 1 << 20}
	if _, ok := at.FullWarning("acme"); ok {
		t.Errorf("room 100 of ceiling 1000 (exactly 10%%) warned")
	}
	at.Endpoints = 901
	if _, ok := at.FullWarning("acme"); !ok {
		t.Errorf("room 99 of ceiling 1000 did not warn")
	}

	// Plenty of room, nothing to compare with, no limit.
	if _, ok := (EndpointSize{Endpoints: 1, Ceiling: 486, Limit: 1 << 20}).FullWarning("acme"); ok {
		t.Errorf("warned with plenty of room")
	}
	if _, ok := (EndpointSize{}).FullWarning("acme"); ok {
		t.Errorf("warned on a zero value")
	}
}

func TestPercentCap(t *testing.T) {
	limit := 1 << 20
	for _, tc := range []struct{ bytes, want int }{
		{0, 0}, {limit / 2, 50}, {limit - 1, 99}, {limit*99/100 + 1, 99}, {limit, 100}, {limit + 1, 100}, {2 * limit, 200},
	} {
		if got := (EndpointSize{AccountBytes: tc.bytes, Limit: limit}).percentFull(); got != tc.want {
			t.Errorf("percentFull(%d) = %d, want %d", tc.bytes, got, tc.want)
		}
	}
	if got := (EndpointSize{AccountBytes: 5}).percentFull(); got != 0 {
		t.Errorf("percentFull with no limit = %d, want 0", got)
	}
}

func TestStopMessageAndHint(t *testing.T) {
	got := StopMessage("acme", 1048986, 1<<20, "acme.lab.ivan")
	want := "not applied: acme.lab.ivan: the account that holds acme is full\n  it needs 1,024.4 KiB of 1,024 KiB; nothing was changed"
	if got != want {
		t.Errorf("StopMessage = %q, want %q", got, want)
	}
	for _, subject := range []string{"acme.lab.ivan", "policies/production-2026.json"} {
		for _, l := range strings.Split(StopMessage("acme", 1048986, 1<<20, subject), "\n") {
			if n := len([]rune(l)); n > 80 {
				t.Errorf("subject %q: line of %d columns: %q", subject, n, l)
			}
		}
	}
	if h := StopHint("create"); h != "hint: delete one you no longer use: mashctl endpoint delete NAME" {
		t.Errorf("StopHint(create) = %q", h)
	}
	wantApply := "hint: remove exceptions, or delete endpoints you no longer use:\n  mashctl endpoint delete NAME"
	for _, v := range []string{"apply", "plan"} {
		if h := StopHint(v); h != wantApply {
			t.Errorf("StopHint(%s) = %q", v, h)
		}
	}
	if h := StopHint("other"); h != "" {
		t.Errorf("StopHint(other) = %q, want empty", h)
	}
	// The apply and plan hint is two lines (80 columns); the create hint is one.
	if s := StopHint("create"); strings.Contains(s, "\n") {
		t.Errorf("not one line: %q", s)
	}
}
