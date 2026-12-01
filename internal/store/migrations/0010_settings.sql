-- Schema v10: settings edited in the web UI (DESIGN.md §4).
-- Each row overrides one built-in default; value is JSON.
CREATE TABLE settings (
  key        TEXT PRIMARY KEY,
  value      TEXT NOT NULL,
  updated_at TEXT NOT NULL
);
-- Enable Banking applications are defined here, with their private key (PEM).
-- Rows from earlier versions have no key until one is added in the UI.
ALTER TABLE eb_apps ADD COLUMN private_key_pem TEXT;
ALTER TABLE eb_apps ADD COLUMN created_at TEXT;
-- Lock passwords of lock-enabled Wealthfolio profiles.
CREATE TABLE wf_profile_passwords (
  profile_name TEXT PRIMARY KEY,
  password     TEXT NOT NULL,
  updated_at   TEXT NOT NULL
);
