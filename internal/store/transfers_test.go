package store

import (
	"context"
	"testing"

	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/store/db"
)

func TestTransferCandidates(t *testing.T) {
	ctx := context.Background()
	s, err := OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	q := s.Q
	for _, stmt := range []string{
		`INSERT INTO bank_accounts (id, identification_hash, currency) VALUES (1, 'h1', 'EUR'), (2, 'h2', 'EUR'), (3, 'h3', 'EUR'), (4, 'h4', 'EUR')`,
		`INSERT INTO mappings (bank_account_id, wf_profile_id, wf_account_id, wf_account_type, currency, start_date, enabled, created_at, updated_at) VALUES
		 (1, 'p1', 'a-1', 'CASH', 'EUR', '2026-01-01', 1, 't', 't'),
		 (2, 'p1', 'a-2', 'CASH', 'EUR', '2026-01-01', 1, 't', 't'),
		 (3, 'p1', 'a-3', 'CREDIT_CARD', 'EUR', '2026-01-01', 1, 't', 't'),
		 (4, 'p1', 'a-4', 'CASH', 'EUR', '2026-01-01', 0, 't', 't')`,
	} {
		if _, err := s.DB.ExecContext(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}
	add := func(acct int64, rec, status, state, date string) int64 {
		t.Helper()
		id, err := q.InsertLedgerEntry(ctx, db.InsertLedgerEntryParams{BankAccountID: acct, RecordID: rec, WfActivityID: Str("wf-" + rec),
			SourceRecordID: rec, Status: status, State: state, Fingerprint: "f", TxDate: date, Amount: "10", Direction: "DBIT",
			FirstSeenAt: "2026-03-01T00:00:00Z", LastSeenAt: "t", RecordJson: `{"remittance":["VIR x"]}`})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	keep := add(1, "r1", "POSTED", "written", "2026-03-02")
	pend := add(2, "r2", "PENDING", "written", "2026-03-02")
	add(1, "r-old", "POSTED", "confirmed", "2026-02-01") // before from
	add(1, "r-void", "VOID", "voided", "2026-03-02")     // void
	add(2, "r-skip", "POSTED", "skipped_by_user", "2026-03-02")
	add(3, "r-card", "POSTED", "written", "2026-03-02") // credit card
	add(4, "r-off", "POSTED", "written", "2026-03-02")  // disabled mapping

	rows, err := q.ListTransferCandidates(ctx, "2026-03-01")
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 || rows[0].ID != keep || rows[1].ID != pend {
		t.Fatalf("candidates = %+v", rows)
	}
	r := rows[0]
	if r.WfAccountID != "a-1" || r.WfProfileID == nil || *r.WfProfileID != "p1" || r.Currency != "EUR" || r.RecordJson == "" ||
		r.FirstSeenAt == "" || r.TransferLinkedAt != nil {
		t.Fatalf("row = %+v", r)
	}

	if err := q.MarkTransferLinked(ctx, db.MarkTransferLinkedParams{TransferLinkedAt: Str("t9"), ID: keep}); err != nil {
		t.Fatal(err)
	}
	e, err := q.GetLedgerEntry(ctx, keep)
	if err != nil || e.TransferLinkedAt == nil || *e.TransferLinkedAt != "t9" {
		t.Fatalf("after mark: %+v, %v", e, err)
	}
}
