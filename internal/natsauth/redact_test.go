package natsauth

import (
	"strings"
	"testing"
)

func TestRedactedRefusalWithSlashInPassword(t *testing.T) {
	_, _, err := RequireTLS("nats://FAKE/PW@b.example:4222", false)
	if err == nil || strings.Contains(err.Error(), "FAKE") || strings.Contains(err.Error(), "b.example") {
		t.Fatalf("refusal: %v", err)
	}
}

// Without a scheme, a later "://" makes everything before it look like one: it holds the password, so it is not named.
func TestRefusalWithoutSchemeAndLaterSeparator(t *testing.T) {
	const u = "bob:FAKEPW@b.example/path://other"
	for _, skip := range []bool{false, true} {
		_, _, err := RequireTLS(u, skip)
		if err == nil {
			t.Fatalf("skip=%v: not refused", skip)
		}
		if msg := strings.ToLower(err.Error()); strings.Contains(msg, "fakepw") || strings.Contains(msg, "b.example") {
			t.Errorf("skip=%v: %v", skip, err)
		}
	}
	if got := RedactURL(u); got != "***@b.example/path://other" || !MalformedUserinfo(u) {
		t.Errorf("RedactURL: %s", got)
	}
}

func TestAnonymousUnsupportedSchemeKeepsTheCAGuidance(t *testing.T) {
	_, _, err := RequireTLS("foo://bob:FAKE/PW@b.example:4222", false)
	if err == nil || strings.Contains(err.Error(), "FAKE") || strings.Contains(err.Error(), "b.example") ||
		!strings.Contains(err.Error(), "unsupported scheme") || !strings.Contains(err.Error(), `MASH_CA or "ca"`) {
		t.Fatalf("refusal: %v", err)
	}
}
