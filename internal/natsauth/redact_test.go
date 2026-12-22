package natsauth

import (
	"strings"
	"testing"
)

func TestRedactedRefusalWithSlashInPassword(t *testing.T) {
	_, _, err := RequireTLS("nats://FAKE/PW@b.example:4222", false)
	if err == nil || strings.Contains(err.Error(), "FAKE") || !strings.Contains(err.Error(), `"b.example"`) {
		t.Fatalf("refusal: %v", err)
	}
}
