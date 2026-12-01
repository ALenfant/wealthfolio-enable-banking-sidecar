-- Schema v3: keep every identification hash of a bank account. The primary
-- hash is not unique per account (a card can share its current account's
-- IBAN), so the account key may be extended (DESIGN.md §5.1, §20).
ALTER TABLE bank_accounts ADD COLUMN identification_hashes TEXT; -- JSON array
