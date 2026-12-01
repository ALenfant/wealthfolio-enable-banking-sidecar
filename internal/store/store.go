// Package store owns the sidecar's SQLite database (DESIGN.md §14).
package store

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	_ "modernc.org/sqlite" // pure-Go SQLite driver, registers "sqlite"

	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/store/db"
)

//go:embed migrations/*.sql
var migrationFS embed.FS

// FileName is the database file name inside the data directory.
const FileName = "state.db"

// Store wraps the database handle and the generated queries.
type Store struct {
	DB *sql.DB
	Q  *db.Queries
}

// Open opens (creating if needed) the database in dataDir and applies pending migrations.
func Open(ctx context.Context, dataDir string) (*Store, error) {
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return nil, fmt.Errorf("create data dir: %w", err)
	}
	dbPath := filepath.Join(dataDir, FileName)
	// Create the file with restrictive permissions before SQLite does (§13).
	f, err := os.OpenFile(dbPath, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, fmt.Errorf("create database file: %w", err)
	}
	_ = f.Close()
	return OpenDSN(ctx, dsn(dbPath))
}

// OpenReadOnly opens an existing database without writing to it: nothing is
// created or migrated. A schema older or newer than this binary's is refused.
func OpenReadOnly(ctx context.Context, dataDir string) (*Store, error) {
	dbPath := filepath.Join(dataDir, FileName)
	if _, err := os.Stat(dbPath); err != nil {
		return nil, err
	}
	q := url.Values{}
	q.Add("_pragma", "busy_timeout(5000)")
	q.Set("mode", "ro")
	sqlDB, err := sql.Open("sqlite", "file:"+dbPath+"?"+q.Encode())
	if err != nil {
		return nil, err
	}
	s := &Store{DB: sqlDB, Q: db.New(sqlDB)}
	migrations, err := loadMigrations()
	if err == nil {
		var v int
		if v, err = s.SchemaVersion(ctx); err == nil {
			switch {
			case v < len(migrations):
				err = fmt.Errorf("database schema version %d is older than this binary's (%d): start wfeb serve once to upgrade it", v, len(migrations))
			case v > len(migrations):
				err = fmt.Errorf("database schema version %d is newer than this binary supports (%d); upgrade wfeb", v, len(migrations))
			}
		}
	}
	if err != nil {
		_ = sqlDB.Close()
		return nil, err
	}
	return s, nil
}

// OpenMemory opens a private in-memory database (tests).
func OpenMemory(ctx context.Context) (*Store, error) {
	return OpenDSN(ctx, dsn(":memory:"))
}

func dsn(file string) string {
	q := url.Values{}
	for _, p := range []string{"busy_timeout(5000)", "foreign_keys(1)", "journal_mode(WAL)", "synchronous(NORMAL)"} {
		q.Add("_pragma", p)
	}
	q.Set("_txlock", "immediate")
	return "file:" + file + "?" + q.Encode()
}

// OpenDSN opens a database from a modernc.org/sqlite DSN and migrates it.
func OpenDSN(ctx context.Context, dsn string) (*Store, error) {
	sqlDB, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	// One connection: SQLite has a single writer, and this avoids SQLITE_BUSY
	// between our own goroutines. Throughput needs are tiny.
	sqlDB.SetMaxOpenConns(1)
	if err := sqlDB.PingContext(ctx); err != nil {
		_ = sqlDB.Close()
		return nil, fmt.Errorf("open database: %w", err)
	}
	s := &Store{DB: sqlDB, Q: db.New(sqlDB)}
	if err := s.migrate(ctx); err != nil {
		_ = sqlDB.Close()
		return nil, err
	}
	return s, nil
}

// Close closes the database.
func (s *Store) Close() error { return s.DB.Close() }

type migration struct {
	version int
	name    string
	sql     string
}

func loadMigrations() ([]migration, error) {
	entries, err := fs.ReadDir(migrationFS, "migrations")
	if err != nil {
		return nil, err
	}
	var out []migration
	for _, e := range entries {
		num, _, ok := strings.Cut(e.Name(), "_")
		if !ok || !strings.HasSuffix(e.Name(), ".sql") {
			return nil, fmt.Errorf("bad migration file name %q", e.Name())
		}
		v, err := strconv.Atoi(num)
		if err != nil || v < 1 {
			return nil, fmt.Errorf("bad migration number in %q", e.Name())
		}
		body, err := migrationFS.ReadFile(path.Join("migrations", e.Name()))
		if err != nil {
			return nil, err
		}
		out = append(out, migration{version: v, name: e.Name(), sql: string(body)})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].version < out[j].version })
	for i, m := range out {
		if m.version != i+1 {
			return nil, fmt.Errorf("migrations must be numbered 1..n without gaps; found %s at position %d", m.name, i+1)
		}
	}
	return out, nil
}

// SchemaVersion returns the current PRAGMA user_version.
func (s *Store) SchemaVersion(ctx context.Context) (int, error) {
	var v int
	err := s.DB.QueryRowContext(ctx, "PRAGMA user_version").Scan(&v)
	return v, err
}

// migrate applies forward-only migrations, each in its own transaction, tracked
// by PRAGMA user_version.
func (s *Store) migrate(ctx context.Context) error {
	migrations, err := loadMigrations()
	if err != nil {
		return err
	}
	current, err := s.SchemaVersion(ctx)
	if err != nil {
		return fmt.Errorf("read schema version: %w", err)
	}
	if current > len(migrations) {
		return fmt.Errorf("database schema version %d is newer than this binary supports (%d); upgrade wfeb", current, len(migrations))
	}
	for _, m := range migrations[current:] {
		if err := s.apply(ctx, m); err != nil {
			return fmt.Errorf("migration %s: %w", m.name, err)
		}
	}
	return nil
}

func (s *Store) apply(ctx context.Context, m migration) (err error) {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, tx.Rollback())
		}
	}()
	if _, err = tx.ExecContext(ctx, m.sql); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", m.version)); err != nil {
		return err
	}
	return tx.Commit()
}

// Tx runs fn in a transaction (BEGIN IMMEDIATE), committing if it returns nil.
func (s *Store) Tx(ctx context.Context, fn func(q *db.Queries) error) (err error) {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, tx.Rollback())
		}
	}()
	if err = fn(s.Q.WithTx(tx)); err != nil {
		return err
	}
	return tx.Commit()
}

// Str returns a pointer to s (nullable column helper).
func Str(s string) *string { return &s }

// Housekeep removes expired and old rows: auth states, web sessions, runs
// (and their coverage) older than 180 days, API-call records older than two
// days (the budget window is 24 h) and acknowledged issues older than 180 days.
func (s *Store) Housekeep(ctx context.Context, now time.Time) error {
	ts := func(t time.Time) string { return t.UTC().Format(time.RFC3339) }
	old := now.AddDate(0, 0, -180)
	steps := []func() error{
		func() error { return s.Q.DeleteExpiredAuthStates(ctx, ts(now)) },
		func() error { return s.Q.DeleteExpiredWebSessions(ctx, ts(now)) },
		func() error { return s.Q.DeleteRunsBefore(ctx, ts(old)) },
		func() error { return s.Q.DeleteOrphanCoverage(ctx) },
		func() error { return s.Q.DeleteAPICallsBefore(ctx, ts(now.Add(-48*time.Hour))) },
		func() error { return s.Q.DeleteAcknowledgedIssuesBefore(ctx, &[]string{ts(old)}[0]) },
		func() error { return s.Q.DeleteNotificationsBefore(ctx, ts(old)) },
	}
	for _, step := range steps {
		if err := step(); err != nil {
			return err
		}
	}
	return nil
}

// PruneJournal deletes closed write-journal entries older than cutoff (RFC
// 3339), keeping every unresolved entry and each activity's latest one.
func (s *Store) PruneJournal(ctx context.Context, cutoff string) error {
	_, err := s.DB.ExecContext(ctx, `DELETE FROM wf_write_journal
		WHERE at < ? AND outcome <> 'in_flight'
		  AND id NOT IN (SELECT MAX(j.id) FROM wf_write_journal j, json_each(j.activity_ids) e GROUP BY e.value)`, cutoff)
	return err
}
