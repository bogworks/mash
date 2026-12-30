package drive

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/bogworks/mash/scripts/scale/record"
	"github.com/bogworks/mash/scripts/scale/rig"
)

// World is what the run does to the machines and the server, and what it asks of them.
type World interface {
	// SilenceNetwork makes a machine hear nothing and be heard by nobody, its interface kept; RestoreNetwork ends it.
	SilenceNetwork(ctx context.Context, m int) error
	RestoreNetwork(ctx context.Context, m int) error
	StopServer(ctx context.Context) error
	StartServer(ctx context.Context) error
	// Who is what `mash who` says, asked on machine 1, which is never cut.
	Who(ctx context.Context) (map[string]record.State, error)
	// Serving is the mash serve processes of all machines: address to process id and start time.
	Serving(ctx context.Context) (map[string]string, error)
}

// Machines is what the world needs of *rig.Rig.
type Machines interface {
	Executor
	SilenceNetwork(ctx context.Context, m int) error
	RestoreNetwork(ctx context.Context, m int) error
	StopServer(ctx context.Context) error
	StartServer(ctx context.Context) error
	EndpointEnv(address string) []string
}

type rigWorld struct {
	Machines
	profile record.Profile
}

// NewWorld is the world on the rig's machines.
func NewWorld(m Machines, p record.Profile) World { return rigWorld{m, p} }

func (w rigWorld) output(ctx context.Context, m int, c rig.Command) ([]byte, error) {
	var out, errOut strings.Builder
	c.Stdout, c.Stderr = &out, &errOut
	code, err := w.Exec(ctx, m, c)
	if err != nil {
		return nil, err
	}
	if code != 0 {
		return nil, fmt.Errorf("exit %d: %.300s", code, rig.Redact(strings.TrimSpace(errOut.String()+" "+out.String())))
	}
	return []byte(out.String()), nil
}

func (w rigWorld) Who(ctx context.Context) (map[string]record.State, error) {
	asker := record.Endpoints(w.profile)[0].Address
	out, err := w.output(ctx, 1, rig.Command{Args: []string{"mash", "who", "--json"}, Env: w.EndpointEnv(asker)})
	if err != nil {
		return nil, fmt.Errorf("mash who: %w", err)
	}
	return parseWho(out)
}

func parseWho(out []byte) (map[string]record.State, error) {
	var v struct {
		Endpoints []struct {
			Address string `json:"address"`
			Online  bool   `json:"online"`
		} `json:"endpoints"`
	}
	if err := json.Unmarshal(out, &v); err != nil || v.Endpoints == nil {
		return nil, errors.New("mash who --json did not give a list of endpoints")
	}
	listed := map[string]record.State{}
	for _, e := range v.Endpoints {
		listed[e.Address] = record.Offline
		if e.Online {
			listed[e.Address] = record.Online
		}
	}
	return listed, nil
}

// servingScript prints "<address> <pid> <start time>" for each process whose command line begins with $1, from /proc:
// it asks neither mash nor the stand-in.
const servingScript = `want=$1
for d in /proc/[0-9]*; do
  a=$(tr '\0' ' ' < "$d/cmdline" 2>/dev/null) || continue
  case $a in "$want "*) ;; *) continue ;; esac
  e=$(tr '\0' '\n' < "$d/environ" 2>/dev/null | sed -n 's/^MASH_ENDPOINT=//p')
  s=$(cat "$d/stat" 2>/dev/null) || continue
  set -- ${s##*) }
  echo "$e ${d#/proc/} ${20}"
done`

func (w rigWorld) Serving(ctx context.Context) (map[string]string, error) {
	procs := map[string]string{}
	for m := 1; m <= w.profile.Machines; m++ {
		out, err := w.output(ctx, m, rig.Command{Args: []string{"sh", "-c", servingScript, "sh", rig.BinDir + "/mash serve"}})
		if err != nil {
			return nil, fmt.Errorf("the processes of machine %d: %w", m, err)
		}
		parseServing(procs, string(out))
	}
	return procs, nil
}

// parseServing adds each line's process to procs; two processes of one endpoint are both named.
func parseServing(procs map[string]string, out string) {
	for _, l := range strings.Split(out, "\n") {
		f := strings.Fields(l)
		if len(f) != 3 {
			continue
		}
		id := f[1] + " started " + f[2]
		if old := procs[f[0]]; old != "" {
			id = old + ", " + id
		}
		procs[f[0]] = id
	}
}
