package rig

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
)

// Command is a program to run on a machine.
type Command struct {
	Args []string // the program, found on PATH or a path on the machine, and its arguments
	Env  []string // NAME=value, added to PATH and HOME, which it may replace. Seen on command lines: no secrets.
	Dir  string   // the working directory; "": HomeDir
	// Stdin, when set, is passed to the program, which sees its end when the reader ends.
	// A reader that neither ends nor is closed stays being read after the program has ended: close it.
	Stdin          io.Reader
	Stdout, Stderr io.Writer // written as the program writes; nil: discarded
}

// EndpointEnv is what makes a mash command on a machine act as the endpoint. CLAUDE_CODE_SESSION_ID pairs the hook
// and the serve of one endpoint and keeps them from those of the others on the machine.
func (r *Rig) EndpointEnv(address string) []string {
	return []string{"HOME=" + HomeDir, "MASH_ENDPOINT=" + address, "CLAUDE_CODE_SESSION_ID=scale-" + r.state.RunID + "-" + address}
}

func (r *Rig) machine(m int) (container, error) {
	if m < 1 || m > len(r.machines) {
		return container{}, fmt.Errorf("rig: no machine %d", m)
	}
	return r.machines[m-1], nil
}

func execArgs(id string, c Command) ([]string, error) {
	if len(c.Args) == 0 || c.Args[0] == "" || strings.HasPrefix(c.Args[0], "-") || strings.Contains(c.Args[0], "=") {
		return nil, errors.New("rig: no program to run, or one that env would take for an option or a variable")
	}
	for _, kv := range c.Env {
		if i := strings.IndexByte(kv, '='); i < 1 || strings.HasPrefix(kv, "-") {
			return nil, errors.New("rig: an environment entry is not NAME=value")
		}
	}
	dir := c.Dir
	if dir == "" {
		dir = HomeDir
	}
	a := []string{"exec"}
	if c.Stdin != nil {
		a = append(a, "--interactive")
	}
	a = append(a, "--workdir", dir, id, "env", "-i", "PATH="+containerPath, "HOME="+HomeDir)
	a = append(a, c.Env...)
	return append(a, c.Args...), nil
}

// Exec runs a program on machine m and returns when it ends, with its exit code; code is -1 when it could not be run
// or ctx ended. Calls may run at the same time. Ending ctx ends the runtime client, NOT the program in the container:
// a long-running program should end when its standard input does, and in any case ends when the rig is closed. A
// network cut does not disturb Exec.
func (r *Rig) Exec(ctx context.Context, m int, c Command) (int, error) {
	on, err := r.machine(m)
	if err != nil {
		return -1, err
	}
	args, err := execArgs(on.id, c)
	if err != nil {
		return -1, err
	}
	return r.rt.Run(ctx, Cmd{Argv: argv(on.host, args), Env: r.env, Stdin: c.Stdin, Stdout: c.Stdout, Stderr: c.Stderr})
}

// CopyIn copies a file or directory of this host to an absolute path on machine m. Not for secrets.
func (r *Rig) CopyIn(ctx context.Context, m int, from, to string) error {
	c, err := r.machine(m)
	if err != nil {
		return err
	}
	if !path.IsAbs(to) {
		return fmt.Errorf("rig: %q is not an absolute path", to)
	}
	if from, err = filepath.Abs(from); err != nil {
		return err
	}
	_, err = r.podmanOn(ctx, c.host, nil, "cp", from, c.id+":"+to)
	return err
}

// Collect copies what is in the directory from on machine m into the directory to of this host, which is made if
// needed. It works while the machine's network is cut.
func (r *Rig) Collect(ctx context.Context, m int, from, to string) error {
	c, err := r.machine(m)
	if err != nil {
		return err
	}
	if !path.IsAbs(from) {
		return fmt.Errorf("rig: %q is not an absolute path", from)
	}
	if to, err = filepath.Abs(to); err != nil {
		return err
	}
	if err := os.MkdirAll(to, 0o755); err != nil {
		return err
	}
	_, err = r.podmanOn(ctx, c.host, nil, "cp", c.id+":"+path.Clean(from)+"/.", to)
	return err
}
