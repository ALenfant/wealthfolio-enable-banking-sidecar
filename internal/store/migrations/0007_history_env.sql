-- Schema v7: ideas from the Xavava add-on comparison (DESIGN.md §20).
-- What the bank returned on the first import: the start asked for and the
-- earliest transaction it gave (NULL when it gave none).
ALTER TABLE mappings ADD COLUMN history_requested_from TEXT;
ALTER TABLE mappings ADD COLUMN history_earliest TEXT;
ALTER TABLE mappings ADD COLUMN history_checked_at TEXT;
-- Enable Banking application details from GET /application, for the dashboard.
ALTER TABLE eb_apps ADD COLUMN name TEXT;
ALTER TABLE eb_apps ADD COLUMN environment TEXT;
