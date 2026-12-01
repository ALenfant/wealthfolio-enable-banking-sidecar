package store

import (
	"context"
	"testing"

	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/store/db"
)

func memStore(t *testing.T) *Store {
	t.Helper()
	s, err := OpenMemory(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

// Once an activity is marked touched, the mark is never cleared or changed:
// not by a later mark, not by a baseline update, not by hand.
func TestTouchedIsPermanent(t *testing.T) {
	ctx := context.Background()
	s := memStore(t)
	q := s.Q
	if err := q.UpsertActivityBaseline(ctx, db.UpsertActivityBaselineParams{ActivityID: "a1", BaselineUpdatedAt: Str("u1"),
		LastStatus: Str("POSTED"), LastStatusOurs: 1, UpdatedAt: "t1"}); err != nil {
		t.Fatal(err)
	}
	if err := q.MarkActivityTouched(ctx, db.MarkActivityTouchedParams{ActivityID: "a1", TouchedAt: Str("t2"), TouchedReason: Str("updated_at"), UpdatedAt: "t2"}); err != nil {
		t.Fatal(err)
	}
	if err := q.MarkActivityTouched(ctx, db.MarkActivityTouchedParams{ActivityID: "a1", TouchedAt: Str("t3"), TouchedReason: Str("content"), UpdatedAt: "t3"}); err != nil {
		t.Fatal(err)
	}
	if err := q.UpsertActivityBaseline(ctx, db.UpsertActivityBaselineParams{ActivityID: "a1", BaselineUpdatedAt: Str("u9"),
		LastStatus: Str("VOID"), LastStatusOurs: 1, UpdatedAt: "t4"}); err != nil {
		t.Fatal(err)
	}
	st, err := q.GetActivityState(ctx, "a1")
	if err != nil || st.TouchedAt == nil || *st.TouchedAt != "t2" || *st.TouchedReason != "updated_at" || *st.BaselineUpdatedAt != "u9" {
		t.Fatalf("state %+v, %v", st, err)
	}
	for _, sql := range []string{`UPDATE wf_activity_state SET touched_at = NULL`, `UPDATE wf_activity_state SET touched_at = 'later'`} {
		if _, err := s.DB.ExecContext(ctx, sql); err == nil {
			t.Errorf("%s: accepted", sql)
		}
	}
	// A first mark on an untouched activity is a plain insert or update.
	if err := q.MarkActivityTouched(ctx, db.MarkActivityTouchedParams{ActivityID: "a2", TouchedAt: Str("t5"), TouchedReason: Str("split"), UpdatedAt: "t5"}); err != nil {
		t.Fatal(err)
	}
	if st, _ := q.GetActivityState(ctx, "a2"); st.TouchedAt == nil || *st.TouchedAt != "t5" {
		t.Fatalf("a2 %+v", st)
	}
}

// A journal entry is written before its write and closed once; a closed
// entry never changes.
func TestJournalEntriesAreClosedOnce(t *testing.T) {
	ctx := context.Background()
	s := memStore(t)
	q := s.Q
	id, err := q.InsertJournal(ctx, db.InsertJournalParams{OpID: "op1", At: "t1", Intent: "book_pending",
		ActivityIds: `["a1","a2"]`, Touched: 0, Permitted: `["status"]`, RequestJson: `{}`})
	if err != nil {
		t.Fatal(err)
	}
	open, err := q.UnresolvedJournalForActivity(ctx, Str("a2"))
	if err != nil || open.ID != id {
		t.Fatalf("unresolved for a2: %+v, %v", open, err)
	}
	if n, err := q.FinishJournal(ctx, db.FinishJournalParams{Outcome: "ok", ResponseJson: Str(`{}`), AfterJson: Str(`{}`), FinishedAt: Str("t2"), ID: id}); err != nil || n != 1 {
		t.Fatalf("finish: %d, %v", n, err)
	}
	if n, err := q.FinishJournal(ctx, db.FinishJournalParams{Outcome: "failed", FinishedAt: Str("t3"), ID: id}); err == nil && n != 0 {
		t.Fatal("a closed entry was finished again")
	}
	if _, err := s.DB.ExecContext(ctx, `UPDATE wf_write_journal SET outcome = 'refused' WHERE id = ?`, id); err == nil {
		t.Fatal("a closed entry was changed")
	}
	if _, err := q.UnresolvedJournalForActivity(ctx, Str("a2")); err == nil {
		t.Fatal("a closed entry is still unresolved")
	}
	if _, err := q.InsertJournal(ctx, db.InsertJournalParams{OpID: "op1", At: "t4", Intent: "x", ActivityIds: `[]`, Permitted: `[]`, RequestJson: `{}`}); err == nil {
		t.Fatal("an operation id was reused")
	}
}

// Pruning keeps unresolved entries and each activity's latest entry.
func TestJournalPruneKeepsWhatMatters(t *testing.T) {
	ctx := context.Background()
	s := memStore(t)
	q := s.Q
	add := func(op, at, ids, outcome string) int64 {
		id, err := q.InsertJournal(ctx, db.InsertJournalParams{OpID: op, At: at, Intent: "x", ActivityIds: ids, Permitted: `[]`, RequestJson: `{}`})
		if err != nil {
			t.Fatal(err)
		}
		if outcome != "in_flight" {
			if _, err := q.FinishJournal(ctx, db.FinishJournalParams{Outcome: outcome, FinishedAt: Str(at), ID: id}); err != nil {
				t.Fatal(err)
			}
		}
		return id
	}
	oldA := add("o1", "2026-01-01", `["a"]`, "ok")
	latestA := add("o2", "2026-01-02", `["a"]`, "ok")
	stuck := add("o3", "2026-01-03", `["b"]`, "in_flight")
	recent := add("o4", "2026-12-01", `["c"]`, "ok")
	if err := s.PruneJournal(ctx, "2026-06-01"); err != nil {
		t.Fatal(err)
	}
	var left []int64
	rows, _ := s.DB.QueryContext(ctx, `SELECT id FROM wf_write_journal ORDER BY id`)
	for rows.Next() {
		var id int64
		_ = rows.Scan(&id)
		left = append(left, id)
	}
	rows.Close()
	if len(left) != 3 || left[0] != latestA || left[1] != stuck || left[2] != recent {
		t.Fatalf("left %v (old %d)", left, oldA)
	}
}

// The migration starts the state from the ledger: baselines, statuses, and
// pending rows kept because the user edited them count as touched.
func TestWriteSafetyBackfill(t *testing.T) {
	ctx := context.Background()
	s := memStore(t)
	for _, sql := range []string{
		// Back to schema v13, which still had the ledger's baselines.
		`ALTER TABLE ledger_entries ADD COLUMN wf_updated_at TEXT`, `ALTER TABLE mappings ADD COLUMN opening_wf_updated_at TEXT`,
		`INSERT INTO bank_accounts (id, identification_hash, currency) VALUES (1, 'h', 'EUR')`,
		`INSERT INTO ledger_entries (bank_account_id, record_id, source_record_id, wf_activity_id, status, state, fingerprint, tx_date, amount, direction, first_seen_at, last_seen_at, wf_updated_at, record_json, kept_at)
		 VALUES (1, 'r1', 's1', 'w1', 'POSTED', 'written', 'f', '2026-01-01', '1', 'DBIT', 't', 't', 'u1', '{}', NULL),
		        (1, 'r2', 's2', 'w2', 'PENDING', 'confirmed', 'f', '2026-01-01', '1', 'DBIT', 't', 't', 'u2', '{}', '2026-02-01T00:00:00Z'),
		        (1, 'r3', 's3', NULL, 'POSTED', 'invalid', 'f', '2026-01-01', '1', 'DBIT', 't', 't', NULL, '{}', NULL)`,
		`DROP TABLE wf_write_journal`, `DROP TABLE wf_activity_state`, `PRAGMA user_version = 13`,
	} {
		if _, err := s.DB.ExecContext(ctx, sql); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	if err := s.migrate(ctx); err != nil {
		t.Fatal(err)
	}
	q := s.Q
	w1, err := q.GetActivityState(ctx, "w1")
	if err != nil || *w1.BaselineUpdatedAt != "u1" || *w1.LastStatus != "POSTED" || w1.LastStatusOurs != 1 || w1.TouchedAt != nil {
		t.Fatalf("w1 %+v, %v", w1, err)
	}
	w2, err := q.GetActivityState(ctx, "w2")
	if err != nil || w2.LastStatusOurs != 0 || w2.TouchedAt == nil || *w2.TouchedAt != "2026-02-01T00:00:00Z" {
		t.Fatalf("w2 %+v, %v", w2, err)
	}
}
