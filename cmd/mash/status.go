package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"time"

	"github.com/bogworks/mash/internal/cmdcore"
	"github.com/bogworks/mash/internal/cmdcore/cmds"
	"github.com/bogworks/mash/internal/config"
	"github.com/bogworks/mash/internal/delivery"
	"github.com/bogworks/mash/internal/endpoint"
	"github.com/bogworks/mash/internal/features"
	"github.com/bogworks/mash/internal/mcp"
	"github.com/bogworks/mash/internal/storedmsg"
)

// statusSource is what a serve's tools read, live, in every serve mode. state is nil when no endpoint start was
// attempted (no name, or a config error).
type statusSource struct {
	cfg        config.Config
	cfgErr     error
	pluginRoot string
	state      *atomic.Pointer[sessionState]
	// woken is how many mail wakes this serve's MCP server has written, and when the last was (nil before there is one).
	woken func() (int64, time.Time)
}

// mailHeld is whether the session holds mail because its mail folder cannot be written now: the spool it requires
// (MASH_SPOOL_REQUIRED) is failing, or a try at writing to the folder fails.
func (s *statusSource) mailHeld() bool {
	if s.state == nil {
		return false
	}
	st := s.state.Load()
	if st == nil || st.ep == nil {
		return false
	}
	return st.ep.Delivery().StorageState() == delivery.StorageFailing
}

// scanning is whether the session is checking the stored mail before it delivers any (the first start of the
// switched-on build, once).
func (s *statusSource) scanning() bool {
	if s.state == nil {
		return false
	}
	st := s.state.Load()
	return st != nil && st.ep != nil && st.ep.StoredScanRunning()
}

// scanSkipped is the state directory that made the session skip the stored-mail scan, "" when it did not.
func (s *statusSource) scanSkipped() string {
	if s.state == nil {
		return ""
	}
	if st := s.state.Load(); st != nil && st.ep != nil {
		return st.ep.StoredScanSkipped()
	}
	return ""
}

// restart is why the session must be restarted (cmds.ReasonConnectionClosed or ReasonNewCredentials), "" when it need
// not be.
func (s *statusSource) restart() string {
	if s.state == nil {
		return ""
	}
	st := s.state.Load()
	switch {
	case st == nil || st.ep == nil:
		return ""
	case st.ep.Closed():
		return cmds.ReasonConnectionClosed
	case st.ep.KeyReplaced():
		return cmds.ReasonNewCredentials
	}
	return ""
}

// hookState is the session's hook state (delivery.HookRan and the others): not_run until a spool is bound.
func (s *statusSource) hookState() string {
	if s.state != nil {
		if st := s.state.Load(); st != nil && st.ep != nil {
			return st.ep.Delivery().HookState()
		}
	}
	return delivery.HookNotRun
}

// restartAfterSigning ends the cause of a session that stopped for records that were not signed.
const restartAfterSigning = "; if that is done, restart this session"

// lease is the session's own lease state for status and doctor: "" when it holds its endpoint (or has not tried
// yet, or hands over from an earlier serve of its own session, which is not a loss), cmds.LeaseOther while another
// session holds the endpoint, cmds.LeaseLost once a newer session took it, and cmds.LeaseFailed, with the cause, when
// serve could not take it (the server did not answer, or refused its credentials).
func (s *statusSource) lease() (state, cause string) {
	if s.state == nil {
		return "", ""
	}
	st := s.state.Load()
	switch {
	case st == nil:
	case st.lost != nil || st.superseded != nil:
		return cmds.LeaseLost, ""
	case st.waiting != nil && !st.waiting.SameSession:
		return cmds.LeaseOther, ""
	case st.retrying != nil:
		return cmds.LeaseFailed, leaseCause(s.cfg, st.retrying)
	case st.failed != nil:
		cause = leaseCause(s.cfg, st.failed)
		// The wait is over, so signing the records does not bring this session back. A caller says this cause only when
		// sign-in passes now, which is when they are signed: without these words a person would sign again.
		if errors.Is(st.failed, storedmsg.ErrUnsigned) {
			cause += restartAfterSigning
		}
		return cmds.LeaseFailed, cause
	}
	return "", ""
}

// leaseUnsigned is whether what stopped serve taking its endpoint is records that are not signed.
func (s *statusSource) leaseUnsigned() bool {
	if s.state == nil {
		return false
	}
	st := s.state.Load()
	return st != nil && (errors.Is(st.retrying, storedmsg.ErrUnsigned) || errors.Is(st.failed, storedmsg.ErrUnsigned))
}

// leaseCause words why a serve could not take its endpoint, as the sign-in row words a failed sign-in.
func leaseCause(cfg config.Config, err error) string {
	switch msg := err.Error(); {
	case isEndpointDeleted(err):
		return cmdcore.ReasonEndpointDeleted
	case endpoint.IsAuthFailure(err):
		return cmds.CauseCredsRefused
	case transient(err) || strings.Contains(msg, "no servers available"):
		return cmds.CauseServerSilent + ": " + config.ShownURL(cfg.URL)
	default:
		return redactText(strings.TrimPrefix(msg, "mash: "))
	}
}

// sessionSvc is the service the tools every serve mode has run against: the build (version) and the endpoint's checks
// (status and doctor), neither of which needs an endpoint start to have worked. The configuration is read from the
// source at each call, so a failure serve found after it began (a policy file it cannot read) is in the answer.
type sessionSvc struct {
	buildVersion
	src *statusSource
}

func (s sessionSvc) Health(ctx context.Context) (cmds.HealthReport, error) {
	rep, err := (&healthSvc{cfg: s.src.cfg, cfgErr: s.src.cfgErr, session: true, mailHeld: s.src.mailHeld, scanning: s.src.scanning, scanSkipped: s.src.scanSkipped, restart: s.src.restart, lease: s.src.lease, leaseUnsigned: s.src.leaseUnsigned, hooks: s.src.hookState}).Health(ctx)
	if err == nil {
		rep.Session = s.src.sessionNow(rep.Lease == "")
	}
	return rep, err
}

// ClaudeCheck is doctor's claude row; status does not ask for it.
func (s sessionSvc) ClaudeCheck(ctx context.Context) cmds.HealthCheck { return claudeCheck(ctx) }

// LauncherCheck is doctor's launcher row, shown only when the plugin's launcher started this mash.
func (s sessionSvc) LauncherCheck() (cmds.HealthCheck, bool) { return launcherCheck() }

// sessionNow is what status --detail says about this session: whether it holds its endpoint, whether the agent host's hooks have delivered mail in it, and whether its mail folder works.
func (s *statusSource) sessionNow(noLease bool) *cmds.SessionState {
	st := &cmds.SessionState{HoldsEndpoint: false, Hooks: cmds.HooksNotRun, Storage: cmds.StorageOK}
	var wakes int64 // read once: the count, the time and the note must be of the same wake
	var lastWake time.Time
	if s.woken != nil {
		wakes, lastWake = s.woken()
		st.ChannelWrites, st.LastChannelWrite = channelWrites(wakes, lastWake)
	}
	if s.state == nil {
		return st
	}
	cur := s.state.Load()
	if cur == nil || cur.ep == nil {
		return st
	}
	st.HoldsEndpoint = noLease
	st.Hooks = cur.ep.Delivery().HookState()
	st.MainHook = cur.ep.Delivery().MainHookRan()
	// only the holder: a shell has no record of a session that lost the endpoint, and the two must agree
	if noLease {
		st.ChannelNote = channelNote(cur.ep.Delivery().NoHookSinceWake(wakes, lastWake))
	}
	if tr, ok := cur.ep.Traffic(); ok {
		st.Traffic = trafficState(tr)
	}
	if s.mailHeld() {
		st.Storage = cmds.StorageFailing
	}
	return st
}

// channelWrites is a count of mail wakes and the time of the last as status says them: the time is RFC 3339
// in UTC, and absent when none was written (the count is then 0, not absent: absent means not known).
func channelWrites(n int64, at time.Time) (*int, *string) {
	if n <= 0 || at.IsZero() {
		zero := 0
		return &zero, nil
	}
	s := at.UTC().Format(time.RFC3339)
	c := int(n)
	return &c, &s
}

// channelNote is status's channel_note: the note when no hook has run since the last channel wake, else nil.
func channelNote(noHook bool) *string {
	if !noHook {
		return nil
	}
	s := cmds.ChannelNoteNoHook
	return &s
}

// trafficState is the endpoint's last-hour figures as status says them.
func trafficState(t delivery.Traffic) *cmds.TrafficState {
	return &cmds.TrafficState{
		LastHour:             cmds.TrafficCount{InMsgs: t.InMsgs, OutMsgs: t.OutMsgs, InBytes: t.InBytes, OutBytes: t.OutBytes},
		WindowS:              t.WindowS,
		BytesAreMessagesOnly: true,
	}
}

// infoTools are the tools every serve mode has, because they need no endpoint: version, status and doctor. They are
// the commands of the table, as MCP tools.
func infoTools(src *statusSource) []mcp.Tool {
	table := newCommands(func(context.Context) (*cmdcore.Env, error) {
		return &cmdcore.Env{Svc: sessionSvc{buildVersion: buildVersion{pluginRoot: src.pluginRoot, features: src.cfg.Features.On}, src: src}}, nil
	})
	var out []mcp.Tool
	for _, n := range []string{"version", "status", "doctor"} {
		e, _ := table.Lookup(n)
		out = append(out, e.Tool(table.Env).MCP())
	}
	return out
}

var (
	// schemeUserinfo matches the userinfo of any scheme://user:pass@ or scheme://token@, up to the last @ of the
	// authority, so a password containing @ is covered too.
	schemeUserinfo = regexp.MustCompile(`([A-Za-z][A-Za-z0-9+.-]*://)[^/\s,]*@`)
	// bareUserinfo matches user:pass@host with no scheme, as in a NATS server list.
	bareUserinfo = regexp.MustCompile(`(^|[\s,'"(])[^\s/,@:'"]+:[^\s/,'"]*@`)
	// jwtText matches a JWT (three base64url parts, the first starting with the encoded {"): a credential must never be
	// carried into an error, a recorded failure or a report.
	jwtText = regexp.MustCompile(`eyJ[A-Za-z0-9_-]{6,}\.[A-Za-z0-9_-]{6,}\.[A-Za-z0-9_-]*`)
	// seedText matches an nkey seed: S, a type letter (operator, account, user, server, cluster, private, curve), and base32.
	seedText = regexp.MustCompile(`S[OANCUPX][A-Z2-7]{50,}`)
)

// redactText replaces the credentials in every URL in s, however s parses: a url, a comma-separated server list, a
// malformed url, or an error message that embeds one; and any JWT or nkey seed in it.
func redactText(s string) string {
	s = schemeUserinfo.ReplaceAllString(s, "${1}REDACTED@")
	s = bareUserinfo.ReplaceAllString(s, "${1}REDACTED@")
	s = jwtText.ReplaceAllString(s, "REDACTED")
	return seedText.ReplaceAllString(s, "REDACTED")
}

// reportSettings prints once, at serve start, what the log of a session should say about its settings: the warning for a
// server address that carries a password or token. (The encryption-off line is printed by every command at start.)
func reportSettings(src *statusSource, stderr io.Writer) {
	if w := urlSecretWarning(src.cfg); w != "" {
		fmt.Fprintln(stderr, "mash: "+w)
	}
	warnUnknownFeatures(src.cfg, stderr)
}

// warnUnknownFeatures prints, once, a warning for each unknown feature name that was given, and carries on.
func warnUnknownFeatures(cfg config.Config, stderr io.Writer) {
	for _, n := range cfg.Features.Unknown {
		fmt.Fprintln(stderr, features.Warning(n))
	}
}

// pluginVersion is "version" from <root>/.claude-plugin/plugin.json, or "" when it cannot be read.
func pluginVersion(root string) string {
	if root == "" || strings.Contains(root, "${") {
		return ""
	}
	b, err := os.ReadFile(filepath.Join(root, ".claude-plugin", "plugin.json"))
	if err != nil {
		return ""
	}
	var m struct {
		Version string `json:"version"`
	}
	if json.Unmarshal(b, &m) != nil {
		return ""
	}
	return strings.TrimSpace(m.Version)
}
