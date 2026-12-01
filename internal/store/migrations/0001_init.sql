-- Schema v1 (DESIGN.md §14). Timestamps are RFC 3339 UTC text; dates are YYYY-MM-DD.

-- Mirror of the Enable Banking applications in the config (config is authoritative).
CREATE TABLE eb_apps (
  app_id       TEXT PRIMARY KEY,
  owner        TEXT NOT NULL,
  validated_at TEXT,
  last_error   TEXT
);

-- Pending authorisations (OAuth-like state), single use, TTL-bound (§5.4).
CREATE TABLE auth_states (
  state         TEXT PRIMARY KEY,
  app_id        TEXT NOT NULL,
  aspsp_name    TEXT NOT NULL,
  aspsp_country TEXT NOT NULL,
  psu_type      TEXT NOT NULL,
  valid_until   TEXT NOT NULL,
  created_at    TEXT NOT NULL,
  expires_at    TEXT NOT NULL,
  used_at       TEXT
);

CREATE TABLE eb_sessions (
  session_id           TEXT PRIMARY KEY,
  app_id               TEXT NOT NULL,
  aspsp_name           TEXT NOT NULL,
  aspsp_country        TEXT NOT NULL,
  status               TEXT NOT NULL,
  valid_until          TEXT NOT NULL,
  authorized_at        TEXT,
  closed_at            TEXT,
  required_psu_headers TEXT,
  last_checked_at      TEXT,
  last_error           TEXT
);

-- One row per real bank account, keyed by (identification_hash, currency) (§5.1).
CREATE TABLE bank_accounts (
  id                  INTEGER PRIMARY KEY,
  identification_hash TEXT NOT NULL,
  currency            TEXT NOT NULL, -- chosen currency when Enable Banking reports XXX
  display_name        TEXT,
  iban_masked         TEXT,
  cash_account_type   TEXT,
  product             TEXT,
  UNIQUE (identification_hash, currency)
);

-- Joint accounts: one source per (session, account).
CREATE TABLE bank_account_sources (
  bank_account_id INTEGER NOT NULL REFERENCES bank_accounts(id) ON DELETE CASCADE,
  session_id      TEXT NOT NULL REFERENCES eb_sessions(session_id) ON DELETE CASCADE,
  account_uid     TEXT,
  psu_status      TEXT,
  PRIMARY KEY (bank_account_id, session_id)
);

CREATE TABLE mappings (
  bank_account_id   INTEGER PRIMARY KEY REFERENCES bank_accounts(id) ON DELETE CASCADE,
  wf_profile_id     TEXT,
  wf_account_id     TEXT NOT NULL,
  wf_account_type   TEXT NOT NULL CHECK (wf_account_type IN ('CASH', 'CREDIT_CARD')),
  currency          TEXT NOT NULL,
  start_date        TEXT NOT NULL,
  import_pending    INTEGER NOT NULL DEFAULT 1,
  enabled           INTEGER NOT NULL DEFAULT 1,
  checkpoint_date   TEXT,
  backfill_done_at  TEXT,    -- null ⇒ needs backfill (§6.1)
  last_pages_needed INTEGER, -- §6.4 pre-flight estimate
  created_at        TEXT NOT NULL,
  updated_at        TEXT NOT NULL
);

CREATE TABLE ledger_entries (
  id                      INTEGER PRIMARY KEY,
  bank_account_id         INTEGER NOT NULL REFERENCES bank_accounts(id) ON DELETE CASCADE,
  record_id               TEXT NOT NULL, -- §7.1 id that created the entry
  wf_activity_id          TEXT,
  source_record_id        TEXT NOT NULL,
  status                  TEXT NOT NULL CHECK (status IN ('PENDING', 'POSTED', 'VOID')),
  state                   TEXT NOT NULL CHECK (state IN (
                            'written', 'confirmed', 'skipped_by_user', 'deleted_in_wf', 'voided',
                            'invalid', 'conflict', 'write_failed')),
  fingerprint             TEXT NOT NULL,
  tx_date                 TEXT NOT NULL,
  amount                  TEXT NOT NULL,
  direction               TEXT NOT NULL CHECK (direction IN ('CRDT', 'DBIT')),
  counterparty_norm       TEXT,
  first_seen_at           TEXT NOT NULL,
  last_seen_at            TEXT NOT NULL,
  missed_complete_fetches INTEGER NOT NULL DEFAULT 0,
  wf_updated_at           TEXT,          -- updatedAt after our last write; ≠ ⇒ user-edited (§8.3)
  record_json             TEXT NOT NULL, -- latest normalised record, for retries (§6.1.1)
  UNIQUE (bank_account_id, record_id)
);
CREATE INDEX ledger_entries_state ON ledger_entries (bank_account_id, state);
CREATE INDEX ledger_entries_status ON ledger_entries (bank_account_id, status);
CREATE INDEX ledger_entries_wf_activity ON ledger_entries (wf_activity_id);

-- Every bank id paired to an entry (§9.1); many-to-one.
CREATE TABLE ledger_aliases (
  bank_account_id INTEGER NOT NULL,
  record_id       TEXT NOT NULL,
  ledger_entry_id INTEGER NOT NULL REFERENCES ledger_entries(id) ON DELETE CASCADE,
  PRIMARY KEY (bank_account_id, record_id)
);

-- One row per fetch attempt (§6.1).
CREATE TABLE fetch_coverage (
  id              INTEGER PRIMARY KEY,
  bank_account_id INTEGER NOT NULL REFERENCES bank_accounts(id) ON DELETE CASCADE,
  run_id          INTEGER NOT NULL,
  date_from       TEXT NOT NULL,
  date_to         TEXT NOT NULL,
  complete        INTEGER NOT NULL,
  pages           INTEGER NOT NULL,
  attended        INTEGER NOT NULL,
  error           TEXT
);
CREATE INDEX fetch_coverage_account ON fetch_coverage (bank_account_id, id);

-- Rate budget accounting, rolling 24 h (§6.4).
CREATE TABLE api_calls (
  bank_account_id INTEGER NOT NULL,
  at              TEXT NOT NULL,
  kind            TEXT NOT NULL CHECK (kind IN ('transactions', 'balances', 'details')),
  attended        INTEGER NOT NULL
);
CREATE INDEX api_calls_account_at ON api_calls (bank_account_id, at);

CREATE TABLE backoffs (
  bank_account_id INTEGER PRIMARY KEY,
  until           TEXT NOT NULL,
  reason          TEXT NOT NULL
);

CREATE TABLE runs (
  id          INTEGER PRIMARY KEY,
  trigger     TEXT NOT NULL,
  started_at  TEXT NOT NULL,
  finished_at TEXT,
  status      TEXT,
  report_json TEXT
);

CREATE TABLE issues (
  id              INTEGER PRIMARY KEY,
  kind            TEXT NOT NULL,
  bank_account_id INTEGER,
  ledger_entry_id INTEGER,
  detail_json     TEXT,
  created_at      TEXT NOT NULL,
  acknowledged_at TEXT
);
CREATE INDEX issues_open ON issues (acknowledged_at, created_at);

CREATE TABLE notifications_sent (
  dedupe_key TEXT PRIMARY KEY,
  sent_at    TEXT NOT NULL
);

CREATE TABLE web_sessions (
  id         TEXT PRIMARY KEY,
  created_at TEXT NOT NULL,
  expires_at TEXT NOT NULL
);

-- Single-row lease preventing overlapping sync runs (§2).
CREATE TABLE run_lease (
  id         INTEGER PRIMARY KEY CHECK (id = 1),
  holder     TEXT,
  expires_at TEXT
);
