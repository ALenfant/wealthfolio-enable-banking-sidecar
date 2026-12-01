-- Schema v14: what the sidecar knows about each Wealthfolio activity it may
-- write (DESIGN.md §8.3), and a journal of every write.
--
-- touched_at marks an activity the user changed in Wealthfolio (fields,
-- categories, splits, event tag) or whose state cannot be proven: from then
-- on the sidecar never changes what the user owns. It is never cleared.
CREATE TABLE wf_activity_state (
  activity_id         TEXT PRIMARY KEY,
  profile_id          TEXT,
  baseline_updated_at TEXT,              -- updatedAt after our last proven write or adoption
  baseline_owned_json TEXT,              -- the owned fields at that point
  last_status         TEXT,
  last_status_ours    INTEGER NOT NULL DEFAULT 0, -- last_status was written by us and confirmed
  touched_at          TEXT,
  touched_reason      TEXT,
  deleted_at          TEXT,
  updated_at          TEXT NOT NULL
);

CREATE TRIGGER wf_activity_touched_permanent
BEFORE UPDATE OF touched_at ON wf_activity_state
WHEN OLD.touched_at IS NOT NULL AND (NEW.touched_at IS NULL OR NEW.touched_at <> OLD.touched_at)
BEGIN
  SELECT RAISE(ABORT, 'touched_at is permanent');
END;

-- One row per write, inserted before the request is sent (outcome in_flight)
-- and closed once with its result. A closed row never changes.
CREATE TABLE wf_write_journal (
  id            INTEGER PRIMARY KEY,
  op_id         TEXT NOT NULL UNIQUE,   -- also written into the activity's enableBanking.op
  at            TEXT NOT NULL,
  intent        TEXT NOT NULL,
  activity_ids  TEXT NOT NULL,          -- JSON array of every activity the write affects
  touched       INTEGER NOT NULL DEFAULT 0,
  reasons       TEXT,
  permitted     TEXT NOT NULL,          -- JSON array of the fields the intent may change
  before_json   TEXT,
  extras_json   TEXT,
  request_json  TEXT NOT NULL,
  response_json TEXT,
  after_json    TEXT,
  outcome       TEXT NOT NULL DEFAULT 'in_flight'
                CHECK (outcome IN ('in_flight', 'ok', 'refused', 'failed', 'cas_conflict', 'post_violation')),
  finished_at   TEXT
);

CREATE TRIGGER wf_write_journal_closed
BEFORE UPDATE ON wf_write_journal
WHEN OLD.outcome <> 'in_flight'
BEGIN
  SELECT RAISE(ABORT, 'a closed journal entry never changes');
END;

INSERT OR IGNORE INTO wf_activity_state
  (activity_id, baseline_updated_at, last_status, last_status_ours, touched_at, touched_reason, updated_at)
SELECT wf_activity_id, wf_updated_at, status, CASE WHEN state = 'written' THEN 1 ELSE 0 END,
       kept_at, CASE WHEN kept_at IS NOT NULL THEN 'kept after the user edited it' END,
       strftime('%Y-%m-%dT%H:%M:%SZ', 'now')
FROM ledger_entries WHERE wf_activity_id IS NOT NULL;

INSERT OR IGNORE INTO wf_activity_state
  (activity_id, profile_id, baseline_updated_at, last_status, last_status_ours, updated_at)
SELECT opening_wf_activity_id, wf_profile_id, opening_wf_updated_at, 'POSTED', 1, strftime('%Y-%m-%dT%H:%M:%SZ', 'now')
FROM mappings WHERE opening_wf_activity_id IS NOT NULL;
