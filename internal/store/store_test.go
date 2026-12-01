package store

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestOpenMigratesAndIsIdempotent(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()

	s, err := Open(ctx, dir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	migrations, _ := loadMigrations()
	latest := len(migrations)
	v, err := s.SchemaVersion(ctx)
	if err != nil || v != latest {
		t.Fatalf("schema version = %d, %v", v, err)
	}
	var mode string
	if err := s.DB.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&mode); err != nil || mode != "wal" {
		t.Fatalf("journal_mode = %q, %v", mode, err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	// Reopening applies nothing new.
	s, err = Open(ctx, dir)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer s.Close()
	if v, _ := s.SchemaVersion(ctx); v != latest {
		t.Fatalf("schema version after reopen = %d", v)
	}

	info, err := os.Stat(filepath.Join(dir, FileName))
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Errorf("database file mode = %o, want 600", perm)
	}
}

func TestRejectsNewerSchema(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	s, err := Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.ExecContext(ctx, "PRAGMA user_version = 99"); err != nil {
		t.Fatal(err)
	}
	s.Close()
	if _, err := Open(ctx, dir); err == nil {
		t.Fatal("expected error for newer schema")
	}
}

func TestConstraints(t *testing.T) {
	ctx := context.Background()
	s, err := OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	mustExec := func(q string, args ...any) {
		t.Helper()
		if _, err := s.DB.ExecContext(ctx, q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	mustExec(`INSERT INTO bank_accounts (identification_hash, currency) VALUES ('h1', 'EUR'), ('h1', 'USD')`)

	// Same hash + currency twice violates the account key (§5.1).
	if _, err := s.DB.ExecContext(ctx, `INSERT INTO bank_accounts (identification_hash, currency) VALUES ('h1', 'EUR')`); err == nil {
		t.Error("expected UNIQUE violation on (identification_hash, currency)")
	}
	// Foreign keys are enforced.
	if _, err := s.DB.ExecContext(ctx, `INSERT INTO mappings (bank_account_id, wf_account_id, wf_account_type, currency, start_date, created_at, updated_at)
		VALUES (999, 'a', 'CASH', 'EUR', '2026-01-01', 'now', 'now')`); err == nil {
		t.Error("expected foreign key violation")
	}
	// Ledger state is constrained.
	if _, err := s.DB.ExecContext(ctx, `INSERT INTO ledger_entries (bank_account_id, record_id, source_record_id, status, state,
		fingerprint, tx_date, amount, direction, first_seen_at, last_seen_at, record_json)
		VALUES (1, 'r', 's', 'POSTED', 'bogus', 'f', '2026-01-01', '1', 'DBIT', 'now', 'now', '{}')`); err == nil {
		t.Error("expected CHECK violation on ledger state")
	}
	// Run lease is a single row.
	mustExec(`INSERT INTO run_lease (id, holder) VALUES (1, 'a')`)
	if _, err := s.DB.ExecContext(ctx, `INSERT INTO run_lease (id, holder) VALUES (2, 'b')`); err == nil {
		t.Error("expected CHECK violation on run_lease id")
	}
}

func TestMigration9ClosesDeepReadDueIssues(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	s, err := Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{"deep_read_due", "balance_gap"} {
		if _, err := s.DB.ExecContext(ctx, `INSERT INTO issues (kind, created_at) VALUES (?, '2026-11-20T00:00:00Z')`, kind); err != nil {
			t.Fatal(err)
		}
	}
	// Back to version 8: undo the later migrations so they apply again.
	for _, stmt := range []string{`ALTER TABLE ledger_entries ADD COLUMN wf_updated_at TEXT`, `ALTER TABLE mappings ADD COLUMN opening_wf_updated_at TEXT`, `DROP TABLE wf_write_journal`, `DROP TABLE wf_activity_state`, `ALTER TABLE mappings DROP COLUMN accepted_gap`, `ALTER TABLE mappings DROP COLUMN pending_gap`, `ALTER TABLE ledger_entries DROP COLUMN transfer_linked_at`, `DROP INDEX eb_apps_owner`, `DROP TABLE settings`, `DROP TABLE wf_profile_passwords`,
		`ALTER TABLE eb_apps DROP COLUMN private_key_pem`, `ALTER TABLE eb_apps DROP COLUMN created_at`, `PRAGMA user_version = 8`} {
		if _, err := s.DB.ExecContext(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}
	s.Close()
	s, err = Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	open := map[string]bool{}
	rows, _ := s.DB.QueryContext(ctx, `SELECT kind FROM issues WHERE acknowledged_at IS NULL`)
	for rows.Next() {
		var k string
		_ = rows.Scan(&k)
		open[k] = true
	}
	rows.Close()
	if open["deep_read_due"] || !open["balance_gap"] {
		t.Fatalf("open issues after migrating: %v", open)
	}
}

func TestOpenReadOnlyNeverMigrates(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	if _, err := OpenReadOnly(ctx, dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing database: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, FileName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("a database was created")
	}
	old := t.TempDir()
	s, err := Open(ctx, old)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.ExecContext(ctx, `PRAGMA user_version = 3`); err != nil {
		t.Fatal(err)
	}
	s.Close()
	if _, err := OpenReadOnly(ctx, old); err == nil || !strings.Contains(err.Error(), "older") {
		t.Fatalf("outdated schema: %v", err)
	}
	s, err = Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	s.Close()
	ro, err := OpenReadOnly(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer ro.Close()
	if _, err := ro.DB.ExecContext(ctx, `INSERT INTO settings (key, value, updated_at) VALUES ('k', '1', 't')`); err == nil {
		t.Fatal("read-only database accepted a write")
	}
}
