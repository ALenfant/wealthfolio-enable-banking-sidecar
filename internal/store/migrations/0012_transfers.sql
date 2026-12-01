-- Schema v12: when the entry's activity became one side of a linked transfer.
ALTER TABLE ledger_entries ADD COLUMN transfer_linked_at TEXT;
