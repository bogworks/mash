package rig

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// CutNetwork takes machine m off the run's network. Its processes keep running, and Exec, CopyIn and Collect still
// reach it. The machine loses its network interface, so it notices at once that it has none; the server only hears
// nothing more.
func (r *Rig) CutNetwork(ctx context.Context, m int) error {
	c, err := r.machine(m)
	if err != nil {
		return err
	}
	r.logf("cutting machine %d off", m)
	if _, err := r.podmanOn(ctx, c.host, nil, "network", "disconnect", r.network, c.id); err != nil {
		return fmt.Errorf("machine %d was not cut off: %w", m, err)
	}
	return nil
}

// hostLink is the host's end of a machine's network link, and the bridge that joins it to the run's network.
type hostLink struct {
	Index  int    `json:"ifindex"`
	Name   string `json:"ifname"`
	Bridge string `json:"master"`
}

// SilenceNetwork makes machine m hear nothing more, and be heard by nobody, as when the network fails further on. It
// keeps its interface, its address and its open connections and gets no error: only answers stop coming. Its processes
// keep running, and Exec, CopyIn and Collect still reach it. RestoreNetwork ends it.
//
// The host's end of the machine's link is taken off the bridge, inside the network namespace that rootless podman
// keeps for its containers: the host's own network is not touched. It needs rootless podman and the host's ip command.
// That namespace can be entered from its own host only, so only a machine on this host can be silenced.
func (r *Rig) SilenceNetwork(ctx context.Context, m int) error {
	c, err := r.machine(m)
	if err != nil {
		return err
	}
	if c.host.Name != "" {
		return fmt.Errorf("rig: machine %d is on %s: only a machine on this host can be silenced", m, c.host.Name)
	}
	r.logf("silencing machine %d", m)
	l, err := r.findLink(ctx, c)
	if err == nil {
		_, err = r.linkCommand(ctx, "link", "set", "dev", l.Name, "nomaster")
	}
	if err != nil {
		return fmt.Errorf("machine %d was not silenced: %w", m, err)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.silenced == nil {
		r.silenced = map[int]hostLink{}
	}
	r.silenced[m] = l
	return nil
}

func (r *Rig) linkCommand(ctx context.Context, args ...string) (string, error) {
	return r.podman(ctx, nil, append([]string{"unshare", "--rootless-netns", "ip"}, args...)...)
}

// findLink finds the host's end of a container's link by the number that the container's own end gives for it.
func (r *Rig) findLink(ctx context.Context, c container) (hostLink, error) {
	index, err := r.execIn(ctx, c, nil, "sh", "-c", "cat /sys/class/net/eth*/iflink")
	if err != nil {
		return hostLink{}, err
	}
	out, err := r.linkCommand(ctx, "-json", "link", "show")
	if err != nil {
		return hostLink{}, err
	}
	var links []hostLink
	if err := json.Unmarshal([]byte(out), &links); err != nil {
		return hostLink{}, fmt.Errorf("the list of links: %w", err)
	}
	for _, l := range links {
		if fmt.Sprint(l.Index) == strings.TrimSpace(index) && l.Name != "" && l.Bridge != "" {
			return l, nil
		}
	}
	return hostLink{}, errors.New("its link was not found on a bridge")
}

// RestoreNetwork puts a cut or silenced machine back. After a cut its address may be another one; nothing connects to
// a machine.
func (r *Rig) RestoreNetwork(ctx context.Context, m int) error {
	c, err := r.machine(m)
	if err != nil {
		return err
	}
	r.logf("restoring machine %d", m)
	r.mu.Lock()
	l, silenced := r.silenced[m]
	r.mu.Unlock()
	if silenced {
		if _, err := r.linkCommand(ctx, "link", "set", "dev", l.Name, "master", l.Bridge); err != nil {
			return fmt.Errorf("machine %d was not restored: %w", m, err)
		}
		r.mu.Lock()
		delete(r.silenced, m)
		r.mu.Unlock()
		return nil
	}
	if _, err := r.podmanOn(ctx, c.host, nil, "network", "connect", r.network, c.id); err != nil {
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
	if _, err := r.podman(ctx, nil, "exec", "--detach", r.server.id, "env", "-i", "PATH="+containerPath, "HOME="+serverDir,
		BinDir+"/nats-server", "-c", serverDir+"/server.conf"); err != nil {
		return fmt.Errorf("the server was not started: %w", err)
	}
	if _, err := r.execIn(ctx, r.server, nil, "bash", "-c", listenScript); err != nil {
		return fmt.Errorf("the server does not listen (see its log): %w", err)
	}
	return nil
}
