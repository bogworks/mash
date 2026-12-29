package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"
)

// plugin is what the plugin's own files tell Claude Code to run, read from them.
type plugin struct {
	root    string
	command string
	args    []string
	env     map[string]string
	hooks   map[string]hookCommand // by event
}

type hookCommand struct {
	Command string `json:"command"`
	Timeout int    `json:"timeout"` // seconds
}

func loadPlugin(root string) (plugin, error) {
	p := plugin{root: root, env: map[string]string{}, hooks: map[string]hookCommand{}}
	expand := func(s string) string { return strings.ReplaceAll(s, "${CLAUDE_PLUGIN_ROOT}", root) }
	var mcp struct {
		Servers map[string]struct {
			Command string            `json:"command"`
			Args    []string          `json:"args"`
			Env     map[string]string `json:"env"`
		} `json:"mcpServers"`
	}
	if err := readJSON(filepath.Join(root, ".mcp.json"), &mcp); err != nil {
		return p, err
	}
	srv, ok := mcp.Servers["mash"]
	if !ok {
		return p, fmt.Errorf("the plugin's .mcp.json declares no mash server")
	}
	p.command, p.args = expand(srv.Command), srv.Args
	for k, v := range srv.Env {
		p.env[k] = expand(v)
	}
	var hooks struct {
		Hooks map[string][]struct {
			Hooks []hookCommand `json:"hooks"`
		} `json:"hooks"`
	}
	if err := readJSON(filepath.Join(root, "hooks", "hooks.json"), &hooks); err != nil {
		return p, err
	}
	for _, ev := range []string{"SessionStart", "UserPromptSubmit", "PostToolUse"} {
		g := hooks.Hooks[ev]
		if len(g) == 0 || len(g[0].Hooks) == 0 {
			return p, fmt.Errorf("the plugin's hooks.json has no %s command", ev)
		}
		p.hooks[ev] = g[0].Hooks[0]
	}
	return p, nil
}

func readJSON(path string, v any) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(b, v); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	return nil
}

// childEnv is the whole environment of every child: nothing is taken from this process's own (no operator's HOME or
// configuration can reach mash), and every directory is under the endpoint's own home.
func childEnv(c config, p plugin, session string) []string {
	env := map[string]string{
		"PATH":            "/usr/bin:/bin",
		"HOME":            c.Home,
		"XDG_CONFIG_HOME": filepath.Join(c.Home, "config"),
		"XDG_STATE_HOME":  filepath.Join(c.Home, "state"),
		"XDG_CACHE_HOME":  filepath.Join(c.Home, "cache"),
		"XDG_DATA_HOME":   filepath.Join(c.Home, "data"),
	}
	for k, v := range p.env {
		env[k] = v
	}
	for k, v := range map[string]string{
		"CLAUDE_PLUGIN_ROOT":     p.root,
		"CLAUDE_PLUGIN_DATA":     filepath.Join(c.Home, "plugin-data"),
		"CLAUDE_CODE_SESSION_ID": session,
		"MASH_BIN":               c.Mash,                                          // the build under test: the launcher runs it and downloads nothing
		"MASH_RELEASE_BASE":      "file://" + filepath.Join(c.Home, "no-release"), // and could not download if it tried
		"MASH_ENDPOINT":          c.Endpoint,
		"MASH_CREDS":             c.Creds,
		"MASH_SERVER":            c.Server,
		"MASH_CA":                c.CA,
	} {
		env[k] = v
	}
	out := make([]string, 0, len(env))
	for k, v := range env {
		out = append(out, k+"="+v)
	}
	sort.Strings(out)
	return out
}

// runHook runs the plugin's command for one event as Claude Code does, with the hook JSON on standard input, and
// returns its standard output. Past its timeout the process group it started is killed.
func runHook(ctx context.Context, h hookCommand, dir string, env []string, input map[string]any, log io.Writer) ([]byte, error) {
	in, err := json.Marshal(input)
	if err != nil {
		return nil, err
	}
	if h.Timeout <= 0 {
		h.Timeout = 60
	}
	ctx, cancel := context.WithTimeout(ctx, time.Duration(h.Timeout)*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/bin/sh", "-c", h.Command)
	cmd.Env, cmd.Dir, cmd.Stdin, cmd.Stderr = env, dir, bytes.NewReader(in), log
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 2 * time.Second
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("%v hook: %w", input["hook_event_name"], err)
	}
	return out.Bytes(), nil
}
