package lifecycle

import (
	"context"
	"path/filepath"
	"time"
)

// PassOptions select what one planning pass looks at.
type PassOptions struct {
	Gather GatherOptions
	Force  bool
	// RemoteDBs asks the remote servers which dev databases exist (one SSH call
	// each), which planning a drop needs. Only a gc pass sets it.
	RemoteDBs bool
	// Paths restricts the pass to these worktrees (realpath'd); empty = all.
	Paths []string
}

// Pass is one read-only planning pass: every worktree, its facts and its plan.
// Sweep (phase 2) executes a Pass; `wt ls` and `wt gc --dry-run` print one.
type Pass struct {
	At        time.Time
	Paused    bool
	PauseInfo PauseInfo
	Facts     []*Facts
	Plans     []Plan // Plans[i] is for Facts[i]
	Inventory *Inventory
	// Orphans are registered worktrees whose directory is gone but whose
	// database or ports are not. Nil unless RemoteDBs was set.
	Orphans []Orphan
	// RemoteErrs: servers that could not be listed; nothing on them is planned.
	RemoteErrs []string
}

// PlanPass discovers, gathers and classifies. It writes nothing.
func PlanPass(ctx context.Context, env *Env, o PassOptions) (*Pass, error) {
	inv, err := env.LoadInventory()
	if err != nil {
		return nil, err
	}
	cands, err := Discover(ctx, env)
	if err != nil {
		return nil, err
	}
	if len(o.Paths) > 0 {
		want := map[string]bool{}
		for _, p := range o.Paths {
			if abs, err := filepath.Abs(p); err == nil {
				p = abs
			}
			want[realpath(p)] = true
		}
		kept := cands[:0]
		for _, c := range cands {
			if want[c.Path] {
				kept = append(kept, c)
			}
		}
		cands = kept
	}
	paused, info := env.Paused()
	now := env.Now()
	var orphans []Orphan
	var remoteErrs []string
	if o.RemoteDBs && env.Config != nil {
		env.remoteDBs = listRemoteDBs(ctx, env.Config)
		remoteErrs = env.remoteDBs.errorLines(env.Config)
		orphans = findOrphans(env.Config, env.remoteDBs, o.Paths, now)
	}
	facts := Gather(ctx, env, cands, inv, o.Gather)
	plans := make([]Plan, len(facts))
	for i, f := range facts {
		plans[i] = Classify(f, env.SettingsFor(f.RepoRoot), now, ClassifyOptions{Paused: paused, Force: o.Force})
	}
	return &Pass{At: now, Paused: paused, PauseInfo: info, Facts: facts, Plans: plans, Inventory: inv,
		Orphans: orphans, RemoteErrs: remoteErrs}, nil
}

// Counts returns how many worktrees are in each state.
func (p *Pass) Counts() map[State]int {
	out := map[State]int{}
	for _, pl := range p.Plans {
		out[pl.State]++
	}
	return out
}

// ActionCounts returns how many worktrees each action would touch.
func (p *Pass) ActionCounts() map[Action]int {
	out := map[Action]int{}
	for _, pl := range p.Plans {
		if pl.Action != ActionNone {
			out[pl.Action]++
		}
	}
	return out
}
