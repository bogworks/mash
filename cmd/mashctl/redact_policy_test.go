//go:build policy

package main

import (
	"strings"
	"testing"

	"github.com/bogworks/mash/internal/config"
)

// The password is fake.
func TestTriedServersWithCommaInPassword(t *testing.T) {
	if got := triedServers(config.Config{URL: "tls://bob:FAKE,PW@b.invalid:4222"}); strings.Contains(got, "FAKE") {
		t.Errorf("triedServers: %s", got)
	}
}
