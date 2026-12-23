package main

import (
	"strings"
	"testing"
)

// revoke and audit (the keys row of doctor) connect through connectSys; a bad or plain server address comes out of it
// typed, so every caller says it in the words of serverAddrErr, with the password masked.
func TestConnectSysKeepsTheServerAddressError(t *testing.T) {
	for _, tc := range addrCases {
		t.Run(tc.name, func(t *testing.T) {
			e := addrEnv(t, tc.server)
			get := func(k string) string { return e.env[k] }
			cfg, err := loadConfig(get, lk(get))
			if err != nil {
				t.Fatal(err)
			}
			cfg.SysCreds = e.sysCreds
			nc, err := connectSys(cfg, "", func(k string) string { return e.env[k] })
			if err == nil {
				nc.Close()
				t.Fatal("connected")
			}
			f := serverAddrErr(err)
			if f == nil {
				t.Fatalf("not the typed address error: %v", err)
			}
			if f.Msg != strings.TrimPrefix(tc.errLine, "error: ") || "hint: "+f.Hint != tc.hint {
				t.Errorf("got %q / %q, want %q / %q", f.Msg, f.Hint, tc.errLine, tc.hint)
			}
			why, hint := serverAddrWords(err)
			if why != strings.TrimPrefix(tc.errLine, "error: ") || "hint: "+hint != tc.hint {
				t.Errorf("words %q / %q", why, hint)
			}
			noOverrideWords(t, "connectSys", f.Msg+f.Hint)
		})
	}
}
