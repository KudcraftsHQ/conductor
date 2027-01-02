package lifecycle

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// SlimResult is what Slim removed.
type SlimResult struct {
	Removed    []string `json:"removed"`           // relative paths deleted
	Skipped    []string `json:"skipped,omitempty"` // "path: why" (not ignored, tracked, NeverSlim…)
	FreedBytes int64    `json:"freedBytes"`
	// Database is the remote dev database dropped ("" if none).
	Database string `json:"database,omitempty"`
}

// Slim deletes the worktree's regenerable dirs (f.SlimTargets), each confirmed
// gitignored with `git check-ignore` and never tracked, never in NeverSlim or
// .env*. node_modules only when the lockfile is tracked. Logs, and marks the
// inventory entry SlimmedAt / SlimmedPaths.
//
// An idle worktree's remote dev database goes too, and Hydrate clones it again.
// That part stands alone: it runs when there is no dir left to delete, and a
// drop that fails leaves the entry without DatabaseDropped, for the next pass.
//
// Unlike Retire, Slim does not close tmux windows: a window still open inside
// an idle tree is more likely a shell somebody left than a dev server (the
// watcher stops those once threads settle), so Slim skips instead and tries
// again next pass.
func Slim(ctx context.Context, env *Env, f *Facts, plan Plan, s Settings, o ExecOptions) (*SlimResult, error) {
	if paused, _ := env.Paused(); paused {
		return nil, ErrPaused
	}
	// Announced before the last look at the facts; see dbDrop.
	var drop *dbDrop
	dbBusy := ""
	if f.RemoteDB != "" && !o.DryRun {
		var err error
		if drop, err = beginDBDrop(env, f.Path); err != nil {
			dbBusy = f.RemoteDB + ": " + err.Error()
		}
		defer drop.end()
	}
	fresh, _, why := recheck(ctx, env, f, ActionSlim, s, o.Force)
	if why != "" {
		return nil, skipped(env, ActionSlim, f, plan.Forced, why)
	}
	if busy := busyInside(ctx, fresh.Path); busy != "" {
		return nil, skipped(env, ActionSlim, f, plan.Forced, busy)
	}

	allowed := map[string]bool{}
	for _, a := range s.SlimAllowlist {
		allowed[a] = true
	}
	for _, n := range NeverSlim {
		delete(allowed, n)
	}

	res := &SlimResult{}
	db := dbIdle(fresh, s, env.Now(), o.Force)
	if db != "" && drop == nil && !o.DryRun {
		res.Skipped = append(res.Skipped, firstNonEmpty(dbBusy, db+": appeared since the plan"))
		db = ""
	}
	var targets []string
	for _, rel := range fresh.SlimTargets {
		if reason := slimRefusal(ctx, fresh, rel, allowed); reason != "" {
			res.Skipped = append(res.Skipped, rel+": "+reason)
			continue
		}
		targets = append(targets, rel)
	}
	sort.Strings(targets)

	if o.DryRun {
		res.Removed, res.Database = targets, db
		_ = env.LogEvent(Event{Action: ActionSlim, Path: f.Path, Result: "dry-run",
			Reason: "would have " + slimmedWhat(res), Forced: plan.Forced})
		return res, nil
	}
	if len(targets) == 0 && db == "" {
		why := "nothing slimmable"
		if len(res.Skipped) > 0 {
			why += ": " + strings.Join(res.Skipped, "; ")
		}
		return res, skipped(env, ActionSlim, f, plan.Forced, why)
	}

	var failures []string
	// The database first: deleting dirs touches their parents' mtimes, and the
	// worktree would read as just used.
	if db != "" {
		if err := drop.run(ctx, db); err != nil {
			failures = append(failures, err.Error())
		} else {
			res.Database = db
		}
	}
	for _, rel := range targets {
		full := filepath.Join(fresh.Path, rel)
		freed, _ := OwnBytes(full)
		if err := os.RemoveAll(full); err != nil {
			failures = append(failures, rel+": "+err.Error())
			continue
		}
		res.Removed = append(res.Removed, rel)
		res.FreedBytes += freed
	}

	ev := Event{Action: ActionSlim, Path: f.Path, Result: "ok", FreedBytes: res.FreedBytes, Forced: plan.Forced,
		Reason: slimmedWhat(res)}
	var err error
	if len(failures) > 0 {
		err = errors.New(strings.Join(failures, "; "))
		ev.Result, ev.Error = "failed", err.Error()
	}
	_ = env.LogEvent(ev)
	if len(res.Removed) > 0 {
		now := env.Now().UTC()
		errMsg := ""
		if err != nil {
			errMsg = err.Error()
		}
		recordOutcome(env, f.Path, ActionSlim, errMsg, func(en *Entry) {
			en.SlimmedAt = now
			en.SlimmedPaths = mergePaths(en.SlimmedPaths, res.Removed)
		})
	} else if err != nil {
		recordOutcome(env, f.Path, ActionSlim, err.Error(), nil)
	} else {
		recordOutcome(env, f.Path, ActionSlim, "", nil) // only the database went
	}
	return res, err
}

// slimRefusal returns why rel must not be deleted, or "".
func slimRefusal(ctx context.Context, f *Facts, rel string, allowed map[string]bool) string {
	base := filepath.Base(rel)
	switch {
	case !safeRel(f.Path, rel):
		return "not a plain directory inside the worktree"
	case !allowed[base]:
		return "not on the slim allowlist"
	case strings.HasPrefix(base, ".env"):
		return "never slimmed (.env*)"
	case base == "node_modules" && !f.LockfileTracked:
		return "no tracked lockfile"
	}
	for _, part := range strings.Split(rel, string(filepath.Separator)) {
		for _, n := range NeverSlim {
			if part == n {
				return "inside " + n
			}
		}
	}
	info, err := os.Lstat(filepath.Join(f.Path, rel))
	if err != nil || !info.IsDir() {
		return "not a directory"
	}
	// check-ignore exits 0 only when the path is ignored; tracked paths are
	// never reported as ignored.
	if _, err := fxGit(ctx, f.Path, "check-ignore", "-q", "--", rel); err != nil {
		return "not gitignored"
	}
	tracked, err := fxGit(ctx, f.Path, "ls-files", "--", rel)
	if err != nil {
		return "git ls-files failed: " + err.Error()
	}
	if tracked != "" {
		return "has tracked files"
	}
	return ""
}

func mergePaths(a, b []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, p := range append(append([]string(nil), a...), b...) {
		if !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	sort.Strings(out)
	return out
}

// slimSummary is one human line for a slim result.
func slimSummary(r *SlimResult) string {
	if r == nil {
		return ""
	}
	return fmt.Sprintf("%s (%s)", slimmedWhat(r), humanBytes(r.FreedBytes))
}

// slimmedWhat names what went: "removed node_modules, .vite; dropped database dev_x".
func slimmedWhat(r *SlimResult) string {
	var parts []string
	if len(r.Removed) > 0 {
		parts = append(parts, "removed "+strings.Join(r.Removed, ", "))
	}
	if r.Database != "" {
		parts = append(parts, "dropped database "+r.Database)
	}
	if len(parts) == 0 {
		return "removed nothing"
	}
	return strings.Join(parts, "; ")
}

// humanBytes renders 1.2 GB / 340 MB / 12 KB.
func humanBytes(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1f GB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%d MB", n>>20)
	case n >= 1<<10:
		return fmt.Sprintf("%d KB", n>>10)
	}
	return fmt.Sprintf("%d B", n)
}
