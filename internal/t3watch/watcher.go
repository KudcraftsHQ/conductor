package t3watch

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"sync"
	"time"

	"github.com/hammashamzah/conductor/internal/config"
	"github.com/hammashamzah/conductor/internal/ready"
	"github.com/hammashamzah/conductor/internal/store"
	"github.com/hammashamzah/conductor/internal/stray"
	"github.com/hammashamzah/conductor/internal/t3"
	"github.com/hammashamzah/conductor/internal/tmux"
	"github.com/hammashamzah/conductor/internal/workspace"
)

// Defaults for the watcher loop.
const (
	// DefaultInterval is how often T3 is polled as a safety floor. Against a V2
	// server a live subscribeShell stream triggers passes on changes; polling at
	// 60s avoids hammering T3's SQLite projection when idle.
	DefaultInterval = 60 * time.Second
	// DefaultDebounce is how long a worktree sits with no live thread before
	// its resources are released.
	DefaultDebounce = 10 * time.Minute
	// DefaultMaxTeardowns is the batch above which deletions are treated as an
	// accident — a deleted project, most likely — rather than an instruction.
	DefaultMaxTeardowns = 3
	// DefaultSettleDebounce is how long a worktree's threads must all stay
	// settled before its dev server is stopped.
	DefaultSettleDebounce = 2 * time.Minute
	// DevSweepInterval is how often every worktree's dev server is checked
	// against what its threads want, not only the ones whose verdict changed.
	// That catches a server killed from outside, or one an agent started by
	// hand, without probing tmux for a hundred worktrees every five seconds.
	DevSweepInterval = time.Minute
)

// Watcher follows T3's threads and keeps conductor's worktrees in step.
type Watcher struct {
	store   *store.Store
	client  *t3.Client
	decider *Decider

	Interval time.Duration
	// DryRun reports what it would do and does none of it.
	DryRun bool
	Log    io.Writer

	mu      sync.Mutex
	cancel  context.CancelFunc
	done    chan struct{}
	lastErr error

	// devApplied is the last dev verdict carried out per worktree, so a tick
	// only touches tmux for the worktrees whose verdict changed.
	devApplied map[string]DevWant
	lastSweep  time.Time
	// lastInconsistent is whether the last snapshot was inconsistent, so that
	// is logged once per change rather than every tick.
	lastInconsistent bool
	// lastRefused is the suppressed teardown count last reported, so the
	// refusal is logged when it changes rather than on every tick.
	lastRefused int
	// wakeFailed is the last reason each worktree could not be woken, so a
	// wake that keeps failing the same way is logged once, not every tick.
	wakeFailed map[string]string

	// lc runs the worktree lifecycle's revive/hydrate when a thread unsettles.
	lc lifecycleHooks

	// prs is each worktree's PR facts, for the PR hold.
	prs prFacts

	// shell is the V2 shell subscription, when there is one. It only shortens
	// the time to react; polling continues underneath it regardless.
	shell          *t3.ShellWatch
	shellStartedAt time.Time
	shellBackoff   time.Duration
	nextShellDial  time.Time
	lastTick       time.Time
}

// New builds a watcher over the given store.
func New(s *store.Store) (*Watcher, error) {
	// Before anything is spawned: setup and archive scripts need bun and
	// conductor, which a systemd service's PATH does not have.
	ensureUserPath()
	client, err := t3.New()
	if err != nil {
		return nil, err
	}
	return &Watcher{
		store:      s,
		client:     client,
		decider:    NewDecider(DefaultDebounce, DefaultMaxTeardowns),
		Interval:   DefaultInterval,
		Log:        os.Stdout,
		devApplied: make(map[string]DevWant),
	}, nil
}

// SetDebounce overrides how long hibernation waits.
func (w *Watcher) SetDebounce(d time.Duration) { w.decider.Debounce = d }

// SetSettleDebounce overrides how long a settled worktree keeps its dev server.
func (w *Watcher) SetSettleDebounce(d time.Duration) { w.decider.SettleDebounce = d }

// SetDevIdleTimeout overrides how long an idle worktree keeps its dev server.
func (w *Watcher) SetDevIdleTimeout(d time.Duration) { w.decider.DevIdleTimeout = d }

// SetMaxTeardowns overrides the batch-deletion cap.
func (w *Watcher) SetMaxTeardowns(n int) { w.decider.MaxTeardowns = n }

func (w *Watcher) logf(format string, args ...any) {
	if w.Log == nil {
		return
	}
	// Timestamped: the service appends to a plain file, so without this there
	// is no telling when anything happened.
	fmt.Fprintf(w.Log, "%s [t3watch] "+format+"\n", append([]any{Timestamp()}, args...)...)
}

// Timestamp is the prefix every watcher log line carries: RFC3339 in UTC, so
// the plain log file the service appends to can be lined up against T3's own
// event times. Rotation is logrotate's job (copytruncate), not ours.
func Timestamp() string { return time.Now().UTC().Format(time.RFC3339) }

// Start runs the loop until Stop is called.
func (w *Watcher) Start() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.cancel != nil {
		return fmt.Errorf("watcher is already running")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	err := w.client.Ping(ctx)
	cancel()
	if err != nil {
		return fmt.Errorf("T3 Code is not reachable: %w", err)
	}

	ctx, cancel = context.WithCancel(context.Background())
	w.cancel = cancel
	w.done = make(chan struct{})

	go w.loop(ctx)
	return nil
}

// Stop ends the loop and waits for the current tick to finish.
func (w *Watcher) Stop() {
	w.mu.Lock()
	cancel, done := w.cancel, w.done
	w.cancel = nil
	w.mu.Unlock()

	if cancel == nil {
		return
	}
	cancel()
	<-done
}

func (w *Watcher) loop(ctx context.Context) {
	defer close(w.done)
	defer w.closeShellWatch()

	// The first pass is a catch-up: nothing replays what happened while the
	// watcher was down, so every worktree is judged from scratch on boot.
	if err := w.Tick(ctx); err != nil {
		w.logf("first pass failed: %v", err)
		w.recover(err)
	}
	w.ensureShellWatch(ctx)

	ticker := time.NewTicker(w.Interval)
	defer ticker.Stop()

	// kick coalesces a burst of shell changes into one pass shortly after.
	var kick <-chan time.Time
	for {
		var changed, ended <-chan struct{}
		if w.shell != nil {
			changed, ended = w.shell.Changed(), w.shell.Done()
		}
		select {
		case <-ctx.Done():
			return
		case <-ended:
			w.logf("shell subscription ended (%v); polling until it reconnects", w.shell.Err())
			w.recordShellDisconnect()
			w.closeShellWatch()
		case <-changed:
			if kick == nil {
				delay := shellKickDelay
				if since := time.Since(w.lastTick); since < shellKickMinGap {
					if wait := shellKickMinGap - since; wait > delay {
						delay = wait
					}
				}
				kick = time.After(delay)
			}
		case <-kick:
			kick = nil
			w.runTick(ctx)
		case <-ticker.C:
			w.runTick(ctx)
			w.ensureShellWatch(ctx)
		}
	}
}

// shellKickDelay batches the burst of stream items one user action produces,
// and shellKickMinGap bounds how often continuous agent streaming can trigger
// a full T3 snapshot.
const (
	shellKickDelay    = 2 * time.Second
	shellKickMinGap   = 60 * time.Second
	shellBackoffInit  = 15 * time.Second
	shellBackoffMax   = 5 * time.Minute
	shellStableWindow = 30 * time.Second
)

func (w *Watcher) runTick(ctx context.Context) {
	w.lastTick = time.Now()
	if err := w.Tick(ctx); err != nil {
		w.mu.Lock()
		w.lastErr = err
		w.mu.Unlock()
		w.logf("tick failed: %v", err)
		w.recover(err)
	}
}

// recordShellDisconnect backs off reconnects when the subscription drops
// quickly (e.g. an unsupported RPC), and resets backoff after a healthy run.
func (w *Watcher) recordShellDisconnect() {
	if !w.shellStartedAt.IsZero() && time.Since(w.shellStartedAt) >= shellStableWindow {
		w.shellBackoff = 0
		w.nextShellDial = time.Time{}
		return
	}
	if w.shellBackoff == 0 {
		w.shellBackoff = shellBackoffInit
	} else {
		w.shellBackoff *= 2
		if w.shellBackoff > shellBackoffMax {
			w.shellBackoff = shellBackoffMax
		}
	}
	w.nextShellDial = time.Now().Add(w.shellBackoff)
}

// recover reacts to a failed pass by re-reading where T3 is.
//
// The origin used to be captured once at startup. T3 chooses its port when it
// starts, so after a restart on a different port the watcher kept polling a
// dead address forever. Rediscovering on failure also drops the cached
// orchestration protocol, so a server upgraded from V1 to V2 is re-detected.
func (w *Watcher) recover(error) {
	before := w.client.Origin
	if w.client.Rediscover() {
		w.logf("T3 Code moved from %s to %s", before, w.client.Origin)
	}
	w.closeShellWatch()
}

// ensureShellWatch opens the V2 shell subscription if there is none. Against a
// V1 server it is a no-op: the protocol is cached, so this costs nothing.
func (w *Watcher) ensureShellWatch(ctx context.Context) {
	if w.shell != nil {
		return
	}
	if !w.nextShellDial.IsZero() && time.Now().Before(w.nextShellDial) {
		return
	}
	dialCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	watch, err := w.client.WatchShell(dialCtx)
	if err != nil {
		w.recordShellDisconnect()
		return // V1, or unreachable: polling covers both.
	}
	w.shell = watch
	w.shellStartedAt = time.Now()
}

func (w *Watcher) closeShellWatch() {
	if w.shell != nil {
		w.shell.Close()
		w.shell = nil
	}
}

// Tick runs one reconciliation pass. Exported so `conductor t3 watch once` can
// run exactly one, which is also how the whole thing is exercised by hand.
func (w *Watcher) Tick(ctx context.Context) error {
	snapshot, err := w.client.Snapshot(ctx)
	if err != nil {
		return fmt.Errorf("failed to read the T3 snapshot: %w", err)
	}

	// Reload only now, after the (V2: multi-read, ~300ms) snapshot.
	// conductor.json is rewritten whole by whoever saves last, and anything
	// this tick writes is saved from the state loaded here; reloading before
	// the snapshot left that whole read as a window in which a concurrent
	// `conductor worktree create` was silently overwritten.
	if err := w.store.Reload(); err != nil {
		return fmt.Errorf("failed to reload conductor state: %w", err)
	}

	if snapshot.Inconsistent != w.lastInconsistent {
		if snapshot.Inconsistent {
			w.logf("T3 kept changing while it was read; teardowns wait for a consistent snapshot")
		}
		w.lastInconsistent = snapshot.Inconsistent
	}

	// Before anything else touches a path whose thread just unsettled: a
	// retired worktree is revived, a slimmed one reinstalled. A path being
	// restored sits out Decide until that is done.
	w.runLifecycleHooks(snapshot)

	cfg := w.store.GetConfigSnapshot()
	worktrees := collect(cfg)
	w.annotatePRs(ctx, worktrees)
	if held := w.lifecycleHeld(worktrees); len(held) != len(worktrees) {
		worktrees = held
	}
	decisions := w.decider.Decide(worktrees, snapshot)

	// Decide suppresses an implausibly large batch of deletions rather than
	// acting on it, but staying silent about that would look identical to a
	// quiet tick — and this is exactly the moment somebody needs to know.
	// It is said once per change of count, though: repeated every five seconds
	// it grew the log to tens of megabytes and buried everything else.
	gone := goneWorktrees(worktrees, snapshot)
	refused := len(gone)
	if refused <= w.decider.MaxTeardowns {
		refused = 0
	}
	if refused != w.lastRefused && refused > 0 {
		w.logf("refusing to tear down %d worktrees at once — deleting a T3 project deletes every thread in it. "+
			"Run 'conductor t3 reconcile --archive' if this really was intended. %v", refused, gone)
	}
	w.lastRefused = refused

	for _, decision := range decisions {
		w.apply(cfg, decision)
	}
	w.syncDevServers(cfg, snapshot, decisions)
	return nil
}

// syncDevServers makes each live worktree's dev server match its threads:
// running while any is unsettled, stopped once all are settled.
//
// The server must be the supervised one in the worktree's tmux window, never
// one an agent started by hand. A server on a worktree's port while its window
// is not serving is a stray: it is killed whatever the verdict, and a worktree
// that should be running then gets its supervised server in its place.
func (w *Watcher) syncDevServers(cfg *config.Config, snapshot *t3.ShellSnapshot, decisions []Decision) {
	if w.devApplied == nil {
		w.devApplied = make(map[string]DevWant)
	}
	now := time.Now()
	sweep := now.Sub(w.lastSweep) >= DevSweepInterval

	var due []Decision
	for _, decision := range decisions {
		key := decision.Worktree.Key()
		if decision.Dev == DevKeep {
			if decision.Action != ActionNone {
				delete(w.devApplied, key) // Judge it afresh once it settles down.
			}
			continue
		}
		if sweep || w.devApplied[key] != decision.Dev {
			due = append(due, decision)
		}
	}
	if sweep {
		w.lastSweep = now
		w.reapDanglingDevWindows(cfg, snapshot)
	}
	if len(due) == 0 {
		return
	}

	listeners := stray.ListenersByPort()
	for _, decision := range due {
		if w.syncDevServer(decision, listeners) {
			w.devApplied[decision.Worktree.Key()] = decision.Dev
		}
	}
}

// syncDevServer carries out one worktree's verdict, and reports whether the
// worktree now matches it.
func (w *Watcher) syncDevServer(decision Decision, listeners map[int][]int) bool {
	worktree := decision.Worktree
	serving := tmux.WindowExists(worktree.Project, worktree.Branch) &&
		!tmux.DevServerStopped(worktree.Project, worktree.Branch)

	if !serving {
		var raw []int
		for _, port := range worktree.Ports {
			raw = append(raw, listeners[port]...)
		}
		pids := stray.FilterForWorktree(raw, worktree.Path)
		if decision.Dev == DevStop && len(pids) == 0 {
			// An agent's `bun run dev` takes the project's default port, not
			// the worktree's. Once the work is settled, anything serving from
			// inside the tree outside tmux is one of those.
			pids = stray.Rooted(worktree.Path, listeners)
		}
		if len(pids) > 0 {
			w.logf("killing unsupervised dev server for %s (pid %v) — it belongs in the conductor window",
				worktree.Key(), pids)
			if !w.DryRun {
				stray.Kill(pids)
			}
		}
	}

	switch decision.Dev {
	case DevStop:
		if !serving {
			return true
		}
		w.logf("stopping dev server for %s — %s", worktree.Key(), decision.DevReason)
		if w.DryRun {
			return false
		}
		if err := tmux.StopDevServer(worktree.Project, worktree.Branch); err != nil {
			w.logf("could not stop dev server for %s: %v", worktree.Key(), err)
			return false
		}
		return true

	case DevRun:
		if serving {
			return true
		}
		w.logf("starting dev server for %s — %s", worktree.Key(), decision.DevReason)
		if w.DryRun {
			return false
		}
		if _, err := tmux.EnsureDevServer(worktree.Project, worktree.Branch, worktree.Path); err != nil {
			w.logf("could not start dev server for %s: %v", worktree.Key(), err)
			return false
		}
		return true
	}
	return true
}

// apply carries out one decision. Failures are logged and the pass continues:
// one worktree that cannot be woken must not stop the others being tidied.
func (w *Watcher) apply(cfg *config.Config, decision Decision) {
	worktree := decision.Worktree
	if decision.Unhosted {
		// Decided only for its PR hold; syncDevServers does all of it.
		return
	}
	manager := workspace.NewManagerWithStore(cfg, w.store)

	// The thread index is refreshed on every tick, whatever the action. Once a
	// thread is deleted there is nothing left to associate it with a worktree,
	// so the index has to be current *before* that happens.
	w.rebind(worktree, decision.Threads)

	switch decision.Action {
	case ActionNone:
		return

	case ActionHibernate:
		if decision.Dormant {
			// Said once: the next pass sees it hibernated and leaves it be.
			w.logf("hibernating %s — its directory %s is gone (pruned by T3); it wakes when the directory returns",
				worktree.Key(), worktree.Path)
		} else {
			w.logf("hibernating %s (%d archived thread(s), no live ones)", worktree.Key(), decision.Archive)
		}
		if w.DryRun {
			return
		}
		if err := manager.ReleaseResources(worktree.Project, worktree.Name); err != nil {
			w.logReleaseError("hibernate", worktree, err)
		}

	case ActionWake:
		if !isDir(worktree.Path) {
			// The directory vanished between collect and now; the decider
			// keeps dormant worktrees away from here otherwise. Provisioning
			// would fail, and touching T3's terminals for it would make T3
			// recreate the worktree. Say so once and leave it.
			w.wakeFailure(worktree.Key(), fmt.Sprintf("worktree directory %s is missing", worktree.Path))
			return
		}
		w.logf("waking %s (%d live thread(s))", worktree.Key(), decision.Live)
		if w.DryRun {
			return
		}
		if err := manager.Provision(worktree.Project, worktree.Name); err != nil {
			w.wakeFailure(worktree.Key(), err.Error())
			return
		}
		delete(w.wakeFailed, worktree.Key())
		OpenLogTerminal(w.client, worktree.Project, worktree.Branch, worktree.Path, decision.LogThread)

	case ActionTeardown:
		w.logf("tearing down %s — every thread bound to it was deleted", worktree.Key())
		if w.DryRun {
			return
		}
		// Resources first, then the tree. The branch is deliberately kept: T3's
		// own removal leaves it alone, and a deleted thread must never be able
		// to destroy commits.
		if !worktree.Hibernated {
			if err := manager.ReleaseResources(worktree.Project, worktree.Name); err != nil {
				w.logReleaseError("release", worktree, err)
			}
		}
		if err := manager.RemoveTree(worktree.Project, worktree.Name); err != nil {
			w.logf("could not remove %s: %v", worktree.Key(), err)
		}
		t3.RemoveMarker(worktree.Path)
	}
}

// logReleaseError tells a worktree that could not be released from one that was
// released but for its remote database.
func (w *Watcher) logReleaseError(verb string, worktree Worktree, err error) {
	var dropErr *workspace.DatabaseDropError
	if errors.As(err, &dropErr) {
		w.logf("%v — `conductor wt gc` tries again", dropErr)
		return
	}
	w.logf("could not %s %s: %v", verb, worktree.Key(), err)
}

// wakeFailure logs why a worktree could not be woken, once per distinct reason.
func (w *Watcher) wakeFailure(key, reason string) {
	if w.wakeFailed == nil {
		w.wakeFailed = make(map[string]string)
	}
	if w.wakeFailed[key] == reason {
		return
	}
	w.wakeFailed[key] = reason
	w.logf("could not wake %s: %s", key, reason)
}

// rebind stores the current thread set for a worktree, in conductor's state and
// in the worktree's own marker file.
func (w *Watcher) rebind(worktree Worktree, threads []string) {
	if sameStrings(worktree.KnownThreads, threads) {
		return
	}
	if w.DryRun {
		return
	}
	if err := w.store.SetWorktreeThreads(worktree.Project, worktree.Name, threads); err != nil {
		w.logf("could not record threads for %s: %v", worktree.Key(), err)
	}
	if len(threads) > 0 {
		_ = t3.WriteMarker(worktree.Path, threads)
	}
}

// collect turns conductor's state into the watcher's view of it.
func collect(cfg *config.Config) []Worktree {
	if cfg == nil {
		return nil
	}
	canvas := loadCanvasTargets()
	var out []Worktree
	for projectName, project := range cfg.Projects {
		if project == nil {
			continue
		}
		for name, worktree := range project.Worktrees {
			if worktree == nil {
				continue
			}
			threads := worktree.T3Threads
			if len(threads) == 0 && worktree.Path != "" {
				// Fall back to the marker, so a worktree adopted by a version
				// that only wrote the file is still recognised.
				if ids, ok := t3.ReadMarker(worktree.Path); ok {
					threads = ids
				}
			}
			out = append(out, Worktree{
				Project:         projectName,
				Name:            name,
				Branch:          worktree.Branch,
				Path:            worktree.Path,
				Hibernated:      worktree.Hibernated,
				Archived:        worktree.Archived,
				IsRoot:          worktree.IsRoot,
				Provisioning:    worktree.SetupStatus.InProgress() && !worktree.SetupStalled(ready.StaleAfter),
				Missing:         worktree.Path != "" && !isDir(worktree.Path),
				KnownThreads:    threads,
				Ports:           worktree.Ports,
				CanvasKeepAlive: canvas.matches(projectName, name, worktree.Ports),
			})
		}
	}
	return out
}

// goneWorktrees names the hosted worktrees that have lost every thread, before
// the batch cap is applied. Named rather than counted, so a refusal in the log
// says which worktrees it was about.
func goneWorktrees(worktrees []Worktree, snapshot *t3.ShellSnapshot) []string {
	if snapshot == nil || snapshot.Inconsistent {
		return nil
	}
	live, archived := indexThreads(snapshot)
	var out []string
	for _, worktree := range worktrees {
		if worktree.IsRoot || worktree.Archived || worktree.Path == "" || len(worktree.KnownThreads) == 0 {
			continue
		}
		if worktree.Provisioning {
			continue // Held: see Decide.
		}
		key := normalize(worktree.Path)
		if len(live[key]) == 0 && len(archived[key]) == 0 {
			out = append(out, worktree.Key())
		}
	}
	sort.Strings(out)
	return out
}

func sameStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	seen := make(map[string]int, len(a))
	for _, v := range a {
		seen[v]++
	}
	for _, v := range b {
		seen[v]--
		if seen[v] < 0 {
			return false
		}
	}
	return true
}
