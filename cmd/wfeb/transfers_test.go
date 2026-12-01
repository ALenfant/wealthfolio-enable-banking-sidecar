package main

import (
	"bytes"
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/store"
	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/store/db"
)

func TestTransfersCommandListsPairsReadOnly(t *testing.T) {
	env, dir := testEnv(t)
	dataDir := filepath.Join(dir, "data")
	var out, errb bytes.Buffer
	if code := run(context.Background(), []string{"transfers"}, env, &out, &errb); code != exitOK || !strings.Contains(out.String(), "No transfers found") {
		t.Fatalf("no database: exit %d, out %q, err %q", code, out.String(), errb.String())
	}

	ctx := context.Background()
	st, err := store.Open(ctx, dataDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		`INSERT INTO bank_accounts (id, identification_hash, currency, display_name) VALUES (1, 'h1', 'EUR', 'Main · …1111'), (2, 'h2', 'EUR', 'Joint · …2222')`,
		`INSERT INTO mappings (bank_account_id, wf_profile_id, wf_account_id, wf_account_type, currency, start_date, enabled, created_at, updated_at) VALUES
		 (1, 'p1', 'a-1', 'CASH', 'EUR', '2026-01-01', 1, 't', 't'), (2, 'p1', 'a-2', 'CASH', 'EUR', '2026-01-01', 1, 't', 't')`,
	} {
		if _, err := st.DB.ExecContext(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}
	add := func(acct int64, rec, dir, desc string) {
		if _, err := st.Q.InsertLedgerEntry(ctx, db.InsertLedgerEntryParams{BankAccountID: acct, RecordID: rec, WfActivityID: store.Str("wf-" + rec),
			SourceRecordID: rec, Status: "POSTED", State: "written", Fingerprint: "f", TxDate: "2026-03-02", Amount: "40", Direction: dir,
			FirstSeenAt: "2026-03-03T00:00:00Z", LastSeenAt: "t", RecordJson: `{"remittance":["` + desc + `"]}`}); err != nil {
			t.Fatal(err)
		}
	}
	add(1, "o", "DBIT", "VIR to joint")
	add(2, "i", "CRDT", "VIREMENT from main")
	add(1, "fee", "DBIT", "MONTHLY FEE")
	st.Close()

	out.Reset()
	if code := run(context.Background(), []string{"transfers"}, env, &out, &errb); code != exitOK {
		t.Fatalf("exit %d: %s", code, errb.String())
	}
	got := out.String()
	if !strings.Contains(got, "2026-03-02") || !strings.Contains(got, "Main · …1111 → Joint · …2222") || !strings.Contains(got, "40 EUR") ||
		!strings.Contains(got, "1 transfer") || strings.Contains(got, "FEE") {
		t.Fatalf("output:\n%s", got)
	}

	// Stored transfer words are used.
	st, _ = store.Open(ctx, dataDir)
	_ = st.Q.SetSetting(ctx, db.SetSettingParams{Key: "transfers.keywords", Value: `["TFR"]`, UpdatedAt: "t"})
	st.Close()
	out.Reset()
	run(context.Background(), []string{"transfers"}, env, &out, &errb)
	if !strings.Contains(out.String(), "No transfers found") {
		t.Fatalf("stored words ignored:\n%s", out.String())
	}
}
