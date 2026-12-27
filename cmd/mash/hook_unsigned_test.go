package main

import (
	"os/exec"
	"testing"
	"time"

	"github.com/bogworks/mash/internal/spool"
	"github.com/bogworks/mash/internal/storedmsg"
)

// Tests for the line `mash hook` prints when its session's serve gave up because the records are not signed (#3076).

const unsignedNoticeText = "mash: mail is off in this session: the endpoint records were not signed when mash checked. " +
	"The administrator runs this once: `" + storedmsg.SignCommand + "`; then restart this session"

// From serve to the hook, for a first attempt that fails and for one that fails after waiting for the lease.
func TestHookSaysOnceThatTheRecordsAreNotSigned(t *testing.T) {
	for _, waited := range []bool{false, true} {
		t.Run(map[bool]string{false: "at start", true: "after a wait"}[waited], func(t *testing.T) {
			setTiming(t, 50*time.Millisecond, 20*time.Second)
			w := newWorld(t, "a", "b")
			env := w.env["a"]
			if waited {
				holder := startServe(t, env)
				holder.initialize(t)
				holder.call(t, 50, "status", `{}`)
			} else {
				w.unsign(t, "a", "b")
			}
			s := startServe(t, env)
			s.initialize(t)
			s.call(t, 51, "status", `{}`) // serve's first open has been made
			if waited {
				w.unsign(t, "a", "b")
			}
			sp := spoolOf(env)
			eventually(t, testWait, "serve records why it stopped", func() bool {
				ws, ok := sp.LiveWaitState()
				return ok && ws.Unsigned
			})
			if got := runHookAs(t, env, "UserPromptSubmit", "sess-1"); got != unsignedNoticeText {
				t.Fatalf("notice %q, want %q", got, unsignedNoticeText)
			}
			if got := runHookAs(t, env, "UserPromptSubmit", "sess-1"); got != "" {
				t.Fatalf("said again: %q", got)
			}
		})
	}
}

// Once per session even when the state is written anew, and nothing from a serve that is gone.
func TestHookUnsignedNoticeOncePerSessionAndNotFromADeadServe(t *testing.T) {
	env, sp := waitHookEnv(t)
	noteWait(t, sp, spool.WaitState{Unsigned: true, Instance: "one"})
	if got := runHookAs(t, env, "UserPromptSubmit", "sess-1"); got != unsignedNoticeText {
		t.Fatalf("notice %q", got)
	}
	underLock(t, sp, func() { _ = sp.ClearStaleWaitState() }) // the state of a live serve stays
	noteWait(t, sp, spool.WaitState{Unsigned: true, Instance: "two"})
	if got := runHookAs(t, env, "UserPromptSubmit", "sess-1"); got != "" {
		t.Fatalf("said again after a new state: %q", got)
	}

	env, sp = waitHookEnv(t)
	cmd := exec.Command("true")
	if err := cmd.Run(); err != nil {
		t.Skip(err)
	}
	noteWait(t, sp, spool.WaitState{Unsigned: true, ServePID: cmd.Process.Pid})
	if got := runHookAs(t, env, "UserPromptSubmit", "sess-1"); got != "" {
		t.Fatalf("a notice from a dead serve's state: %q", got)
	}
}
