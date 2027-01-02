package database

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"os/exec"
	"strings"
	"time"
)

// RemoteCloneForWorktree creates a dev database on the remote server via SSH
// Uses pg_dump | psql executed on the server for fast cloning (no network transfer)
// sshHost: SSH connection string (e.g., "root@192.168.1.1")
// cloneURL: source database connection (used on server, should be localhost)
// devURL: dev database connection base (used on server, should be localhost)
func RemoteCloneForWorktree(ctx context.Context, sshHost, cloneURL, devURL, targetDB string, excludeTables []string, progress ProgressFunc) error {
	if sshHost == "" {
		return fmt.Errorf("sshHost is required for remote mode")
	}

	// Parse devURL to build target connection
	devParsed, err := url.Parse(devURL)
	if err != nil {
		return fmt.Errorf("invalid devUrl: %w", err)
	}

	// Build target URL with the new database name
	targetURL := buildDatabaseURL(devParsed, targetDB)

	// Build admin URL for creating the database
	adminURL := buildAdminURL(devParsed)

	// The target is dropped before it is created, so it must never be the
	// source the clone reads from.
	if src, err := url.Parse(cloneURL); err == nil && strings.TrimPrefix(src.Path, "/") == targetDB {
		return fmt.Errorf("refusing to clone into %s: it is the source database", targetDB)
	}

	if progress != nil {
		progress("Creating database " + targetDB + " via SSH")
	}

	// Step 1: Replace any database left under this name. A dev database is a
	// copy, and an earlier clone that died halfway leaves an empty one behind;
	// a plain CREATE then fails with "already exists" on every retry and the
	// worktree never gets its data. FORCE ends sessions still connected to it.
	dropSQL := fmt.Sprintf(`DROP DATABASE IF EXISTS %q WITH (FORCE)`, targetDB)
	if err := execSSHSQL(ctx, sshHost, adminURL, dropSQL); err != nil {
		return fmt.Errorf("failed to drop existing database: %w", err)
	}

	// Step 2: Create the empty database via SSH
	createSQL := fmt.Sprintf(`CREATE DATABASE %q`, targetDB)
	if err := execSSHSQL(ctx, sshHost, adminURL, createSQL); err != nil {
		return fmt.Errorf("failed to create database: %w", err)
	}

	if progress != nil {
		progress("Cloning data via pg_dump | psql (server-side)")
	}

	// Step 3: Clone data via SSH using pg_dump | psql
	if err := cloneViaSSH(ctx, sshHost, cloneURL, targetURL, excludeTables); err != nil {
		// Cleanup on failure
		dropSQL := fmt.Sprintf(`DROP DATABASE IF EXISTS %q`, targetDB)
		_ = execSSHSQL(ctx, sshHost, adminURL, dropSQL)
		return fmt.Errorf("clone failed: %w", err)
	}

	if progress != nil {
		progress("Remote database created successfully")
	}

	return nil
}

// execSSHSQL executes a SQL command on the remote server via SSH
func execSSHSQL(ctx context.Context, sshHost, dbURL, sql string) error {
	_, err := runSSHPsql(ctx, sshHost, dbURL, sql)
	return err
}

// runSSHPsql runs one SQL statement with psql on the remote server and returns
// its bare output (no headers, no alignment).
func runSSHPsql(ctx context.Context, sshHost, dbURL, sql string) (string, error) {
	psqlCmd := fmt.Sprintf(`psql -X %s -A -t -c %s`, shellQuote(dbURL), shellQuote(sql))

	cmd := exec.CommandContext(ctx, "ssh", sshHost, psqlCmd)

	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr

	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("%w: %s", err, strings.TrimSpace(stderr.String()))
	}

	return strings.TrimSpace(stdout.String()), nil
}

// shellQuote quotes s for a POSIX shell. ssh hands its command to the remote
// user's shell, so anything not single-quoted there is expanded or has its own
// quotes stripped before the program sees it.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// tableDataPattern turns a configured table name into a pg_dump table pattern
// that matches exactly that table.
//
// pg_dump reads these options as patterns and, like psql, folds unquoted
// letters to lower case: FunnelSession matches a table called funnelsession,
// which does not exist, and the data is dumped after all, without an error. So
// a plain name is double-quoted, and qualified with public when it names no
// schema. A name already quoted, or one with a wildcard, is the caller's own
// pattern and passes through.
func tableDataPattern(table string) string {
	table = strings.TrimSpace(table)
	if table == "" || strings.ContainsAny(table, `"*?`) {
		return table
	}
	schema, name := "public", table
	if i := strings.IndexByte(table, '.'); i >= 0 {
		schema, name = table[:i], table[i+1:]
	}
	if schema == "" || name == "" || strings.Contains(name, ".") {
		return table
	}
	if schema != strings.ToLower(schema) || strings.Contains(schema, "-") {
		schema = `"` + schema + `"`
	}
	return schema + `."` + name + `"`
}

// cloneViaSSH clones a database using pg_dump | psql executed on the remote server
func cloneViaSSH(ctx context.Context, sshHost, sourceURL, targetURL string, excludeTables []string) error {
	// Build pg_dump command with exclude options
	// Use pg_dump 17 explicitly to support PostgreSQL 16+ servers
	dumpCmd := fmt.Sprintf(`/usr/lib/postgresql/17/bin/pg_dump %s --no-owner --no-acl`, shellQuote(sourceURL))
	for _, table := range excludeTables {
		if pattern := tableDataPattern(table); pattern != "" {
			dumpCmd += " --exclude-table-data=" + shellQuote(pattern)
		}
	}

	// Build the full command: pg_dump | psql
	fullCmd := fmt.Sprintf(`%s | psql %s -q`, dumpCmd, shellQuote(targetURL))

	cmd := exec.CommandContext(ctx, "ssh", sshHost, fullCmd)

	var stderr bytes.Buffer
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%w: %s", err, stderr.String())
	}

	return nil
}

// grantDevFullAccess grants conductor_dev full access to all objects in a database
//
//nolint:unused // wired up in a follow-up
func grantDevFullAccess(dbURL string) error {
	db, err := sql.Open("postgres", dbURL)
	if err != nil {
		return fmt.Errorf("failed to connect: %w", err)
	}
	defer func() { _ = db.Close() }()

	grants := []string{
		`GRANT ALL PRIVILEGES ON ALL TABLES IN SCHEMA public TO conductor_dev`,
		`GRANT ALL PRIVILEGES ON ALL SEQUENCES IN SCHEMA public TO conductor_dev`,
		`GRANT USAGE, CREATE ON SCHEMA public TO conductor_dev`,
		`ALTER DEFAULT PRIVILEGES IN SCHEMA public GRANT ALL ON TABLES TO conductor_dev`,
		`ALTER DEFAULT PRIVILEGES IN SCHEMA public GRANT ALL ON SEQUENCES TO conductor_dev`,
	}

	for _, grant := range grants {
		if _, err := db.Exec(grant); err != nil {
			// Log but continue - some grants might fail if objects don't exist
			continue
		}
	}

	return nil
}

// createRemoteDatabase creates a database on the remote server
//
//nolint:unused // wired up in a follow-up
func createRemoteDatabase(adminURL, dbName string) error {
	db, err := sql.Open("postgres", adminURL)
	if err != nil {
		return fmt.Errorf("failed to connect: %w", err)
	}
	defer func() { _ = db.Close() }()

	// Check if database already exists
	var exists bool
	err = db.QueryRow(`SELECT EXISTS(SELECT 1 FROM pg_database WHERE datname = $1)`, dbName).Scan(&exists)
	if err != nil {
		return fmt.Errorf("failed to check database existence: %w", err)
	}

	if exists {
		return fmt.Errorf("database %s already exists", dbName)
	}

	// Create the database
	// Note: CREATE DATABASE cannot be parameterized, so we use Sprintf with validation
	if !isValidIdentifier(dbName) {
		return fmt.Errorf("invalid database name: %s", dbName)
	}

	_, err = db.Exec(fmt.Sprintf(`CREATE DATABASE %q`, dbName))
	if err != nil {
		return fmt.Errorf("CREATE DATABASE failed: %w", err)
	}

	return nil
}

// createRemoteDatabaseFromTemplate creates a database as a copy of another (server-side clone)
// This is FAST because all data stays on the server - no network transfer
// Requires the template database to have IS_TEMPLATE = true
//
//nolint:unused // wired up in a follow-up
func createRemoteDatabaseFromTemplate(adminURL, dbName, templateDB string) error {
	db, err := sql.Open("postgres", adminURL)
	if err != nil {
		return fmt.Errorf("failed to connect: %w", err)
	}
	defer func() { _ = db.Close() }()

	// Check if database already exists
	var exists bool
	err = db.QueryRow(`SELECT EXISTS(SELECT 1 FROM pg_database WHERE datname = $1)`, dbName).Scan(&exists)
	if err != nil {
		return fmt.Errorf("failed to check database existence: %w", err)
	}

	if exists {
		return fmt.Errorf("database %s already exists", dbName)
	}

	// Validate identifiers
	if !isValidIdentifier(dbName) {
		return fmt.Errorf("invalid database name: %s", dbName)
	}
	if !isValidIdentifier(templateDB) {
		return fmt.Errorf("invalid template database name: %s", templateDB)
	}

	// Terminate any existing connections to the template database
	// CREATE DATABASE WITH TEMPLATE requires no other connections
	// Note: We can't set CONNECTION LIMIT without being owner, so we just terminate and clone quickly
	_, _ = db.Exec(`
		SELECT pg_terminate_backend(pg_stat_activity.pid)
		FROM pg_stat_activity
		WHERE pg_stat_activity.datname = $1
		AND pid <> pg_backend_pid()
	`, templateDB)

	// Create the database as a copy of the template
	// This copies all data server-side - very fast!
	_, err = db.Exec(fmt.Sprintf(`CREATE DATABASE %q WITH TEMPLATE %q`, dbName, templateDB))
	if err != nil {
		return fmt.Errorf("CREATE DATABASE WITH TEMPLATE failed: %w", err)
	}

	return nil
}

// cloneViaPipe uses pg_dump piped to psql for fast cloning
//
//nolint:unused // wired up in a follow-up
func cloneViaPipe(ctx context.Context, sourceURL, targetURL string, excludeTables []string, progress ProgressFunc) error {
	// Build pg_dump command
	dumpArgs := []string{
		sourceURL,
		"--no-owner",
		"--no-acl",
	}

	// Add exclude table data options
	for _, table := range excludeTables {
		dumpArgs = append(dumpArgs, "--exclude-table-data="+tableDataPattern(table))
	}

	dumpCmd := exec.CommandContext(ctx, "pg_dump", dumpArgs...)

	// Build psql command
	psqlCmd := exec.CommandContext(ctx, "psql", targetURL, "-q")

	// Connect dump stdout to psql stdin
	var errBuf bytes.Buffer
	pipe, err := dumpCmd.StdoutPipe()
	if err != nil {
		return fmt.Errorf("failed to create pipe: %w", err)
	}

	psqlCmd.Stdin = pipe
	psqlCmd.Stderr = &errBuf
	dumpCmd.Stderr = &errBuf

	// Start both commands
	if err := dumpCmd.Start(); err != nil {
		return fmt.Errorf("pg_dump start failed: %w", err)
	}

	if err := psqlCmd.Start(); err != nil {
		_ = dumpCmd.Process.Kill()
		return fmt.Errorf("psql start failed: %w", err)
	}

	// Wait for both to complete
	dumpErr := dumpCmd.Wait()
	psqlErr := psqlCmd.Wait()

	if dumpErr != nil {
		return fmt.Errorf("pg_dump failed: %w\n%s", dumpErr, errBuf.String())
	}

	if psqlErr != nil {
		return fmt.Errorf("psql failed: %w\n%s", psqlErr, errBuf.String())
	}

	return nil
}

// dropAttempts is how often RemoteDropDatabase tries, and dropBackoff how long
// it waits before the second and third try.
const dropAttempts = 3

var dropBackoff = [dropAttempts - 1]time.Duration{time.Second, 3 * time.Second}

// RemoteDropDatabase drops a database on the remote server via SSH. It
// succeeds when the database does not exist, retries what may pass (a dropped
// connection, a session that reconnected), and returns an error only when the
// database may still be there.
func RemoteDropDatabase(ctx context.Context, sshHost, devURL, dbName string) error {
	if sshHost == "" {
		return fmt.Errorf("sshHost is required for remote mode")
	}
	if dbName == "" || strings.ContainsAny(dbName, `"'\`) {
		return fmt.Errorf("invalid database name: %q", dbName)
	}

	devParsed, err := url.Parse(devURL)
	if err != nil {
		return fmt.Errorf("invalid devUrl: %w", err)
	}

	adminURL := buildAdminURL(devParsed)

	for attempt := 1; ; attempt++ {
		err := dropRemoteOnce(ctx, sshHost, adminURL, dbName)
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return fmt.Errorf("drop database %s: %w (last error: %v)", dbName, ctx.Err(), err)
		}
		if attempt == dropAttempts || permanentDropError(err) {
			return fmt.Errorf("drop database %s failed after %d attempt(s): %w", dbName, attempt, err)
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("drop database %s: %w (last error: %v)", dbName, ctx.Err(), err)
		case <-time.After(dropBackoff[attempt-1]):
		}
	}
}

// dropRemoteOnce is one attempt at a drop.
//
// FORCE terminates connections and drops in one statement. Terminating first
// and dropping after leaves a gap a connection pool can reconnect in, so that
// is only the fallback for a server older than PostgreSQL 13, which rejects
// the FORCE option as a syntax error.
func dropRemoteOnce(ctx context.Context, sshHost, adminURL, dbName string) error {
	err := execSSHSQL(ctx, sshHost, adminURL, fmt.Sprintf(`DROP DATABASE IF EXISTS %q WITH (FORCE)`, dbName))
	if err == nil || !strings.Contains(err.Error(), "syntax error") {
		return err
	}
	terminateSQL := fmt.Sprintf(
		`SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE datname = '%s' AND pid <> pg_backend_pid()`, dbName)
	if err := execSSHSQL(ctx, sshHost, adminURL, terminateSQL); err != nil {
		return fmt.Errorf("terminate connections: %w", err)
	}
	return execSSHSQL(ctx, sshHost, adminURL, fmt.Sprintf(`DROP DATABASE IF EXISTS %q`, dbName))
}

// permanentDropError reports an error another attempt cannot fix.
func permanentDropError(err error) bool {
	msg := err.Error()
	for _, s := range []string{
		"must be owner", "permission denied", "password authentication failed",
		"cannot drop a template database", "command not found", "syntax error",
	} {
		if strings.Contains(msg, s) {
			return true
		}
	}
	return false
}

// RemoteDBExists checks if a database exists on the remote server via SSH
func RemoteDBExists(ctx context.Context, sshHost, devURL, dbName string) (bool, error) {
	if sshHost == "" {
		return false, fmt.Errorf("sshHost is required for remote mode")
	}

	devParsed, err := url.Parse(devURL)
	if err != nil {
		return false, fmt.Errorf("invalid devUrl: %w", err)
	}

	// Query to check if database exists
	sql := fmt.Sprintf(`SELECT EXISTS(SELECT 1 FROM pg_database WHERE datname = '%s')`, dbName)
	out, err := runSSHPsql(ctx, sshHost, buildAdminURL(devParsed), sql)
	if err != nil {
		return false, fmt.Errorf("failed to check database: %w", err)
	}
	return out == "t", nil
}

// RemoteDevDBs is the set of dev_* databases that exist on one server.
type RemoteDevDBs map[string]bool

// Has reports whether the server has the database. PostgreSQL silently cuts a
// name to 63 bytes when it creates it, so a longer one is looked up that way.
func (d RemoteDevDBs) Has(dbName string) bool { return d[TruncateDBName(dbName)] }

// TruncateDBName returns the name PostgreSQL stores for dbName.
func TruncateDBName(dbName string) string {
	if len(dbName) > 63 {
		return dbName[:63]
	}
	return dbName
}

// RemoteListDevDBs lists every dev_* database on the remote server with one
// SSH call, for callers that would otherwise ask RemoteDBExists once per
// worktree.
func RemoteListDevDBs(ctx context.Context, sshHost, devURL string) (RemoteDevDBs, error) {
	if sshHost == "" {
		return nil, fmt.Errorf("sshHost is required for remote mode")
	}
	devParsed, err := url.Parse(devURL)
	if err != nil {
		return nil, fmt.Errorf("invalid devUrl: %w", err)
	}
	out, err := runSSHPsql(ctx, sshHost, buildAdminURL(devParsed),
		`SELECT datname FROM pg_database WHERE starts_with(datname::text, 'dev_')`)
	if err != nil {
		return nil, fmt.Errorf("failed to list databases: %w", err)
	}
	dbs := RemoteDevDBs{}
	for _, line := range strings.Split(out, "\n") {
		if name := strings.TrimSpace(line); name != "" {
			dbs[name] = true
		}
	}
	return dbs, nil
}

// buildAdminURL builds an admin URL (connecting to postgres database) from a parsed URL
func buildAdminURL(parsed *url.URL) string {
	u := &url.URL{
		Scheme:   parsed.Scheme,
		User:     parsed.User,
		Host:     parsed.Host,
		Path:     "/postgres",
		RawQuery: parsed.RawQuery,
	}
	// Ensure sslmode is set if not present
	if u.RawQuery == "" {
		u.RawQuery = "sslmode=disable"
	}
	return u.String()
}

// buildDatabaseURL builds a URL with a specific database
func buildDatabaseURL(parsed *url.URL, database string) string {
	u := &url.URL{
		Scheme:   parsed.Scheme,
		User:     parsed.User,
		Host:     parsed.Host,
		Path:     "/" + database,
		RawQuery: parsed.RawQuery,
	}
	// Ensure sslmode is set if not present
	if u.RawQuery == "" {
		u.RawQuery = "sslmode=disable"
	}
	return u.String()
}

// isValidIdentifier checks if a string is a valid PostgreSQL identifier
func isValidIdentifier(s string) bool {
	if s == "" || len(s) > 63 {
		return false
	}
	// Only allow alphanumeric, underscore, and hyphen
	for _, c := range s {
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') && c != '_' && c != '-' {
			return false
		}
	}
	return true
}

// GenerateRemoteDBName generates a database name for remote mode.
// Format: dev_{worktree}, or dev_{project}_root for a root worktree.
//
// Every project's remote dev databases share one server, so these names have to
// be unique across all of them. City names already are — the allocator never
// hands the same city to two projects — but every project's root worktree is
// called "root", so an unqualified dev_root would be a name several projects
// each believe they own. Cloning drops the target first, so the second project
// to provision its root would destroy the first's database. Qualify roots by
// project; leave city names alone so existing databases keep their names.
func GenerateRemoteDBName(projectName, worktreeName string) string {
	safe := sanitizeDBNamePart(worktreeName)

	if safe == "root" {
		if project := sanitizeDBNamePart(projectName); project != "" {
			return "dev_" + project + "_root"
		}
	}

	return "dev_" + safe
}

// sanitizeDBNamePart reduces a name to the lowercase characters that are safe
// unquoted in a database name, mapping hyphens to underscores.
func sanitizeDBNamePart(name string) string {
	safe := strings.Map(func(r rune) rune {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' {
			return r
		}
		if r == '-' {
			return '_'
		}
		return -1
	}, name)

	return strings.ToLower(safe)
}

// RemoteWorktreeDB returns the dev database a worktree owns on the remote
// host: its name, and the URL the worktree's app connects with. Both are fixed
// by the worktree's name, so they can be recorded before the clone runs. A
// failed clone then leaves the worktree pointing at its own (empty) remote
// database, which a retry fills, rather than at a local name nobody clones.
func RemoteWorktreeDB(cfg *DatabaseConfig, projectName, worktreeName string) (string, string) {
	name := GenerateRemoteDBName(projectName, worktreeName)
	return name, BuildRemoteWorktreeURL(cfg.DevURLExternal, cfg.DevURL, name)
}

// BuildRemoteWorktreeURL builds the full connection URL for a remote worktree database
// Uses devURLExternal if provided (for external access), otherwise falls back to devURL
func BuildRemoteWorktreeURL(devURLExternal, devURL, dbName string) string {
	// Prefer external URL for worktree connections
	baseURL := devURLExternal
	if baseURL == "" {
		baseURL = devURL
	}

	parsed, err := url.Parse(baseURL)
	if err != nil {
		// Fallback to simple concatenation
		baseURL = strings.TrimSuffix(baseURL, "/")
		return baseURL + "/" + dbName
	}
	return buildDatabaseURL(parsed, dbName)
}

// GetRemoteAdminURL returns the admin URL (postgres database) from devURL
func GetRemoteAdminURL(devURL string) (string, error) {
	parsed, err := url.Parse(devURL)
	if err != nil {
		return "", fmt.Errorf("invalid devUrl: %w", err)
	}
	return buildAdminURL(parsed), nil
}
