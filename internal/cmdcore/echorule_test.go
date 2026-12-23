package cmdcore_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/bogworks/mash/internal/cmdcore"
)

// A tool argument's name an agent sends goes through the echo rule. All fake.
func TestToolArgumentNameNeverPrintsASecret(t *testing.T) {
	c := cmdcore.Command[demoParams, demoResult]{Name: "demo", Run: func(context.Context, *cmdcore.Env, demoParams) (demoResult, error) {
		return demoResult{}, nil
	}}
	for _, k := range []string{"eyJFAKEnotarealtoken", "user:FAKE@host", "SUAFAKESEEDAAAAAAAAAAAAAAAAAAAAAA", "FAKE" + strings.Repeat("a", 50)} {
		b, err := json.Marshal(map[string]string{"name": "x", k: "y"})
		if err != nil {
			t.Fatal(err)
		}
		_, _, err = cmdcore.MCPTool(c, env).CallStructured(context.Background(), b)
		if err == nil || strings.Contains(strings.ToUpper(err.Error()), "FAKE") || !strings.Contains(err.Error(), "unknown argument") {
			t.Errorf("%q: %v", k, err)
		}
	}
}
