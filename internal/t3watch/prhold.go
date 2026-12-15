package t3watch

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/hammashamzah/conductor/internal/lifecycle"
)

// PRRefreshInterval is how often each candidate worktree's last local commit
// timestamp is refreshed (using fast local git, without calling `gh pr list`).
const PRRefreshInterval = 5 * time.Minute

// prFacts caches each candidate worktree's local LastCommit timestamp off the
// hot tick path so dev-idle checks never spawn `gh` or block reconciliation.
type prFacts struct {
	mu      sync.Mutex
	byPath  map[string]time.Time
	at      time.Time
	running bool
}

// prCandidate is a worktree whose dev server idle-stop could apply to.
func prCandidate(w Worktree) bool {
	return !w.IsRoot && !w.Archived && !w.Hibernated && !w.Missing && w.Path != ""
}

// annotatePRs fills each candidate's LastCommit (from local git) and
// DevRestartedAt (from local state). It deliberately does not call `gh pr list`
// so `conductor t3 watch` stays focused on local dev server / port / worktree
// management with minimal CPU overhead.
func (w *Watcher) annotatePRs(ctx context.Context, worktrees []Worktree) {
	var paths []string
	for _, wt := range worktrees {
		if prCandidate(wt) {
			paths = append(paths, wt.Path)
		}
	}

	p := &w.prs
	p.mu.Lock()
	first := p.at.IsZero() && !p.running
	due := !p.running && time.Since(p.at) >= PRRefreshInterval
	if due {
		p.running = true
	}
	p.mu.Unlock()
	if due {
		if first {
			w.refreshPRs(ctx, paths)
		} else {
			go w.refreshPRs(ctx, paths)
		}
	}

	p.mu.Lock()
	commits := p.byPath
	p.mu.Unlock()
	for i := range worktrees {
		wt := &worktrees[i]
		if !prCandidate(*wt) {
			continue
		}
		wt.DevRestartedAt = devRestartedAt(wt.Path)
		wt.DevManuallyStopped = IsDevManuallyStopped(wt.Path)
		if at, ok := commits[normalize(wt.Path)]; ok {
			wt.LastCommit = at
		}
	}
}

func (w *Watcher) refreshPRs(ctx context.Context, paths []string) {
	out := make(map[string]time.Time, len(paths))
	var mu sync.Mutex
	var wg sync.WaitGroup
	sem := make(chan struct{}, 8)
	for _, path := range paths {
		wg.Add(1)
		sem <- struct{}{}
		go func(path string) {
			defer wg.Done()
			defer func() { <-sem }()
			if at := localLastCommit(ctx, path); !at.IsZero() {
				mu.Lock()
				out[normalize(path)] = at
				mu.Unlock()
			}
		}(path)
	}
	wg.Wait()

	p := &w.prs
	p.mu.Lock()
	p.byPath, p.at, p.running = out, time.Now(), false
	p.mu.Unlock()
}

func localLastCommit(ctx context.Context, path string) time.Time {
	cmd := exec.CommandContext(ctx, "git", "--no-optional-locks", "-C", path, "log", "-1", "--format=%cI")
	out, err := cmd.Output()
	if err != nil {
		return time.Time{}
	}
	at, err := time.Parse(time.RFC3339, strings.TrimSpace(string(out)))
	if err != nil {
		return time.Time{}
	}
	return at
}

// MarkDevRestart records that somebody asked for the worktree's dev server by
// hand, which lifts its idle stop and any manual stop. It must be written
// before the server is started, or the watcher can stop it again in between.
func MarkDevRestart(path string) error {
	_ = ClearDevStop(path)
	file := devRestartFile(path)
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		return err
	}
	return os.WriteFile(file, []byte(normalize(path)+"\n"), 0o644)
}

// MarkDevStop records that somebody explicitly stopped the worktree's dev
// server via `conductor t3 dev stop`, so the watcher will not auto-start it
// again until `conductor t3 dev restart` clears the marker.
func MarkDevStop(path string) error {
	file := devStopFile(path)
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		return err
	}
	return os.WriteFile(file, []byte(normalize(path)+"\n"), 0o644)
}

// ClearDevStop removes any manual-stop marker for the worktree.
func ClearDevStop(path string) error {
	err := os.Remove(devStopFile(path))
	if os.IsNotExist(err) {
		return nil
	}
	return err
}

// IsDevManuallyStopped reports whether `conductor t3 dev stop` pinned this
// worktree's dev server stopped.
func IsDevManuallyStopped(path string) bool {
	_, err := os.Stat(devStopFile(path))
	return err == nil
}

func devRestartedAt(path string) time.Time {
	st, err := os.Stat(devRestartFile(path))
	if err != nil {
		return time.Time{}
	}
	return st.ModTime()
}

func devRestartFile(path string) string {
	sum := sha256.Sum256([]byte(normalize(path)))
	return filepath.Join(lifecycle.StateDir(), "dev-restarts", hex.EncodeToString(sum[:8]))
}

func devStopFile(path string) string {
	sum := sha256.Sum256([]byte(normalize(path)))
	return filepath.Join(lifecycle.StateDir(), "dev-stops", hex.EncodeToString(sum[:8]))
}
