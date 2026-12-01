-- name: UpsertMapping :exec
INSERT INTO mappings (bank_account_id, wf_profile_id, wf_account_id, wf_account_type, currency, start_date,
                      import_pending, enabled, created_at, updated_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, sqlc.arg(now), sqlc.arg(now))
ON CONFLICT (bank_account_id) DO UPDATE SET
  wf_profile_id = excluded.wf_profile_id, wf_account_id = excluded.wf_account_id,
  wf_account_type = excluded.wf_account_type, currency = excluded.currency,
  start_date = excluded.start_date, import_pending = excluded.import_pending,
  enabled = excluded.enabled, updated_at = excluded.updated_at;

-- name: GetMapping :one
SELECT * FROM mappings WHERE bank_account_id = ?;

-- name: ListMappings :many
SELECT * FROM mappings ORDER BY wf_profile_id, bank_account_id;

-- name: DeleteMapping :exec
DELETE FROM mappings WHERE bank_account_id = ?;

-- name: SetMappingProgress :exec
UPDATE mappings SET checkpoint_date = ?, backfill_done_at = ?, last_pages_needed = ?, updated_at = ?
WHERE bank_account_id = ?;

-- name: SetReconciliation :exec
UPDATE mappings SET bank_balance = ?, bank_balance_type = ?, bank_balance_date = ?, wf_balance = ?,
  balance_gap = ?, reconciled_at = ?, reconcile_note = ?
WHERE bank_account_id = ?;

-- name: SetBalanceSign :exec
UPDATE mappings SET balance_sign = ? WHERE bank_account_id = ?;

-- name: SetDeepRead :exec
UPDATE mappings SET deep_read_at = ?, deep_read_attempt_at = ? WHERE bank_account_id = ?;

-- name: SetDeepPagesNeeded :exec
UPDATE mappings SET deep_pages_needed = ? WHERE bank_account_id = ?;

-- name: SetOverrideBreaker :exec
UPDATE mappings SET override_breaker = ? WHERE bank_account_id = ?;

-- name: SetOverrideVanish :exec
UPDATE mappings SET override_vanish = ? WHERE bank_account_id = ?;

-- name: ResetMappingProgress :exec
UPDATE mappings SET checkpoint_date = NULL, backfill_done_at = NULL, last_pages_needed = NULL,
  deep_pages_needed = NULL, deep_read_at = NULL, deep_read_attempt_at = NULL, override_breaker = 0,
  override_vanish = 0, bank_balance = NULL, bank_balance_type = NULL, bank_balance_date = NULL,
  wf_balance = NULL, balance_gap = NULL, accepted_gap = NULL, pending_gap = NULL, reconciled_at = NULL, reconcile_note = NULL, last_success_at = NULL,
  history_requested_from = NULL, history_earliest = NULL, history_checked_at = NULL, updated_at = ?
WHERE bank_account_id = ?;

-- name: ClearOpening :exec
UPDATE mappings SET opening_wf_activity_id = NULL WHERE bank_account_id = ?;

-- name: SetLastSuccess :exec
UPDATE mappings SET last_success_at = ? WHERE bank_account_id = ?;

-- name: SetBackfillDone :exec
UPDATE mappings SET backfill_done_at = ?, updated_at = ? WHERE bank_account_id = ?;

-- name: SetHistory :exec
UPDATE mappings SET history_requested_from = ?, history_earliest = ?, history_checked_at = ? WHERE bank_account_id = ?;

-- name: SetOpening :exec
UPDATE mappings SET opening_wf_activity_id = ? WHERE bank_account_id = ?;

-- name: SetGapState :exec
UPDATE mappings SET accepted_gap = ?, pending_gap = ? WHERE bank_account_id = ?;
