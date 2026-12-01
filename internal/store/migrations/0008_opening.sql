-- Schema v8: the opening balance activity created after a first import, and
-- its updatedAt when written (undo keeps it when the user edited it).
ALTER TABLE mappings ADD COLUMN opening_wf_activity_id TEXT;
ALTER TABLE mappings ADD COLUMN opening_wf_updated_at TEXT;
