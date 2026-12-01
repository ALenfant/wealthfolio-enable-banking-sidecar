-- Schema v13: the balance gap a change is measured from (accepted_gap), and
-- a new gap seen once, waiting for the next sync to confirm it (pending_gap).
ALTER TABLE mappings ADD COLUMN accepted_gap TEXT;
ALTER TABLE mappings ADD COLUMN pending_gap TEXT;
UPDATE mappings SET accepted_gap = balance_gap;
