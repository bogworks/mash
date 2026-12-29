package rig

import (
	"context"
	"fmt"
	"time"
)

// CutNetwork takes machine m off the run's network. Its processes keep running, and Exec, CopyIn and Collect still
// reach it. The machine loses its network interface, so it notices at once that it has none; the server only hears
// nothing more.
func (r *Rig) CutNetwork(ctx context.Context, m int) error {
	id, err := r.machine(m)
	if err != nil {
		return err
	}
	r.logf("cutting machine %d off", m)
	if _, err := r.podman(ctx, nil, "network", "disconnect", r.network, id); err != nil {
		return fmt.Errorf("machine %d was not cut off: %w", m, err)
	}
	return nil
}

// RestoreNetwork puts a cut machine back. Its address may be another one; nothing connects to a machine.
func (r *Rig) RestoreNetwork(ctx context.Context, m int) error {
	id, err := r.machine(m)
	if err != nil {
		return err
	}
	r.logf("restoring machine %d", m)
	if _, err := r.podman(ctx, nil, "network", "connect", r.network, id); err != nil {
		return fmt.Errorf("machine %d was not restored: %w", m, err)
	}
	return nil
}

const stopWait = 60 * time.Second

// stopScript ends the server by the process id the server itself wrote, and returns when it is gone.
const stopScript = `read -r pid < ` + serverDir + `/nats.pid || [ -n "$pid" ] || exit 1
kill -TERM "$pid" || exit 1
while kill -0 "$pid" 2>/dev/null; do sleep 0.1; done`

// listenScript returns when the server takes connections.
var listenScript = fmt.Sprintf(`until (exec 3<>/dev/tcp/127.0.0.1/%d) 2>/dev/null; do sleep 0.1; done`, serverPort)

// StopServer stops nats-server and returns when the process is gone. Its container and its store stay.
func (r *Rig) StopServer(ctx context.Context) error {
	r.logf("stopping the server")
	ctx, cancel := context.WithTimeout(ctx, stopWait)
	defer cancel()
	if _, err := r.execIn(ctx, r.server, nil, "sh", "-c", stopScript); err != nil {
		return fmt.Errorf("the server was not stopped: %w", err)
	}
	return nil
}

// StartServer starts nats-server on the store it had and returns when it takes connections. Server must be stopped.
func (r *Rig) StartServer(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, stopWait)
	defer cancel()
	if _, err := r.podman(ctx, nil, "exec", "--detach", r.server, "env", "-i", "PATH="+containerPath, "HOME="+serverDir,
		BinDir+"/nats-server", "-c", serverDir+"/server.conf"); err != nil {
		return fmt.Errorf("the server was not started: %w", err)
	}
	if _, err := r.execIn(ctx, r.server, nil, "bash", "-c", listenScript); err != nil {
		return fmt.Errorf("the server does not listen (see its log): %w", err)
	}
	return nil
}
