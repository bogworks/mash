package rig

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// labelKey is the label on every container and network of a run; its value is the run id.
const labelKey = "mash-scale-rig"

const (
	createWait = 2 * time.Minute // for one network or container, the pull of the image included
	removeWait = time.Minute     // for one removal
)

// ResourceKind is what kind of thing was made.
type ResourceKind string

// The kinds.
const (
	ContainerResource ResourceKind = "container"
	NetworkResource   ResourceKind = "network"
)

// Resource is one thing the run made. ID is "" from just before it is made until the runtime has answered.
type Resource struct {
	Kind    ResourceKind `json:"kind"`
	Name    string       `json:"name"`
	ID      string       `json:"id,omitempty"`
	Host    string       `json:"host,omitempty"` // the Name of its RemoteHost; "": this host
	Removed bool         `json:"removed,omitempty"`
}

// State is the recorded-id file of a run. A file with Closed false, and no run alive, is an interrupted run: what it
// lists and does not mark removed may still exist.
type State struct {
	RunID     string     `json:"run_id"`
	PID       int        `json:"pid"`
	Closed    bool       `json:"closed"` // everything listed was removed
	Resources []Resource `json:"resources"`
}

// ReadState reads a recorded-id file.
func ReadState(path string) (State, error) {
	var s State
	b, err := os.ReadFile(path)
	if err != nil {
		return s, err
	}
	err = json.Unmarshal(b, &s)
	return s, err
}

// save writes the state whole. The caller holds r.mu.
func (r *Rig) save() error {
	b, err := json.MarshalIndent(r.state, "", "  ")
	if err != nil {
		return err
	}
	tmp := r.idFile + ".tmp"
	if err := os.WriteFile(tmp, append(b, '\n'), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, r.idFile)
}

// create makes one resource on a host with `podman args...`, whose output is its id. It records the name and the host
// first and the id after. An interrupt does not cut the command short: a thing half made would have no id.
func (r *Rig) create(ctx context.Context, on RemoteHost, kind ResourceKind, name string, args ...string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	r.mu.Lock()
	i := len(r.state.Resources)
	r.state.Resources = append(r.state.Resources, Resource{Kind: kind, Name: name, Host: on.Name})
	err := r.save()
	r.mu.Unlock()
	if err != nil {
		return "", err
	}
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), createWait)
	defer cancel()
	out, err := r.podmanOn(cctx, on, nil, args...)
	if err != nil {
		return "", err // the name stays recorded: Close looks for it
	}
	lines := strings.Fields(out)
	if len(lines) == 0 {
		return "", fmt.Errorf("%s gave no id", command(on, args[0]))
	}
	id := lines[len(lines)-1]
	r.mu.Lock()
	r.state.Resources[i].ID = id
	err = r.save()
	r.mu.Unlock()
	if err != nil {
		return "", err
	}
	return id, ctx.Err()
}

// hostNamed is the host of a recorded resource.
func (r *Rig) hostNamed(name string) RemoteHost {
	for _, h := range r.cfg.Remote {
		if h.Name == name {
			return h
		}
	}
	return RemoteHost{}
}

// notThere says whether an error of podman means that the thing does not exist. A host whose socket is gone is also
// reported as "no such file": that says nothing about the thing, which may still be there.
func notThere(err error, phrases ...string) bool {
	msg := err.Error()
	if strings.Contains(msg, "dial unix") || strings.Contains(msg, "connect to Podman") {
		return false
	}
	return slices.ContainsFunc(phrases, func(p string) bool { return strings.Contains(msg, p) })
}

// remove removes one recorded resource from its host, and nothing that is not this run's.
func (r *Rig) remove(ctx context.Context, res Resource) error {
	ref, on := res.ID, r.hostNamed(res.Host)
	if ref == "" {
		// Its making failed or was not heard of. Remove what has the name only if it carries this run's label.
		format := `{{index .Config.Labels "` + labelKey + `"}}`
		args := []string{"container", "inspect", "--format", format, res.Name}
		if res.Kind == NetworkResource {
			args = []string{"network", "inspect", "--format", `{{index .Labels "` + labelKey + `"}}`, res.Name}
		}
		out, err := r.podmanOn(ctx, on, nil, args...)
		if err != nil {
			if notThere(err, "no such", "not found") {
				return nil
			}
			return err
		}
		if strings.TrimSpace(out) != r.state.RunID {
			return nil
		}
		ref = res.Name
	}
	var err error
	if res.Kind == NetworkResource {
		// A network is removed by name: podman 4 answers `network create` with the name. Never with -f, which would
		// also remove containers on it that the run did not make.
		if _, err = r.podmanOn(ctx, on, nil, "network", "rm", ref); err != nil && notThere(err, "no such", "not found") {
			err = nil
		}
	} else {
		_, err = r.podmanOn(ctx, on, nil, "rm", "--force", "--ignore", "--time", "0", ref)
		if err != nil && notThere(err, "no such container") {
			err = nil // --rm removed it first
		}
	}
	return err
}

// Close removes everything the run made, containers before the network and the newest first, by the recorded ids. It
// goes on past a failure and returns them all. It may be called again, to try what failed. Once all is removed and that
// is saved, it does nothing more: the directory may by then hold a newer run's record.
func (r *Rig) Close() error {
	r.closing.Lock()
	defer r.closing.Unlock()
	r.mu.Lock()
	closed := r.state.Closed
	r.mu.Unlock()
	if closed {
		return nil
	}
	r.stopSampling()
	r.keepServerLog()
	r.mu.Lock()
	list := slices.Clone(r.state.Resources)
	r.mu.Unlock()
	var errs []error
	for _, kind := range []ResourceKind{ContainerResource, NetworkResource} {
		for i := len(list) - 1; i >= 0; i-- {
			if list[i].Kind != kind || list[i].Removed {
				continue
			}
			ctx, cancel := context.WithTimeout(context.Background(), removeWait)
			err := r.remove(ctx, list[i])
			cancel()
			if err != nil {
				errs = append(errs, fmt.Errorf("%s %s (%s) not removed: %w", kind, list[i].Name, list[i].ID, err))
				continue
			}
			r.mu.Lock()
			r.state.Resources[i].Removed = true
			errs = append(errs, r.save())
			r.mu.Unlock()
		}
	}
	err := errors.Join(errs...)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.state.Closed = err == nil
	serr := r.save()
	if serr != nil {
		r.state.Closed = false // not saved: a later Close tries again
	}
	return errors.Join(err, serr)
}

// keepServerLog copies the server's log out while its container is still there. A log that is not there, or does not
// come, stops nothing.
func (r *Rig) keepServerLog() {
	if r.server.id == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := r.podman(ctx, nil, "cp", r.server.id+":"+serverDir+"/nats.log", filepath.Join(r.cfg.Dir, ServerLogFile)); err != nil {
		r.logf("the server's log was not kept: %v", err)
	}
	r.server = container{}
}
