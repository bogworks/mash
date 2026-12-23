package endpoint_test

import (
	"strings"
	"testing"

	"github.com/bogworks/mash/internal/endpoint"
	"github.com/bogworks/mash/internal/kind"
	"github.com/bogworks/mash/internal/natsauth"
)

// What a model or a person typed as a message number, a message kind or a server goes through the echo rule. All fake.
func TestTypedWordsNeverPrintAKey(t *testing.T) {
	for _, w := range []string{"eyJFAKEnotarealtoken", "SUAFAKESEEDAAAAAAAAAAAAAAAAAAAAAA"} {
		_, ref := endpoint.ParseMsgRef(w)
		_, k := kind.Parse(w)
		_, _, plain := natsauth.RequireTLS("nats://"+w+":4222", false)
		_, _, scheme := natsauth.RequireTLS(w+"://host", false)
		for _, err := range []error{ref, k, plain, scheme} {
			if err == nil || strings.Contains(strings.ToUpper(err.Error()), "FAKE") {
				t.Errorf("%q: %v", w, err)
			}
		}
	}
}
