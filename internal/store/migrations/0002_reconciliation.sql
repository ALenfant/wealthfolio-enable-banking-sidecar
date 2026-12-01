-- Schema v2: balance reconciliation per mapping (DESIGN.md §10.1).
ALTER TABLE mappings ADD COLUMN balance_sign INTEGER NOT NULL DEFAULT 1;  -- -1: bank reports card debt as positive
ALTER TABLE mappings ADD COLUMN bank_balance TEXT;                        -- signed decimal
ALTER TABLE mappings ADD COLUMN bank_balance_type TEXT;
ALTER TABLE mappings ADD COLUMN bank_balance_date TEXT;
ALTER TABLE mappings ADD COLUMN wf_balance TEXT;
ALTER TABLE mappings ADD COLUMN balance_gap TEXT;                         -- bank − Wealthfolio
ALTER TABLE mappings ADD COLUMN reconciled_at TEXT;
ALTER TABLE mappings ADD COLUMN reconcile_note TEXT;                      -- why reconciliation was unavailable

-- Issues may point at the ledger entry they concern (resolution actions).
CREATE INDEX issues_entry ON issues (ledger_entry_id);
