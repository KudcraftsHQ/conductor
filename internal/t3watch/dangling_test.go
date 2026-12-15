package t3watch

import (
	"testing"
	"time"

	"github.com/hammashamzah/conductor/internal/config"
	"github.com/hammashamzah/conductor/internal/t3"
	"github.com/hammashamzah/conductor/internal/tmux"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestClassifyDanglingWindow(t *testing.T) {
	home := "/home/dev"
	now := time.Date(2026, 12, 15, 4, 0, 0, 0, time.UTC)
	cfg := &config.Config{
		Projects: map[string]*config.Project{
			"facemap": {
				Path: home + "/Projects/facemap",
				Worktrees: map[string]*config.Worktree{
					"active-wt": {
						Branch: "t3/active-branch",
						Path:   home + "/.t3/worktrees/facemap/active-wt",
					},
					"archived-wt": {
						Branch:   "t3/old-branch",
						Path:     home + "/.t3/worktrees/facemap/archived-wt",
						Archived: true,
					},
				},
			},
		},
	}
	regNames, regPaths := registeredActiveWindows(cfg)

	exists := func(p string) bool {
		return p != home+"/.t3/worktrees/facemap/missing"
	}

	recent := now.Add(-10 * time.Minute).Format(time.RFC3339Nano)
	stale := now.Add(-6 * time.Hour).Format(time.RFC3339Nano)
	livePath := home + "/.t3/worktrees/cutroom/unreg-live"
	stalePath := home + "/.t3/worktrees/cutroom/unreg-stale"
	snapshot := &t3.ShellSnapshot{
		Threads: []t3.Thread{
			{ID: "t-live", WorktreePath: &livePath, UpdatedAt: recent},
			{ID: "t-stale", WorktreePath: &stalePath, UpdatedAt: stale},
		},
	}

	// 1. Deleted/missing directory is always reaped.
	assert.NotEmpty(t, classifyDanglingWindow(
		tmux.WindowInfo{ID: "@1", Name: "typemap/fix/x", PanePath: home + "/.conductor/typemap/x (deleted)"},
		regNames, regPaths, snapshot, home, now, DefaultDevIdleTimeout, exists,
	))
	assert.NotEmpty(t, classifyDanglingWindow(
		tmux.WindowInfo{ID: "@2", Name: "facemap/missing", PanePath: home + "/.t3/worktrees/facemap/missing"},
		regNames, regPaths, snapshot, home, now, DefaultDevIdleTimeout, exists,
	))

	// 2. Registered active worktree is spared.
	assert.Empty(t, classifyDanglingWindow(
		tmux.WindowInfo{ID: "@3", Name: "facemap/t3/active-branch", PanePath: home + "/.t3/worktrees/facemap/active-wt"},
		regNames, regPaths, snapshot, home, now, DefaultDevIdleTimeout, exists,
	))

	// 3. Main repo in ~/Projects is spared even if not in conductor.json.
	assert.Empty(t, classifyDanglingWindow(
		tmux.WindowInfo{ID: "@4", Name: "siap-sd/main", PanePath: home + "/Projects/siap-sd"},
		regNames, regPaths, snapshot, home, now, DefaultDevIdleTimeout, exists,
	))

	// 4. Unregistered worktree with a recent active thread is spared.
	assert.Empty(t, classifyDanglingWindow(
		tmux.WindowInfo{ID: "@5", Name: "cutroom/unreg-live", PanePath: livePath},
		regNames, regPaths, snapshot, home, now, DefaultDevIdleTimeout, exists,
	))

	// 5. Unregistered worktree with only stale/no threads is reaped.
	assert.NotEmpty(t, classifyDanglingWindow(
		tmux.WindowInfo{ID: "@6", Name: "cutroom/unreg-stale", PanePath: stalePath},
		regNames, regPaths, snapshot, home, now, DefaultDevIdleTimeout, exists,
	))

	// 6. Archived worktree still sitting in tmux with no active thread is reaped.
	assert.NotEmpty(t, classifyDanglingWindow(
		tmux.WindowInfo{ID: "@7", Name: "facemap/t3/old-branch", PanePath: home + "/.t3/worktrees/facemap/archived-wt"},
		regNames, regPaths, snapshot, home, now, DefaultDevIdleTimeout, exists,
	))
}

func TestDeciderStopsIdleUnsettledDevServerAndRestartsOnActivity(t *testing.T) {
	now := time.Date(2026, 12, 15, 4, 0, 0, 0, time.UTC)
	d := NewDecider(DefaultDebounce, DefaultMaxTeardowns)
	d.Now = func() time.Time { return now }
	d.DevIdleTimeout = 4 * time.Hour

	wtPath := "/home/dev/.t3/worktrees/facemap/t3-idle"
	wt := Worktree{
		Project:      "facemap",
		Name:         "idle-1",
		Branch:       "t3/idle",
		Path:         wtPath,
		KnownThreads: []string{"t1"},
	}

	// Idle for 5h -> DevStop.
	snapIdle := &t3.ShellSnapshot{
		Threads: []t3.Thread{{
			ID:           "t1",
			WorktreePath: &wtPath,
			UpdatedAt:    now.Add(-5 * time.Hour).Format(time.RFC3339Nano),
			Session:      &t3.ThreadSession{Status: "ready"},
		}},
	}
	decisions := d.Decide([]Worktree{wt}, snapIdle)
	require.Len(t, decisions, 1)
	assert.Equal(t, DevStop, decisions[0].Dev)
	assert.Contains(t, decisions[0].DevReason, "idle")

	// Still idle timestamp, but session is running -> DevRun.
	snapRunning := &t3.ShellSnapshot{
		Threads: []t3.Thread{{
			ID:           "t1",
			WorktreePath: &wtPath,
			UpdatedAt:    now.Add(-5 * time.Hour).Format(time.RFC3339Nano),
			Session:      &t3.ThreadSession{Status: "running"},
		}},
	}
	decisions = d.Decide([]Worktree{wt}, snapRunning)
	require.Len(t, decisions, 1)
	assert.Equal(t, DevRun, decisions[0].Dev)

	// New activity 10m ago -> DevRun.
	snapActive := &t3.ShellSnapshot{
		Threads: []t3.Thread{{
			ID:           "t1",
			WorktreePath: &wtPath,
			UpdatedAt:    now.Add(-10 * time.Minute).Format(time.RFC3339Nano),
			Session:      &t3.ThreadSession{Status: "ready"},
		}},
	}
	decisions = d.Decide([]Worktree{wt}, snapActive)
	require.Len(t, decisions, 1)
	assert.Equal(t, DevRun, decisions[0].Dev)

	// Manual `conductor t3 dev restart` 5m ago lifts idle stop -> DevRun.
	wtRestarted := wt
	wtRestarted.DevRestartedAt = now.Add(-5 * time.Minute)
	decisions = d.Decide([]Worktree{wtRestarted}, snapIdle)
	require.Len(t, decisions, 1)
	assert.Equal(t, DevRun, decisions[0].Dev)
}

func TestDeciderStopsIdleUnhostedWorktreeDevServer(t *testing.T) {
	now := time.Date(2026, 12, 15, 4, 0, 0, 0, time.UTC)
	d := NewDecider(DefaultDebounce, DefaultMaxTeardowns)
	d.Now = func() time.Time { return now }
	d.DevIdleTimeout = 4 * time.Hour

	wt := Worktree{
		Project:    "facemap",
		Name:       "shanghai-8",
		Branch:     "t3/old",
		Path:       "/home/dev/.t3/worktrees/facemap/old",
		LastCommit: now.Add(-48 * time.Hour),
	}
	decisions := d.Decide([]Worktree{wt}, &t3.ShellSnapshot{})
	require.Len(t, decisions, 1)
	assert.True(t, decisions[0].Unhosted)
	assert.Equal(t, DevStop, decisions[0].Dev)
	assert.Contains(t, decisions[0].DevReason, "idle")
}
