package store

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/store/db"
)

func TestAuthStateSingleUseAndExpiry(t *testing.T) {
	ctx := context.Background()
	s, err := OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	q := s.Q
	ins := func(state, expires string) {
		if err := q.InsertAuthState(ctx, db.InsertAuthStateParams{State: state, AppID: "app", AspspName: "Mock ASPSP",
			AspspCountry: "FI", PsuType: "personal", ValidUntil: "2027-05-01T00:00:00Z",
			CreatedAt: "2026-11-17T10:00:00Z", ExpiresAt: expires}); err != nil {
			t.Fatal(err)
		}
	}
	ins("s1", "2026-11-17T11:00:00Z")
	ins("s2", "2026-11-17T10:30:00Z")
	now := Str("2026-11-17T10:45:00Z")

	got, err := q.ConsumeAuthState(ctx, db.ConsumeAuthStateParams{Now: now, State: "s1"})
	if err != nil || got.AppID != "app" {
		t.Fatalf("first consume: %+v, %v", got, err)
	}
	if _, err := q.ConsumeAuthState(ctx, db.ConsumeAuthStateParams{Now: now, State: "s1"}); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("second consume must fail, got %v", err)
	}
	if _, err := q.ConsumeAuthState(ctx, db.ConsumeAuthStateParams{Now: now, State: "s2"}); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("expired state must fail, got %v", err)
	}
	if _, err := q.ConsumeAuthState(ctx, db.ConsumeAuthStateParams{Now: now, State: "unknown"}); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("unknown state must fail, got %v", err)
	}
}

func TestRunLease(t *testing.T) {
	ctx := context.Background()
	s, err := OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	q := s.Q
	if err := q.EnsureRunLeaseRow(ctx); err != nil {
		t.Fatal(err)
	}
	acquire := func(holder, now, exp string) int64 {
		n, err := q.AcquireRunLease(ctx, db.AcquireRunLeaseParams{Holder: Str(holder), ExpiresAt: Str(exp), Now: Str(now)})
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	if acquire("a", "2026-11-17T10:00:00Z", "2026-11-17T10:30:00Z") != 1 {
		t.Fatal("a should get the free lease")
	}
	if acquire("b", "2026-11-17T10:10:00Z", "2026-11-17T10:40:00Z") != 0 {
		t.Fatal("b must not take a live lease")
	}
	if acquire("b", "2026-11-17T10:31:00Z", "2026-11-17T11:00:00Z") != 1 {
		t.Fatal("b should take an expired lease")
	}
	if err := q.ReleaseRunLease(ctx, Str("a")); err != nil { // stale holder: no effect
		t.Fatal(err)
	}
	if acquire("c", "2026-11-17T10:32:00Z", "2026-11-17T11:00:00Z") != 0 {
		t.Fatal("release by a stale holder must not free b's lease")
	}
	if err := q.ReleaseRunLease(ctx, Str("b")); err != nil {
		t.Fatal(err)
	}
	if acquire("c", "2026-11-17T10:33:00Z", "2026-11-17T11:00:00Z") != 1 {
		t.Fatal("c should get the released lease")
	}
}

func TestTxRollback(t *testing.T) {
	ctx := context.Background()
	s, err := OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	boom := errors.New("boom")
	err = s.Tx(ctx, func(q *db.Queries) error {
		if err := q.UpsertEBApp(ctx, db.UpsertEBAppParams{AppID: "x", Owner: "o"}); err != nil {
			return err
		}
		return boom
	})
	if !errors.Is(err, boom) {
		t.Fatal(err)
	}
	apps, _ := s.Q.ListEBApps(ctx)
	if len(apps) != 0 {
		t.Fatal("rollback failed")
	}
}

func TestHousekeep(t *testing.T) {
	ctx := context.Background()
	s, err := OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	now := time.Date(2026, 11, 18, 12, 0, 0, 0, time.UTC)
	exec := func(q string) {
		if _, err := s.DB.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	exec(`INSERT INTO bank_accounts (id, identification_hash, currency) VALUES (1, 'h', 'EUR')`)
	exec(`INSERT INTO runs (id, trigger, started_at) VALUES (1, 'x', '2026-01-01T00:00:00Z'), (2, 'x', '2026-11-17T00:00:00Z')`)
	exec(`INSERT INTO fetch_coverage (bank_account_id, run_id, date_from, date_to, complete, pages, attended) VALUES (1, 1, 'a', 'b', 1, 1, 0)`)
	exec(`INSERT INTO api_calls (bank_account_id, at, kind, attended) VALUES (1, '2026-11-10T00:00:00Z', 'transactions', 0), (1, '2026-11-18T11:00:00Z', 'transactions', 0)`)
	exec(`INSERT INTO web_sessions (id, created_at, expires_at) VALUES ('old', 'x', '2026-11-18T11:00:00Z'), ('live', 'x', '2026-11-18T13:00:00Z')`)
	if err := s.Housekeep(ctx, now); err != nil {
		t.Fatal(err)
	}
	count := func(q string) (n int) {
		_ = s.DB.QueryRowContext(ctx, q).Scan(&n)
		return
	}
	if count(`SELECT COUNT(*) FROM runs`) != 1 || count(`SELECT COUNT(*) FROM fetch_coverage`) != 0 ||
		count(`SELECT COUNT(*) FROM api_calls`) != 1 || count(`SELECT COUNT(*) FROM web_sessions`) != 1 {
		t.Fatal("housekeeping removed the wrong rows")
	}
}
