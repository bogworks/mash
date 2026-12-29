// Package rig makes the machines of a scale test and the faults done to them: containers for the endpoint machines
// and one for a throwaway nats-server, on a network of the run's own on each host, with a certificate authority, a
// server configuration and an owner of the run's own. The server is on this host; machines may be on others, whose
// podman is asked through a socket on this one. It plans no mail, judges nothing and draws nothing.
//
// Everything it makes is recorded by name and id when it is made, and removed by that record.
package rig

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"
)

// Cmd is one command of the container runtime client.
type Cmd struct {
	Argv   []string
	Env    []string // the whole environment of the client; never nil when the rig runs one
	Stdin  io.Reader
	Stdout io.Writer // nil: discarded
	Stderr io.Writer // nil: discarded
}

// Runner runs a command to its end. code is -1 when the command did not start or was killed by a signal, and err then
// says why. A command that ran and failed gives its exit code and no error.
type Runner interface {
	Run(ctx context.Context, c Cmd) (code int, err error)
}

type execRunner struct{}

func (execRunner) Run(ctx context.Context, c Cmd) (int, error) {
	cmd := exec.CommandContext(ctx, c.Argv[0], c.Argv[1:]...)
	cmd.Env = append([]string{}, c.Env...)
	cmd.Dir = "/"
	cmd.Stdout, cmd.Stderr = c.Stdout, c.Stderr
	// A process group of its own: an interrupt typed at the terminal reaches the rig, which then decides what to end.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = 5 * time.Second
	// The input is copied here and not by cmd: Wait would not return while a read of c.Stdin is blocked, long after
	// the program ended.
	var in io.WriteCloser
	if c.Stdin != nil {
		var err error
		if in, err = cmd.StdinPipe(); err != nil {
			return -1, err
		}
	}
	if err := cmd.Start(); err != nil {
		return -1, err
	}
	if in != nil {
		go func() {
			_, _ = io.Copy(in, c.Stdin) // fails when the program has ended
			_ = in.Close()
		}()
	}
	err := cmd.Wait()
	if ctx.Err() != nil {
		return -1, ctx.Err()
	}
	var ee *exec.ExitError
	switch {
	case err == nil:
		return 0, nil
	case errors.Is(err, exec.ErrWaitDelay):
		// The program ended well and something it left behind kept its output open.
		return cmd.ProcessState.ExitCode(), nil
	case errors.As(err, &ee) && ee.ExitCode() >= 0:
		return ee.ExitCode(), nil
	}
	return -1, err
}

// runtimeEnv is the environment of the runtime client, taken from the caller by name. HOME and XDG_CONFIG_HOME are not
// among them: rootless podman finds its own storage from the passwd entry. Nothing here reaches a container.
func runtimeEnv(getenv func(string) string) []string {
	if getenv == nil {
		getenv = os.Getenv
	}
	env := []string{}
	for _, k := range []string{"PATH", "XDG_RUNTIME_DIR", "DBUS_SESSION_BUS_ADDRESS"} {
		if v := getenv(k); v != "" {
			env = append(env, k+"="+v)
		}
	}
	return env
}

// tail keeps the last bytes written to it, for an error message.
type tail struct{ b []byte }

func (t *tail) Write(p []byte) (int, error) {
	t.b = append(t.b, p...)
	if len(t.b) > 2000 {
		t.b = t.b[len(t.b)-2000:]
	}
	return len(p), nil
}

// text is what was kept, with anything shaped like a secret removed.
func (t *tail) text() string { return Redact(strings.TrimSpace(string(t.b))) }

// argv is the command line of `podman args...` on a host.
func argv(on RemoteHost, args []string) []string {
	a := []string{"podman"}
	if on.Name != "" {
		a = append(a, "--url", "unix://"+on.Socket)
	}
	return append(a, args...)
}

// command names a podman command in an error.
func command(on RemoteHost, verb string) string {
	if on.Name != "" {
		verb += " on " + on.Name
	}
	return "podman " + verb
}

// podman runs `podman args...` on this host and returns its stdout. A non-zero exit is an error that carries the last
// of its stderr.
func (r *Rig) podman(ctx context.Context, stdin io.Reader, args ...string) (string, error) {
	return r.podmanOn(ctx, RemoteHost{}, stdin, args...)
}

// podmanOn is podman on a given host.
func (r *Rig) podmanOn(ctx context.Context, on RemoteHost, stdin io.Reader, args ...string) (string, error) {
	var out strings.Builder
	err := r.streamOn(ctx, on, stdin, &out, args...)
	return out.String(), err
}

func (r *Rig) stream(ctx context.Context, stdin io.Reader, stdout io.Writer, args ...string) error {
	return r.streamOn(ctx, RemoteHost{}, stdin, stdout, args...)
}

func (r *Rig) streamOn(ctx context.Context, on RemoteHost, stdin io.Reader, stdout io.Writer, args ...string) error {
	var errOut tail
	code, err := r.rt.Run(ctx, Cmd{Argv: argv(on, args), Env: r.env, Stdin: stdin, Stdout: stdout, Stderr: &errOut})
	what := command(on, args[0])
	if err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}
	if code != 0 {
		return fmt.Errorf("%s: exit %d: %s", what, code, errOut.text())
	}
	return nil
}

// RuntimeEnv is the environment the rig gives the runtime client, for a check
// that must ask the same runtime the rig did.
func RuntimeEnv() []string { return runtimeEnv(nil) }
