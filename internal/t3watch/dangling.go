package t3watch

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/hammashamzah/conductor/internal/config"
	"github.com/hammashamzah/conductor/internal/stray"
	"github.com/hammashamzah/conductor/internal/t3"
	"github.com/hammashamzah/conductor/internal/tmux"
)

// reapDanglingDevWindows closes tmux windows in the conductor session that no
// longer belong to any active worktree in conductor.json:
//
//  1. Windows whose directory is missing or "(deleted)" on disk.
//  2. Windows rooted in a worktree directory (~/.t3/worktrees/* or
//     ~/.conductor/*) that is unregistered or archived in conductor.json and
//     has no active/recent T3 thread.
//
// Main repository windows (~/Projects/*) and registered non-archived worktrees
// are never touched here.
func (w *Watcher) reapDanglingDevWindows(cfg *config.Config, snapshot *t3.ShellSnapshot) {
	windows := tmux.ListWindows()
	if len(windows) == 0 {
		return
	}
	home, _ := os.UserHomeDir()
	now := w.decider.now()
	idleTimeout := w.decider.DevIdleTimeout

	regNames, regPaths := registeredActiveWindows(cfg)

	for _, win := range windows {
		reason := classifyDanglingWindow(win, regNames, regPaths, snapshot, home, now, idleTimeout, isDir)
		if reason == "" {
			continue
		}
		w.logf("reaping dangling tmux dev window %s (%s, %s) — %s", win.ID, win.Name, win.PanePath, reason)
		if w.DryRun {
			continue
		}
		if win.PanePID > 1 {
			if pids := descendantPIDs(win.PanePID); len(pids) > 0 {
				stray.Kill(pids)
			}
		}
		if err := tmux.KillWindowByID(win.ID); err != nil {
			w.logf("could not close dangling tmux window %s (%s): %v", win.ID, win.Name, err)
		}
	}
}

func registeredActiveWindows(cfg *config.Config) (names map[string]bool, paths map[string]bool) {
	names = make(map[string]bool)
	paths = make(map[string]bool)
	if cfg == nil {
		return names, paths
	}
	for projName, proj := range cfg.Projects {
		if proj == nil {
			continue
		}
		if proj.Path != "" {
			paths[normalize(proj.Path)] = true
		}
		for _, wt := range proj.Worktrees {
			if wt == nil || wt.Archived {
				continue
			}
			if wt.Branch != "" {
				names[tmux.WindowName(projName, wt.Branch)] = true
			}
			if wt.Path != "" {
				paths[normalize(wt.Path)] = true
			}
		}
	}
	return names, paths
}

func classifyDanglingWindow(
	win tmux.WindowInfo,
	regNames map[string]bool,
	regPaths map[string]bool,
	snapshot *t3.ShellSnapshot,
	home string,
	now time.Time,
	idleTimeout time.Duration,
	dirExists func(string) bool,
) string {
	rawPath := strings.TrimSpace(win.PanePath)
	if rawPath == "" || strings.HasSuffix(rawPath, " (deleted)") || !dirExists(rawPath) {
		return "directory missing on disk"
	}
	normPath := normalize(rawPath)
	if regNames[win.Name] || regPaths[normPath] {
		return ""
	}
	if !isWorktreeRoot(normPath, home) {
		return ""
	}
	if hasActiveThreadOnPath(snapshot, normPath, now, idleTimeout) {
		return ""
	}
	return "unregistered worktree with no active thread"
}

func isWorktreeRoot(normPath, home string) bool {
	if home == "" {
		return false
	}
	prefixes := []string{
		normalize(filepath.Join(home, ".t3", "worktrees")) + string(filepath.Separator),
		normalize(filepath.Join(home, ".conductor")) + string(filepath.Separator),
	}
	for _, p := range prefixes {
		if strings.HasPrefix(normPath, p) {
			return true
		}
	}
	return false
}

// hasActiveThreadOnPath reports whether any live unsettled thread in snapshot
// belongs to normPath and is either running/starting or updated within
// idleTimeout (or has no UpdatedAt).
func hasActiveThreadOnPath(snapshot *t3.ShellSnapshot, normPath string, now time.Time, idleTimeout time.Duration) bool {
	if snapshot == nil {
		return false
	}
	for _, thread := range snapshot.Threads {
		if thread.Worktree() == "" || thread.Archived() || thread.Settled() {
			continue
		}
		if normalize(thread.Worktree()) != normPath {
			continue
		}
		if thread.Session != nil && (thread.Session.Status == "running" || thread.Session.Status == "starting") {
			return true
		}
		if idleTimeout <= 0 {
			return true
		}
		at, err := time.Parse(time.RFC3339Nano, thread.UpdatedAt)
		if err != nil {
			return true
		}
		if now.Sub(at) < idleTimeout {
			return true
		}
	}
	return false
}

// descendantPIDs returns all child/grandchild PIDs rooted under rootPID.
func descendantPIDs(rootPID int) []int {
	out, err := exec.Command("ps", "-eo", "pid=,ppid=").Output()
	if err != nil {
		return nil
	}
	children := make(map[int][]int)
	for _, line := range strings.Split(string(out), "\n") {
		fields := strings.Fields(line)
		if len(fields) != 2 {
			continue
		}
		pid, err1 := strconv.Atoi(fields[0])
		ppid, err2 := strconv.Atoi(fields[1])
		if err1 == nil && err2 == nil && pid > 1 {
			children[ppid] = append(children[ppid], pid)
		}
	}
	var result []int
	queue := append([]int{}, children[rootPID]...)
	seen := map[int]bool{rootPID: true}
	for len(queue) > 0 {
		p := queue[0]
		queue = queue[1:]
		if seen[p] {
			continue
		}
		seen[p] = true
		result = append(result, p)
		queue = append(queue, children[p]...)
	}
	return result
}
