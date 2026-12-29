package safety

import (
	"context"
	"testing"
	"time"

	"github.com/bogworks/mash"
)

// A run that found no connection proves nothing unless the trap is live: a
// program that does read the poisoned settings must be counted.
func TestThePoisonedSettingsAreCounted(t *testing.T) {
	for _, only := range [][]string{nil, {"HOME"}, {"XDG_CONFIG_HOME"}} {
		l, err := Listen()
		if err != nil {
			t.Fatal(err)
		}
		defer l.Close()
		env, err := Poison(t.TempDir(), l.Addr())
		if err != nil {
			t.Fatal(err)
		}
		if only != nil { // the settings file alone, found by that one variable
			env = map[string]string{only[0]: env[only[0]],
				"MASH_DANGEROUSLY_SKIP_NATS_ENCRYPTION": "1"}
		}
		t.Run("", func(t *testing.T) {
			for _, k := range []string{"HOME", "XDG_CONFIG_HOME", "MASH_CONFIG_DIR", "MASH_SERVER",
				"MASH_ENDPOINT", "MASH_CREDS", "MASH_ADMIN_CREDS"} {
				t.Setenv(k, env[k])
			}
			t.Setenv("MASH_DANGEROUSLY_SKIP_NATS_ENCRYPTION", "1")
			o, err := mash.OptionsFromEnv()
			if err != nil {
				t.Fatal(err)
			}
			ctx, stop := context.WithTimeout(context.Background(), 5*time.Second)
			defer stop()
			if e, err := mash.Open(ctx, o); err == nil {
				e.Close()
				t.Fatal("opened against a listener that says nothing")
			}
			if l.Count() == 0 {
				t.Fatalf("%v: no connection counted", only)
			}
		})
	}
}
