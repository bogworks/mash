package drive

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"path/filepath"

	"github.com/bogworks/mash/scripts/scale/rig"
)

// RigStage is the stage on containers. cfg has the programs on the host; its Dir and Log are set here. pluginDir is
// the plugin of the build under test, on the host.
func RigStage(cfg rig.Config, pluginDir string, log io.Writer) Stage {
	return func(ctx context.Context, dir string, fn func(context.Context, Env) error) (Outcome, error) {
		cfg.Dir, cfg.Log = dir, log
		var out Outcome
		err := rig.Run(ctx, cfg, func(ctx context.Context, r *rig.Rig) error {
			defer func() { out.Measurements = append(rig.Measurements(r.Usage()), r.Links()...) }()
			for m := 1; m <= cfg.Profile.Machines; m++ {
				if err := r.CopyIn(ctx, m, pluginDir, PluginDir); err != nil {
					return err
				}
			}
			return fn(ctx, Env{World: NewWorld(r, cfg.Profile), StandIn: NewStandIn(r, r.ServerURL(), log),
				RunID: r.RunID(), Machines: r.Machines()})
		})
		state, serr := rig.ReadState(filepath.Join(dir, rig.IDFile))
		// With no file of ids nothing was made.
		out.Removed = errors.Is(serr, fs.ErrNotExist) || (serr == nil && state.Closed)
		return out, err
	}
}

var _ Machines = (*rig.Rig)(nil)
