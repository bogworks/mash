package main

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/bogworks/mash/internal/config"
	"github.com/bogworks/mash/internal/endpoint"
	"github.com/bogworks/mash/internal/sap"
)

// The SAP service mash serve registers for a session names the agent claude-code: what a peer's discovery reads.
func TestServeRegistersAsClaudeCode(t *testing.T) {
	w := newWorld(t, "alice", "bob")
	s := startServe(t, w.env["alice"])
	s.initialize(t)
	s.tools(t)
	// bob asks over his own connection: an answer may go only to an inbox of the owner.
	env := envFrom(w.env["bob"])
	cfg, err := config.Load(config.LookupFromFunc(env), env("HOME"))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), testWait)
	defer cancel()
	bob, err := endpoint.OpenClient(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer bob.Close()
	var agent string
	eventually(t, testWait, "alice is registered", func() bool {
		m, err := bob.Conn().Request("$SRV.INFO."+sap.ServiceName, nil, time.Second)
		if err != nil {
			return false
		}
		var info struct {
			Metadata map[string]string `json:"metadata"`
		}
		if json.Unmarshal(m.Data, &info) != nil || info.Metadata["instance"] != "alice" {
			return false
		}
		agent = info.Metadata["agent"]
		return true
	})
	if agent != "claude-code" {
		t.Fatalf("serve registered the agent name %q, want claude-code", agent)
	}
}
