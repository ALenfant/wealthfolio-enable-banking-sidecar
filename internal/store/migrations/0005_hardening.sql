-- Schema v5: pre-production hardening (DESIGN.md §20, readiness review).
-- Separate page estimates for incremental runs and the weekly deep re-read (§6.4).
ALTER TABLE mappings ADD COLUMN deep_pages_needed INTEGER;
-- One-shot user confirmations: import past the duplicate breaker, accept mass deletions.
ALTER TABLE mappings ADD COLUMN override_breaker INTEGER NOT NULL DEFAULT 0;
ALTER TABLE mappings ADD COLUMN override_vanish INTEGER NOT NULL DEFAULT 0;
-- The Wealthfolio account the ledger of a bank account belongs to: a ledger
-- cannot be moved to another account (it would hide its history there).
ALTER TABLE bank_accounts ADD COLUMN ledger_wf_account_id TEXT;
UPDATE bank_accounts SET ledger_wf_account_id =
  (SELECT wf_account_id FROM mappings WHERE mappings.bank_account_id = bank_accounts.id)
WHERE EXISTS (SELECT 1 FROM ledger_entries WHERE ledger_entries.bank_account_id = bank_accounts.id);
