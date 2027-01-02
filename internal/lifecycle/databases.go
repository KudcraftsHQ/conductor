package lifecycle

// Remote dev databases. A project in remote mode gives every worktree its own
// dev_* database on a shared server, a full copy of the source. Three things
// happen to them here:
//
//   - an idle worktree's database is dropped by Slim, like its node_modules;
//   - it is cloned again by Hydrate when the worktree is used again;
//   - a database whose worktree directory is gone is dropped by the sweep
//     (orphans), and the worktree released if it still held its ports.
//
// Whether a database exists is read from the server, never inferred: one SSH
// call per server lists them all at the start of a pass.

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/hammashamzah/conductor/internal/config"
	"github.com/hammashamzah/conductor/internal/database"
	"github.com/hammashamzah/conductor/internal/ready"
	"github.com/hammashamzah/conductor/internal/workspace"
)

const (
	dbListTimeout = 45 * time.Second
	dbDropTimeout = 2 * time.Minute
	// dbCloneTimeout bounds one restore; the database lock outlives it.
	dbCloneTimeout = 30 * time.Minute
	dbLockTimeout  = dbCloneTimeout + 5*time.Minute
	// orphanGrace leaves a newly registered worktree alone: conductor records
	// the entry first and git creates the directory after.
	orphanGrace = time.Hour
)

// dbServer identifies one server; projects sharing it share one listing.
type dbServer struct{ ssh, devURL string }

type dbListing struct {
	dbs database.RemoteDevDBs
	err error
}

// dbListings is what exists on each server, as of one pass.
type dbListings map[dbServer]dbListing

// remoteDatabase returns a project's database config when its worktrees have
// their databases on a remote server, else nil.
func remoteDatabase(p *config.Project) *config.DatabaseConfig {
	if p == nil || p.Database == nil || p.Database.Mode != config.DatabaseModeRemote ||
		p.Database.SSHHost == "" || p.Database.DevURL == "" {
		return nil
	}
	return p.Database
}

func serverOf(db *config.DatabaseConfig) dbServer { return dbServer{db.SSHHost, db.DevURL} }

// listRemoteDBs asks every remote server once which dev databases it has.
func listRemoteDBs(ctx context.Context, cfg *config.Config) dbListings {
	out := dbListings{}
	if cfg == nil {
		return out
	}
	var servers []dbServer
	for _, p := range cfg.Projects {
		if db := remoteDatabase(p); db != nil {
			if _, seen := out[serverOf(db)]; !seen {
				out[serverOf(db)] = dbListing{}
				servers = append(servers, serverOf(db))
			}
		}
	}
	results := make([]dbListing, len(servers))
	parallel(len(servers), 4, func(i int) {
		lctx, cancel := context.WithTimeout(ctx, dbListTimeout)
		defer cancel()
		results[i].dbs, results[i].err = database.RemoteListDevDBs(lctx, servers[i].ssh, servers[i].devURL)
	})
	for i, s := range servers {
		out[s] = results[i]
	}
	return out
}

// has reports whether the server is known to hold the database.
func (l dbListings) has(db *config.DatabaseConfig, name string) bool {
	return l[serverOf(db)].dbs.Has(name)
}

// errorLines names the projects whose server could not be listed. The host is
// left out: these lines reach notifications and logs.
func (l dbListings) errorLines(cfg *config.Config) []string {
	byServer := map[dbServer][]string{}
	for name, p := range cfg.Projects {
		if db := remoteDatabase(p); db != nil && l[serverOf(db)].err != nil {
			byServer[serverOf(db)] = append(byServer[serverOf(db)], name)
		}
	}
	var out []string
	for s, projects := range byServer {
		sort.Strings(projects)
		out = append(out, fmt.Sprintf("remote databases of %s: %s", strings.Join(projects, ", "), firstLine(l[s].err.Error())))
	}
	sort.Strings(out)
	return out
}

// settingUp reports a worktree some live process is provisioning right now.
func settingUp(w *config.Worktree) bool {
	return w.SetupStatus.InProgress() && !w.SetupStalled(ready.StaleAfter)
}

// dbOwners maps each remote database name to the worktrees ("project/name")
// that are using it. Archived entries own nothing, nor do hibernated ones
// unless they are being woken: their database was dropped, and a wake clones
// a new one. Names are shared across projects because the server is.
type dbOwners map[string][]string

func databaseOwners(cfg *config.Config) dbOwners {
	out := dbOwners{}
	for pname, p := range cfg.Projects {
		if p == nil {
			continue
		}
		for wname, w := range p.Worktrees {
			if w == nil || w.Archived || (w.Hibernated && !settingUp(w)) {
				continue
			}
			for _, n := range worktreeDBNames(pname, p, wname, w) {
				out[n] = append(out[n], pname+"/"+wname)
			}
		}
	}
	return out
}

func (o dbOwners) usedByOther(name, project, worktree string) bool {
	for _, k := range o[database.TruncateDBName(name)] {
		if k != project+"/"+worktree {
			return true
		}
	}
	return false
}

// worktreeDBNames lists the remote databases a worktree may have: the one it
// records, and the one its name gives it (an entry registered while its clone
// failed can record another).
func worktreeDBNames(project string, p *config.Project, name string, w *config.Worktree) []string {
	var out []string
	if strings.HasPrefix(w.DatabaseName, "dev_") {
		out = append(out, database.TruncateDBName(w.DatabaseName))
	}
	if remoteDatabase(p) != nil {
		own := database.TruncateDBName(database.GenerateRemoteDBName(project, name))
		if own != "dev_" && (len(out) == 0 || out[0] != own) {
			out = append(out, own)
		}
	}
	return out
}

// registeredAt finds the conductor entry of a worktree path. A path can be
// registered twice (archived, then adopted again); the live entry wins.
func registeredAt(cfg *config.Config, path string) (project, name string, p *config.Project, w *config.Worktree) {
	if cfg == nil {
		return
	}
	want := realpath(path)
	for pn, pr := range cfg.Projects {
		if pr == nil {
			continue
		}
		for wn, wt := range pr.Worktrees {
			if wt == nil || wt.Path == "" || (w != nil && !w.Archived) || realpath(wt.Path) != want {
				continue
			}
			project, name, p, w = pn, wn, pr, wt
		}
	}
	return
}

// slimmableDB returns the remote database Slim may drop for a worktree, or "":
// its own recorded dev_* database, which exists, and which no other worktree
// uses. Never a root's, and never one being provisioned.
func slimmableDB(listings dbListings, owners dbOwners, project, name string, p *config.Project, w *config.Worktree) string {
	db := remoteDatabase(p)
	if db == nil || w == nil || w.IsRoot || w.Archived || settingUp(w) || !strings.HasPrefix(w.DatabaseName, "dev_") {
		return ""
	}
	if !listings.has(db, w.DatabaseName) || owners.usedByOther(w.DatabaseName, project, name) {
		return ""
	}
	return w.DatabaseName
}

// --- drop (Slim) ---

func dbLockName(top string) string {
	sum := sha1.Sum([]byte(top))
	return "lifecycle-db-" + hex.EncodeToString(sum[:6])
}

// dbDrop is one worktree's database drop in progress.
//
// It is announced in the inventory before the facts are checked for the last
// time. A thread that wakes after that check finds the announcement, waits on
// the lock and then looks at the server, so it never starts on a database that
// is about to go; the same mark recovers a sweep killed between the drop and
// recording it.
type dbDrop struct {
	env     *Env
	path    string
	release func()
	keep    bool // leave the announcement: the outcome is unknown
}

func beginDBDrop(env *Env, path string) (*dbDrop, error) {
	if config.LockHeld(dbLockName(path)) {
		return nil, errors.New("its database is being restored")
	}
	release, err := config.AcquireLock(dbLockName(path), dbLockTimeout)
	if err != nil {
		return nil, err
	}
	now := env.Now().UTC()
	if err := env.UpdateInventory(func(inv *Inventory) error {
		inv.Ensure(path, now).DatabaseDropStartedAt = now
		return nil
	}); err != nil {
		release()
		return nil, err
	}
	return &dbDrop{env: env, path: path, release: release}, nil
}

// run drops the database, after checking the registration once more against
// the current conductor.json, and records it only when the drop succeeded.
func (d *dbDrop) run(ctx context.Context, name string) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	project, wname, p, w := registeredAt(cfg, d.path)
	db := remoteDatabase(p)
	if db == nil || w.IsRoot || w.Archived || settingUp(w) || w.DatabaseName != name || !strings.HasPrefix(name, "dev_") ||
		databaseOwners(cfg).usedByOther(name, project, wname) {
		return fmt.Errorf("database %s: registration changed since the plan", name)
	}
	dctx, cancel := context.WithTimeout(ctx, dbDropTimeout)
	defer cancel()
	ev := Event{Action: ActionDropDB, Path: d.path, Result: "ok", Reason: name}
	if err := database.RemoteDropDatabase(dctx, db.SSHHost, db.DevURL, name); err != nil {
		d.keep = true
		ev.Result, ev.Error = "failed", err.Error()
		_ = d.env.LogEvent(ev)
		return err
	}
	_ = d.env.LogEvent(ev)
	now := d.env.Now().UTC()
	if err := d.env.UpdateInventory(func(inv *Inventory) error {
		en := inv.Ensure(d.path, now)
		en.clearDatabaseMarks()
		en.DatabaseDropped, en.DatabaseDroppedAt = true, now
		return nil
	}); err != nil {
		d.keep = true
		return fmt.Errorf("dropped %s, but could not update the inventory: %w", name, err)
	}
	return nil
}

func (d *dbDrop) end() {
	if d == nil {
		return
	}
	if !d.keep {
		_ = d.env.UpdateInventory(func(inv *Inventory) error {
			if en := inv.Get(d.path); en != nil {
				en.DatabaseDropStartedAt = time.Time{}
			}
			return nil
		})
	}
	d.release()
}

// --- restore (Hydrate) ---

// restoreDatabase clones a slimmed worktree's remote database again, under the
// name it had, and then clears the mark. It returns the database's name when
// it cloned one (or, in a dry run, would).
//
// It does not clone when there is no need: the worktree is hibernated or no
// longer registered (waking or adopting it clones one), or the database is
// already there, made by something else since. Cloning replaces the target, so
// that check is also what keeps newer data safe.
func restoreDatabase(ctx context.Context, env *Env, top string, o HydrateOptions) (string, error) {
	inv, err := env.LoadInventory()
	if err != nil {
		if o.RequireSlimmed {
			return "", err
		}
		return "", nil // a manual install still goes ahead
	}
	if !inv.Get(top).DatabasePending() {
		return "", nil
	}
	if paused, _ := env.Paused(); paused && o.RequireSlimmed && !o.Exec.DryRun {
		return "", ErrPaused
	}

	if !o.Exec.DryRun {
		config.LockHeld(dbLockName(top)) // clears the lock of a dead process
		release, err := config.AcquireLock(dbLockName(top), dbLockTimeout)
		if err != nil {
			return "", err
		}
		defer release()
		if inv, err = env.LoadInventory(); err != nil {
			return "", err
		}
		if !inv.Get(top).DatabasePending() {
			return "", nil
		}
	}
	en := inv.Get(top)
	clearMarks := func(restored bool) error {
		if o.Exec.DryRun {
			return nil
		}
		now := env.Now().UTC()
		return env.UpdateInventory(func(inv *Inventory) error {
			e := inv.Ensure(top, now)
			e.clearDatabaseMarks()
			if restored {
				e.DatabaseRestoredAt = now
				e.LastAction, e.LastActionAt, e.LastError = ActionRestoreDB, now, ""
			}
			return nil
		})
	}

	cfg, err := config.Load()
	if err != nil {
		return "", err
	}
	project, wname, p, w := registeredAt(cfg, top)
	db := remoteDatabase(p)
	if db == nil || w.IsRoot || w.Archived || w.Hibernated || !strings.HasPrefix(w.DatabaseName, "dev_") {
		return "", clearMarks(false)
	}
	name := w.DatabaseName
	fail := func(err error) (string, error) {
		err = fmt.Errorf("restore database %s: %w", name, err)
		if !o.Exec.DryRun {
			_ = env.LogEvent(Event{Action: ActionRestoreDB, Path: top, Result: "failed", Reason: name, Error: err.Error()})
			recordOutcome(env, top, ActionRestoreDB, err.Error(), nil)
		}
		return "", err
	}
	if db.CloneURL == "" {
		return fail(errors.New("the project has no cloneUrl"))
	}
	if databaseOwners(cfg).usedByOther(name, project, wname) {
		return fail(errors.New("another worktree records it"))
	}
	if settingUp(w) {
		return "", clearMarks(false) // setup clones it
	}
	ectx, cancel := context.WithTimeout(ctx, dbListTimeout)
	there, err := database.RemoteDBExists(ectx, db.SSHHost, db.DevURL, name)
	cancel()
	if err != nil {
		return fail(err)
	}
	if there && en.DatabaseCloneStartedAt.IsZero() {
		return "", clearMarks(false)
	}
	if o.Exec.DryRun {
		_ = env.LogEvent(Event{Action: ActionRestoreDB, Path: top, Result: "dry-run", Reason: name})
		return name, nil
	}

	// A clone cut short leaves a partial database behind; this mark tells the
	// next attempt not to take it for a good one.
	start := env.Now()
	if err := env.UpdateInventory(func(inv *Inventory) error {
		inv.Ensure(top, start.UTC()).DatabaseCloneStartedAt = start.UTC()
		return nil
	}); err != nil {
		return fail(err)
	}
	var progress database.ProgressFunc
	if o.Output != nil {
		progress = func(msg string) { _, _ = fmt.Fprintln(o.Output, msg) }
	}
	cctx, cancel := context.WithTimeout(ctx, dbCloneTimeout)
	defer cancel()
	if err := database.RemoteCloneForWorktree(cctx, db.SSHHost, db.CloneURL, db.DevURL, name, db.ExcludeTables, progress); err != nil {
		return fail(err)
	}
	_ = env.LogEvent(Event{Action: ActionRestoreDB, Path: top, Result: "ok",
		Reason: fmt.Sprintf("%s in %s", name, env.Now().Sub(start).Round(time.Second))})
	if err := clearMarks(true); err != nil {
		return name, fmt.Errorf("cloned %s, but could not update the inventory: %w", name, err)
	}
	return name, nil
}

// ForgetDatabaseDrop clears a worktree's dropped-database mark after something
// other than Hydrate has given it a fresh database.
func ForgetDatabaseDrop(path string) error {
	env, err := NewEnv()
	if err != nil {
		return err
	}
	inv, err := env.LoadInventory()
	if err != nil || !inv.Get(path).DatabasePending() {
		return err
	}
	return env.UpdateInventory(func(inv *Inventory) error {
		if en := inv.Get(path); en != nil {
			en.clearDatabaseMarks()
		}
		return nil
	})
}

// --- orphans ---

// Orphan is a registered worktree whose directory is gone while it still holds
// resources nobody will come back for: a remote database, its ports, or both.
// It covers worktrees T3 never hosted (.claude/worktrees and the like), which
// the watcher does not look at.
type Orphan struct {
	Project string `json:"project"`
	Name    string `json:"name"`
	Path    string `json:"path"`
	// Databases exist on the server and belong to no worktree in use.
	Databases []string `json:"databases,omitempty"`
	// Release: the entry is still live, so its ports go too and it is marked
	// hibernated. Otherwise an earlier release left only the database behind.
	Release bool `json:"release,omitempty"`
}

func (o Orphan) String() string {
	what := "drop " + strings.Join(o.Databases, ", ")
	if o.Release {
		what = "release ports, hibernate"
		if len(o.Databases) > 0 {
			what += ", drop " + strings.Join(o.Databases, ", ")
		}
	}
	return fmt.Sprintf("%s/%s (%s): %s", o.Project, o.Name, o.Path, what)
}

// findOrphans lists them, ordered by project and name. Projects whose server
// could not be listed are left for the next pass. only, when not empty, limits
// it to those paths.
func findOrphans(cfg *config.Config, listings dbListings, only []string, now time.Time) []Orphan {
	if cfg == nil {
		return nil
	}
	want := map[string]bool{}
	for _, p := range only {
		want[realpathMissing(p)] = true
	}
	owners := databaseOwners(cfg)
	var out []Orphan
	for pname, p := range cfg.Projects {
		db := remoteDatabase(p)
		if db == nil || listings[serverOf(db)].err != nil || listings[serverOf(db)].dbs == nil {
			continue
		}
		s := ResolveSettings(cfg, pname)
		// Without the repository itself (an unmounted disk) a missing
		// worktree says nothing.
		if !s.Enabled || !isDir(p.Path) {
			continue
		}
		for wname, w := range p.Worktrees {
			if w == nil || w.IsRoot || w.Path == "" || settingUp(w) || keptBy(s, w.Path) != "" {
				continue
			}
			if len(want) > 0 && !want[realpathMissing(w.Path)] {
				continue
			}
			if _, err := os.Stat(w.Path); !errors.Is(err, os.ErrNotExist) {
				continue
			}
			o := Orphan{Project: pname, Name: wname, Path: filepath.Clean(w.Path)}
			for _, n := range worktreeDBNames(pname, p, wname, w) {
				if listings.has(db, n) && !owners.usedByOther(n, pname, wname) {
					o.Databases = append(o.Databases, n)
				}
			}
			if !w.Archived && !w.Hibernated {
				if now.Sub(w.CreatedAt) < orphanGrace {
					continue
				}
				o.Release = strings.HasPrefix(w.DatabaseName, "dev_") || len(o.Databases) > 0
			}
			if o.Release || len(o.Databases) > 0 {
				out = append(out, o)
			}
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Project != out[j].Project {
			return out[i].Project < out[j].Project
		}
		return out[i].Name < out[j].Name
	})
	// Two dead entries can name the same database; drop it once.
	seen := map[string]bool{}
	kept := out[:0]
	for _, o := range out {
		var dbs []string
		for _, n := range o.Databases {
			if !seen[n] {
				seen[n] = true
				dbs = append(dbs, n)
			}
		}
		o.Databases = dbs
		if o.Release || len(dbs) > 0 {
			kept = append(kept, o)
		}
	}
	return kept
}

// releaseOrphan acts on one orphan, after checking it against the current
// conductor.json and disk once more.
func releaseOrphan(ctx context.Context, env *Env, listings dbListings, o Orphan, exec ExecOptions) error {
	if paused, _ := env.Paused(); paused {
		return ErrPaused
	}
	ev := Event{Action: ActionReleaseOrphan, Path: o.Path, Reason: o.String()}
	if exec.DryRun {
		ev.Result = "dry-run"
		_ = env.LogEvent(ev)
		return nil
	}
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	var now *Orphan
	for _, c := range findOrphans(cfg, listings, []string{o.Path}, env.Now()) {
		if c.Project == o.Project && c.Name == o.Name {
			now = &c
			break
		}
	}
	if now == nil || now.Release != o.Release {
		ev.Result, ev.Reason = "skipped", "no longer an orphan: "+o.String()
		_ = env.LogEvent(ev)
		return &SkipError{Reason: "no longer an orphan"}
	}

	if o.Release {
		err = releaseConductor(&ConductorRef{Project: o.Project, Name: o.Name})
	} else {
		db := remoteDatabase(cfg.Projects[o.Project])
		for _, n := range now.Databases {
			dctx, cancel := context.WithTimeout(ctx, dbDropTimeout)
			err = errors.Join(err, database.RemoteDropDatabase(dctx, db.SSHHost, db.DevURL, n))
			cancel()
		}
	}
	ev.Result = "ok"
	errMsg := ""
	if err != nil {
		errMsg = err.Error()
		ev.Result, ev.Error = "failed", errMsg
	}
	_ = env.LogEvent(ev)
	// Remembered only where there is something to remember: a failure (so the
	// next sweep does not announce it again), or an entry already there.
	if inv, lerr := env.LoadInventory(); err != nil || (lerr == nil && inv.Get(o.Path) != nil) {
		recordOutcome(env, o.Path, ActionReleaseOrphan, errMsg, func(en *Entry) { en.clearDatabaseMarks() })
	}
	return err
}

// sweepOrphans runs the orphan half of a sweep. Releases rewrite conductor.json
// and go one at a time; plain drops touch only the server and run four wide.
func sweepOrphans(ctx context.Context, env *Env, sum *SweepSummary, o SweepOptions) {
	cfg, err := config.Load()
	if err != nil {
		sum.Failed = append(sum.Failed, "orphaned databases: "+err.Error())
		return
	}
	// Listed again: retiring and slimming have dropped some since the plan.
	listings := listRemoteDBs(ctx, cfg)
	for _, l := range listings.errorLines(cfg) {
		_ = env.LogEvent(Event{Action: ActionReleaseOrphan, Result: "failed", Error: l})
		sum.Skipped = append(sum.Skipped, l)
	}
	orphans := findOrphans(cfg, listings, o.Pass.Paths, env.Now())
	sum.Pass.Orphans = orphans
	inv, _ := env.LoadInventory()

	errs := make([]error, len(orphans))
	act := func(i int) {
		if ctx.Err() != nil {
			errs[i] = &SkipError{Reason: "interrupted"}
			return
		}
		errs[i] = releaseOrphan(ctx, env, listings, orphans[i], o.Exec)
	}
	var drops []int
	for i, orphan := range orphans {
		if orphan.Release {
			act(i)
		} else {
			drops = append(drops, i)
		}
	}
	parallel(len(drops), 4, func(k int) { act(drops[k]) })

	for i, orphan := range orphans {
		var skip *SkipError
		var dropErr *workspace.DatabaseDropError
		err := errs[i]
		switch {
		case err == nil:
			sum.Orphans = append(sum.Orphans, orphan)
			sum.DatabasesDropped += len(orphan.Databases)
			sum.Lines = append(sum.Lines, "orphan   "+orphan.String())
		case errors.Is(err, ErrPaused):
			sum.Skipped = append(sum.Skipped, "paused mid-sweep; orphan "+orphan.Project+"/"+orphan.Name+" left")
		case errors.As(err, &skip):
			sum.Skipped = append(sum.Skipped, orphan.Path+": "+skip.Reason)
		default:
			if errors.As(err, &dropErr) {
				sum.Lines = append(sum.Lines, fmt.Sprintf("orphan   %s/%s: ports released, hibernated; database left", orphan.Project, orphan.Name))
			}
			line := fmt.Sprintf("%s: %s %s", orphan.Path, ActionReleaseOrphan, firstLine(err.Error()))
			if en := inv.Get(orphan.Path); en != nil && en.LastAction == ActionReleaseOrphan && en.LastError != "" {
				sum.FailedAgain = append(sum.FailedAgain, line)
			} else {
				sum.Failed = append(sum.Failed, line)
			}
		}
	}
}
