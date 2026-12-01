-- Schema v4: weekly deep re-read of the bank's full history window, to catch
-- transactions that banks add late with an old booking date (DESIGN.md §6.1).
ALTER TABLE mappings ADD COLUMN deep_read_at TEXT;         -- last complete deep re-read
ALTER TABLE mappings ADD COLUMN deep_read_attempt_at TEXT; -- last attempt (budget may not allow it)
