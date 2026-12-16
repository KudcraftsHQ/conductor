// Package t3watch keeps conductor's worktrees in step with T3 Code's threads.
//
// T3 owns the lifecycle: you create a worktree by starting a thread on a new
// branch, and you dispose of one by deleting the last thread bound to it.
// Conductor owns everything around that — ports, databases, tunnels, dev
// servers — and so has to follow along. This package is the following.
//
// The mapping is three states:
//
//	at least one live thread   → active      (provisioned)
//	only archived threads      → hibernated  (resources released, tree kept)
//	no threads at all          → gone        (tree removed, entry dropped)
//
// Archiving is therefore reversible and deleting is not, which matches what T3
// itself does: its server only stops sessions and closes terminals on archive,
// and touches no files.
//
// Inside the active state there is a second, cheaper axis: settling. Marking a
// thread settled is how work is usually finished — far more often than
// archiving — so an active worktree whose every live thread is settled has its
// dev server stopped, and unsettling any of them starts it again. Only the
// server is touched; ports and database stay allocated.
//
// Above both sits the PR hold. Once a worktree's PR is merged or closed its
// work is done whatever its threads say, so its dev server is stopped and kept
// stopped until there is new work: a commit made after the PR closed, a new or
// reopened PR, or `conductor t3 dev restart`. The hold also covers worktrees
// T3 does not host. Stopping a dev server is reversible, so unlike every other
// action here it does not need a thread to justify it.
package t3watch

import (
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/hammashamzah/conductor/internal/t3"
)

// Action is what the watcher decided to do about one worktree.
type Action string

const (
	// ActionNone means the worktree is in the state its threads imply.
	ActionNone Action = "none"
	// ActionHibernate releases ports, database and tunnel, keeping the tree.
	ActionHibernate Action = "hibernate"
	// ActionWake re-provisions a hibernated worktree after a thread came back.
	ActionWake Action = "wake"
	// ActionTeardown removes the tree: its last thread was deleted.
	ActionTeardown Action = "teardown"
)

// DevWant is what a worktree's dev server should be doing.
type DevWant string

const (
	// DevKeep means the decider has no opinion: the worktree is hibernated,
	// being woken or torn down, or settling has not outlasted its debounce.
	DevKeep DevWant = ""
	// DevRun means at least one live thread is unsettled.
	DevRun DevWant = "run"
	// DevStop means every live thread has been settled for the debounce, or
	// the worktree's PR is merged or closed.
	DevStop DevWant = "stop"
)

// FinishedPR is the merged or closed PR on a worktree's branch, with no open
// one beside it.
type FinishedPR struct {
	Number int
	State  string // merged | closed
	// At is when it was merged or closed. Zero when unknown, which never holds.
	At time.Time
}

// Worktree is the watcher's view of one registered worktree.
type Worktree struct {
	Project string
	Name    string
	// Branch is what the dev-server window is keyed by, so it is not
	// interchangeable with Name: the window is project/branch while the entry
	// is registered under a city.
	Branch     string
	Path       string
	Hibernated bool
	Archived   bool
	IsRoot     bool
	// Provisioning is true while another process is provisioning the worktree
	// (setup status creating or running, and not stalled).
	Provisioning bool
	// Missing is true when the worktree's directory is not on disk. T3's
	// storage cleanup prunes idle worktrees' directories while their threads
	// stay live, and recreates one when a turn is sent on such a thread.
	Missing      bool
	KnownThreads []string
	// Ports are the worktree's allocated ports. Nothing but its own supervised
	// server should listen on them, which is how a stray is recognised.
	Ports []int
	// PR is the merged or closed PR on the checked-out branch, or nil when
	// there is none, one is open, or it is not known yet.
	PR *FinishedPR
	// LastCommit is when the branch's own newest commit was made (one origin's
	// default branch lacks), DevRestartedAt when somebody last ran
	// `conductor t3 dev restart` here. Either one after PR.At is new
	// work, and lifts the PR hold.
	LastCommit     time.Time
	DevRestartedAt time.Time
	// DevManuallyStopped is true after `conductor t3 dev stop` until
	// `conductor t3 dev restart` clears it. Prevents the watcher from
	// restarting dev servers on bot/monitoring worktrees that don't need one.
	DevManuallyStopped bool
	// CanvasKeepAlive is true when the worktree is registered as an active
	// kudcanvas target (~/.config/kud-canvas/targets.json). Protected targets
	// are exempt from idle and settle auto-stops while respecting manual stop
	// and finished-PR holds.
	CanvasKeepAlive bool
}

// PRHold says why the worktree's dev server is held stopped, as "PR #12
// merged", or "" when it is not: no finished PR, or new work since it finished.
func (w Worktree) PRHold() string {
	if w.PR == nil || w.PR.At.IsZero() {
		return ""
	}
	if w.LastCommit.After(w.PR.At) || w.DevRestartedAt.After(w.PR.At) {
		return ""
	}
	return fmt.Sprintf("PR #%d %s", w.PR.Number, w.PR.State)
}

// Key identifies a worktree across ticks.
func (w Worktree) Key() string { return w.Project + "/" + w.Name }

// Decision is one worktree's outcome for this tick.
type Decision struct {
	Worktree Worktree
	Action   Action
	// Threads is every thread now bound to the worktree, live and archived,
	// and replaces the stored index. It is recorded even when the action is
	// none, because a deleted thread cannot be traced back to a worktree
	// afterwards — the index has to be current before the deletion happens.
	Threads []string
	Live    int
	Archive int
	// Dev is what the dev server should be doing, independent of Action.
	Dev DevWant
	// DevReason says why, for the log: the PR hold ("PR #12 merged") or the
	// thread rule.
	DevReason string
	// PRHold is the worktree's PR hold, recorded even when Dev is not stop
	// because the worktree is hibernated or being woken.
	PRHold string
	// Unhosted marks a worktree T3 does not host, decided only because of its
	// PR hold. Nothing but its dev server may be touched.
	Unhosted bool
	// LogThread is the one thread that gets the dev log view on a wake, or ""
	// when no live thread is fit to carry it.
	LogThread string
	// Dormant marks a hibernation caused by the directory going missing,
	// rather than by every thread being archived.
	Dormant bool
}

// Clock lets tests drive the debounce without sleeping.
type Clock func() time.Time

// Decider turns snapshots into actions. It holds the only state that spans
// ticks: when each worktree was last seen with no live threads.
type Decider struct {
	// Debounce is how long a worktree must sit with no live threads before it
	// hibernates. Archiving a thread by mistake should cost a click to undo,
	// not a multi-minute database clone.
	Debounce time.Duration
	// MaxTeardowns bounds how many worktrees may be torn down in one tick.
	//
	// Deleting a T3 *project* expands, in its decider, into a thread.delete for
	// every thread it holds. With one project per repository that is every
	// worktree of that repository arriving as a deletion at once. Past this
	// count the watcher does nothing and says so, and the operator decides.
	MaxTeardowns int
	// SettleDebounce is how long every live thread must stay settled before
	// the dev server stops. Settling and unsettling in quick succession should
	// not cost a rebuild.
	SettleDebounce time.Duration
	// DevIdleTimeout stops a worktree's dev server once all of its live
	// unsettled threads (or an unhosted worktree's commits) have been idle
	// this long, with no active running session. Reversible: any new thread
	// activity or `conductor t3 dev restart` starts it again. Zero disables.
	DevIdleTimeout time.Duration
	// TeardownConfirm is how long a worktree must stay threadless before it is
	// torn down. A teardown is the one irreversible action, so a single
	// snapshot is never enough evidence: the worktree has to be seen with no
	// thread at all on at least two passes this far apart, both from consistent
	// snapshots. A thread moving between T3's active and archived lists shows
	// up in neither for an instant; it cannot do that twice, seconds apart.
	TeardownConfirm time.Duration
	// Now defaults to time.Now.
	Now Clock

	zeroLiveSince map[string]time.Time
	settledSince  map[string]time.Time
	goneSince     map[string]time.Time
}

// DefaultTeardownConfirm is TeardownConfirm's default: two watcher polls and
// change.
const DefaultTeardownConfirm = 12 * time.Second

// DefaultDevIdleTimeout is how long an unsettled worktree may sit completely
// idle (no running session, no thread updates, no commits or manual restarts)
// before its dev server is stopped to free RAM/swap.
const DefaultDevIdleTimeout = 2 * time.Hour

// NewDecider returns a Decider with the given debounce and teardown cap.
func NewDecider(debounce time.Duration, maxTeardowns int) *Decider {
	return &Decider{
		Debounce:        debounce,
		MaxTeardowns:    maxTeardowns,
		SettleDebounce:  DefaultSettleDebounce,
		DevIdleTimeout:  DefaultDevIdleTimeout,
		TeardownConfirm: DefaultTeardownConfirm,
		Now:             time.Now,
		zeroLiveSince:   make(map[string]time.Time),
		settledSince:    make(map[string]time.Time),
		goneSince:       make(map[string]time.Time),
	}
}

func (d *Decider) now() time.Time {
	if d.Now != nil {
		return d.Now()
	}
	return time.Now()
}

// Decide returns what to do with each worktree given the current snapshot.
//
// Worktrees T3 does not host are skipped entirely rather than reported as
// having no threads: a tree made under tmux or herdr never had one, and
// treating that as a deletion would destroy every worktree predating T3.
func (d *Decider) Decide(worktrees []Worktree, snapshot *t3.ShellSnapshot) []Decision {
	if d.zeroLiveSince == nil {
		d.zeroLiveSince = make(map[string]time.Time)
	}
	if d.settledSince == nil {
		d.settledSince = make(map[string]time.Time)
	}
	if d.goneSince == nil {
		d.goneSince = make(map[string]time.Time)
	}
	now := d.now()
	live, archived := indexThreads(snapshot)
	unsettled := countUnsettled(snapshot)

	decisions := make([]Decision, 0, len(worktrees))
	teardowns := 0
	for _, worktree := range worktrees {
		if worktree.IsRoot || worktree.Archived || worktree.Path == "" {
			continue
		}
		if len(worktree.KnownThreads) == 0 {
			// Not T3-hosted. Invisible to this watcher, by design — except
			// that a finished PR's or long-idle worktree's dev server is
			// stopped. That is reversible, so it needs no thread to justify it,
			// and it is the only thing a worktree like this can ever get here.
			if !worktree.Hibernated && !worktree.Missing && !worktree.Provisioning {
				if worktree.DevManuallyStopped {
					decisions = append(decisions, Decision{
						Worktree:  worktree,
						Action:    ActionNone,
						Dev:       DevStop,
						DevReason: "dev server was manually stopped",
						Unhosted:  true,
					})
				} else if hold := worktree.PRHold(); hold != "" {
					decisions = append(decisions, Decision{
						Worktree:  worktree,
						Action:    ActionNone,
						Dev:       DevStop,
						DevReason: hold,
						PRHold:    hold,
						Unhosted:  true,
					})
				} else if !worktree.CanvasKeepAlive {
					if reason, ok := d.unhostedIdleReason(worktree, now); ok {
						decisions = append(decisions, Decision{
							Worktree:  worktree,
							Action:    ActionNone,
							Dev:       DevStop,
							DevReason: reason,
							Unhosted:  true,
						})
					}
				}
			}
			continue
		}

		key := normalize(worktree.Path)
		liveIDs := live[key]
		archivedIDs := archived[key]

		decision := Decision{
			Worktree: worktree,
			Action:   ActionNone,
			Threads:  append(append([]string{}, liveIDs...), archivedIDs...),
			Live:     len(liveIDs),
			Archive:  len(archivedIDs),
			PRHold:   worktree.PRHold(),
		}

		if len(liveIDs) > 0 || len(archivedIDs) > 0 {
			// Any thread at all, live or archived, holds the tree.
			delete(d.goneSince, key)
		}

		if worktree.Missing && (len(liveIDs) > 0 || len(archivedIDs) > 0) {
			// Dormant: threads still hold the worktree but its directory is
			// gone. It must hold no resources, so it is hibernated at once,
			// and it is never woken until the directory comes back — T3
			// recreates it when somebody sends a turn on one of its threads,
			// and the next pass then wakes it the ordinary way.
			delete(d.zeroLiveSince, key)
			delete(d.settledSince, key)
			if !worktree.Hibernated && !worktree.Provisioning {
				decision.Action = ActionHibernate
				decision.Dormant = true
			}
			decisions = append(decisions, decision)
			continue
		}

		switch {
		case len(liveIDs) == 0 && len(archivedIDs) == 0:
			// Every thread that ever held this worktree is gone from T3
			// altogether, which only happens by deletion — but only a
			// consistent snapshot can say so, and only twice in a row.
			delete(d.zeroLiveSince, key)
			delete(d.settledSince, key)
			if worktree.Provisioning {
				// A worktree still being set up is never gone: whatever
				// launched it is holding it, even if T3 has not shown its
				// thread yet. The clock restarts once setup ends.
				delete(d.goneSince, key)
				break
			}
			if snapshot == nil || snapshot.Inconsistent {
				// No evidence either way: neither start nor reset the clock.
				break
			}
			since, seen := d.goneSince[key]
			if !seen {
				d.goneSince[key] = now
				break
			}
			if now.Sub(since) < d.TeardownConfirm {
				break
			}
			decision.Action = ActionTeardown
			teardowns++

		case len(liveIDs) > 0:
			delete(d.zeroLiveSince, key)
			if worktree.Hibernated {
				// Waking provisions the dev server itself.
				delete(d.settledSince, key)
				if worktree.Provisioning {
					// Something else — adopt run by a T3 launch, or a wake
					// by hand — is already provisioning it. A second
					// provision would drop and re-clone the database under
					// the first.
					break
				}
				decision.Action = ActionWake
				decision.LogThread = pickLogThread(snapshot, key)
				break
			}
			if decision.PRHold != "" {
				// Finished work: stop now, whatever the threads say.
				delete(d.settledSince, key)
				decision.Dev, decision.DevReason = DevStop, decision.PRHold
				break
			}
			if worktree.DevManuallyStopped {
				// Explicitly stopped via `conductor t3 dev stop`: stay stopped
				// until `conductor t3 dev restart` clears the marker.
				delete(d.settledSince, key)
				decision.Dev, decision.DevReason = DevStop, "dev server was manually stopped"
				break
			}
			if worktree.CanvasKeepAlive {
				// Registered kudcanvas target: exempt from idle/settle auto-stop.
				delete(d.settledSince, key)
				decision.Dev, decision.DevReason = DevRun, "registered kudcanvas target"
				break
			}
			if reason, ok := d.liveIdleReason(snapshot, key, worktree, unsettled[key], now); ok {
				delete(d.settledSince, key)
				decision.Dev, decision.DevReason = DevStop, reason
				break
			}
			decision.Dev = d.devWant(key, unsettled[key], now)
			switch decision.Dev {
			case DevStop:
				decision.DevReason = "every thread on it is settled"
			case DevRun:
				decision.DevReason = "a thread on it is unsettled"
			}

		default: // Only archived threads remain.
			delete(d.settledSince, key)
			if worktree.Hibernated {
				break // Already asleep.
			}
			if decision.PRHold != "" {
				// Hibernation releases the rest after its debounce; the dev
				// server need not wait for it.
				decision.Dev, decision.DevReason = DevStop, decision.PRHold
			}
			since, seen := d.zeroLiveSince[key]
			if !seen {
				d.zeroLiveSince[key] = now
				break
			}
			if now.Sub(since) >= d.Debounce {
				decision.Action = ActionHibernate
			}
		}

		decisions = append(decisions, decision)
	}

	if d.MaxTeardowns > 0 && teardowns > d.MaxTeardowns {
		// Too many at once to be somebody closing finished work. Downgrade
		// every teardown to none; the count is reported by the caller.
		for i := range decisions {
			if decisions[i].Action == ActionTeardown {
				decisions[i].Action = ActionNone
			}
		}
	}

	return decisions
}

// devWant decides a live worktree's dev server. Starting is immediate — someone
// is about to use it — while stopping waits out SettleDebounce.
func (d *Decider) devWant(key string, unsettled int, now time.Time) DevWant {
	if unsettled > 0 {
		delete(d.settledSince, key)
		return DevRun
	}
	since, seen := d.settledSince[key]
	if !seen {
		d.settledSince[key] = now
		since = now
	}
	if now.Sub(since) >= d.SettleDebounce {
		return DevStop
	}
	return DevKeep
}

// liveIdleReason reports whether an unsettled worktree has been completely idle
// for at least DevIdleTimeout (no active session, no thread updates, commits,
// or manual dev restarts). Missing UpdatedAt timestamps are treated as active
// so V1 servers and synthetic test fixtures never stop unexpectedly.
func (d *Decider) liveIdleReason(snapshot *t3.ShellSnapshot, key string, wt Worktree, unsettled int, now time.Time) (string, bool) {
	if d.DevIdleTimeout <= 0 || unsettled == 0 || snapshot == nil {
		return "", false
	}
	var latest time.Time
	for _, thread := range snapshot.Threads {
		if thread.Worktree() == "" || thread.Archived() || thread.Settled() {
			continue
		}
		if normalize(thread.Worktree()) != key {
			continue
		}
		if thread.Session != nil && (thread.Session.Status == "running" || thread.Session.Status == "starting") {
			return "", false
		}
		at, err := time.Parse(time.RFC3339Nano, thread.UpdatedAt)
		if err != nil {
			return "", false
		}
		if at.After(latest) {
			latest = at
		}
	}
	if latest.IsZero() {
		return "", false
	}
	if wt.LastCommit.After(latest) {
		latest = wt.LastCommit
	}
	if wt.DevRestartedAt.After(latest) {
		latest = wt.DevRestartedAt
	}
	idle := now.Sub(latest)
	if idle < d.DevIdleTimeout {
		return "", false
	}
	return fmt.Sprintf("idle for %s (no thread activity)", idle.Truncate(time.Minute)), true
}

// unhostedIdleReason reports whether a non-T3-hosted worktree has had no commit
// or manual dev restart within DevIdleTimeout.
func (d *Decider) unhostedIdleReason(wt Worktree, now time.Time) (string, bool) {
	if d.DevIdleTimeout <= 0 || wt.LastCommit.IsZero() {
		return "", false
	}
	latest := wt.LastCommit
	if wt.DevRestartedAt.After(latest) {
		latest = wt.DevRestartedAt
	}
	idle := now.Sub(latest)
	if idle < d.DevIdleTimeout {
		return "", false
	}
	return fmt.Sprintf("idle for %s (unhosted worktree)", idle.Truncate(time.Minute)), true
}

// countUnsettled counts, per worktree path, the live threads still in progress.
func countUnsettled(snapshot *t3.ShellSnapshot) map[string]int {
	out := make(map[string]int)
	if snapshot == nil {
		return out
	}
	for _, thread := range snapshot.Threads {
		path := thread.Worktree()
		if path == "" || thread.Archived() || thread.Settled() {
			continue
		}
		out[normalize(path)]++
	}
	return out
}

// Counts is how many threads a worktree currently carries.
type Counts struct {
	Live     int
	Archived int
}

// CountThreads groups a snapshot's threads by worktree path, so a display can
// show what is holding each worktree open without repeating the state machine.
func CountThreads(snapshot *t3.ShellSnapshot) map[string]Counts {
	live, archived := indexThreads(snapshot)
	out := make(map[string]Counts, len(live)+len(archived))
	for path, ids := range live {
		counts := out[path]
		counts.Live = len(ids)
		out[path] = counts
	}
	for path, ids := range archived {
		counts := out[path]
		counts.Archived = len(ids)
		out[path] = counts
	}
	return out
}

// NormalizePath exposes the path form CountThreads keys by, so callers can look
// up a worktree without guessing at trailing separators.
func NormalizePath(path string) string { return normalize(path) }

// TeardownCount reports how many decisions would remove a tree, so the caller
// can tell a suppressed batch from a quiet tick.
func TeardownCount(decisions []Decision) int {
	n := 0
	for _, decision := range decisions {
		if decision.Action == ActionTeardown {
			n++
		}
	}
	return n
}

// indexThreads groups thread ids by worktree path, split by whether the thread
// is still live. Threads bound to no worktree — the ones working directly in a
// repository checkout — are ignored.
func indexThreads(snapshot *t3.ShellSnapshot) (live, archived map[string][]string) {
	live = make(map[string][]string)
	archived = make(map[string][]string)
	if snapshot == nil {
		return live, archived
	}
	for _, thread := range snapshot.Threads {
		path := thread.Worktree()
		if path == "" {
			continue
		}
		if thread.DeletedAt != nil {
			continue
		}
		key := normalize(path)
		if thread.ArchivedAt != nil {
			archived[key] = append(archived[key], thread.ID)
			continue
		}
		live[key] = append(live[key], thread.ID)
	}
	return live, archived
}

// pickLogThread chooses the thread on a worktree that shows the dev log view.
//
// Only live threads qualify, and never a provider-run subagent: those live
// inside their parent's view, and one worktree can carry dozens of them. Among
// the rest a thread a person started (from the web or mobile client) beats one
// an agent or the server started, and then the most recently updated wins.
func pickLogThread(snapshot *t3.ShellSnapshot, key string) string {
	if snapshot == nil {
		return ""
	}
	var best *t3.Thread
	var bestAt time.Time
	for i := range snapshot.Threads {
		thread := &snapshot.Threads[i]
		if thread.Archived() || thread.ProviderSubagent || thread.Worktree() == "" {
			continue
		}
		if normalize(thread.Worktree()) != key {
			continue
		}
		at, _ := time.Parse(time.RFC3339Nano, thread.UpdatedAt)
		if best == nil {
			best, bestAt = thread, at
			continue
		}
		if userCreated(*thread) != userCreated(*best) {
			if userCreated(*thread) {
				best, bestAt = thread, at
			}
			continue
		}
		if at.After(bestAt) {
			best, bestAt = thread, at
		}
	}
	if best == nil {
		return ""
	}
	return best.ID
}

// userCreated reports whether a person started the thread. V1 threads carry no
// creation source, so they count as a person's.
func userCreated(thread t3.Thread) bool {
	switch thread.CreationSource {
	case "", "web", "mobile":
		return true
	}
	return false
}

func normalize(path string) string {
	return strings.TrimRight(filepath.Clean(path), string(filepath.Separator))
}
