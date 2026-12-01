-- Schema v6: second readiness review (DESIGN.md §20).
-- Identities a bank account was also returned under (re-authorisation can
-- change identification_hash): new connections reuse the known account.
CREATE TABLE bank_account_aliases (
  identification_hash TEXT NOT NULL,
  currency            TEXT NOT NULL,
  bank_account_id     INTEGER NOT NULL REFERENCES bank_accounts(id) ON DELETE CASCADE,
  PRIMARY KEY (identification_hash, currency)
);
-- Last sync of the account that completed (ok or partial), for /status.
ALTER TABLE mappings ADD COLUMN last_success_at TEXT;
-- A pending row the user kept (edited, then dropped by the bank): no longer
-- voided or used to stretch the fetch window, until the bank lists it again.
ALTER TABLE ledger_entries ADD COLUMN kept_at TEXT;
