-- name: GetActivityState :one
SELECT * FROM wf_activity_state WHERE activity_id = ?;

-- name: UpsertActivityBaseline :exec
-- Records a proven baseline; it never touches touched_at.
INSERT INTO wf_activity_state (activity_id, profile_id, baseline_updated_at, baseline_owned_json, last_status, last_status_ours, updated_at)
VALUES (?, ?, ?, ?, ?, ?, ?)
ON CONFLICT (activity_id) DO UPDATE SET profile_id = COALESCE(excluded.profile_id, wf_activity_state.profile_id),
  baseline_updated_at = excluded.baseline_updated_at, baseline_owned_json = excluded.baseline_owned_json,
  last_status = excluded.last_status, last_status_ours = excluded.last_status_ours, updated_at = excluded.updated_at;

-- name: MarkActivityTouched :exec
-- Marks an activity touched; the first mark and its reason are kept.
INSERT INTO wf_activity_state (activity_id, touched_at, touched_reason, updated_at) VALUES (?, ?, ?, ?)
ON CONFLICT (activity_id) DO UPDATE SET touched_at = COALESCE(wf_activity_state.touched_at, excluded.touched_at),
  touched_reason = COALESCE(wf_activity_state.touched_reason, excluded.touched_reason), updated_at = excluded.updated_at;

-- name: MarkActivityDeleted :exec
INSERT INTO wf_activity_state (activity_id, deleted_at, updated_at) VALUES (?, ?, ?)
ON CONFLICT (activity_id) DO UPDATE SET deleted_at = excluded.deleted_at, updated_at = excluded.updated_at;

-- name: InsertJournal :one
INSERT INTO wf_write_journal (op_id, at, intent, activity_ids, touched, reasons, permitted, before_json, extras_json, request_json)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
RETURNING id;

-- name: FinishJournal :execrows
UPDATE wf_write_journal SET outcome = ?, response_json = ?, after_json = ?, finished_at = ?
WHERE id = ? AND outcome = 'in_flight';

-- name: UnresolvedJournalForActivity :one
-- activity_ids is a JSON array of ids, which never contain quotes.
SELECT * FROM wf_write_journal
WHERE outcome = 'in_flight' AND instr(activity_ids, '"' || sqlc.arg(activity_id) || '"') > 0
ORDER BY id DESC LIMIT 1;

-- name: ForgetOurStatus :exec
-- The sidecar no longer knows that the activity's status is its own.
UPDATE wf_activity_state SET last_status_ours = 0, updated_at = ? WHERE activity_id = ?;

-- name: GetJournalByOp :one
SELECT * FROM wf_write_journal WHERE op_id = ?;
