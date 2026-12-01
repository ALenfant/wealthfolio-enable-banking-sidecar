-- name: InsertRun :one
INSERT INTO runs (trigger, started_at) VALUES (?, ?) RETURNING id;

-- name: FinishRun :exec
UPDATE runs SET finished_at = ?, status = ?, report_json = ? WHERE id = ?;

-- name: ListRuns :many
SELECT * FROM runs ORDER BY id DESC LIMIT ?;

-- name: EnsureRunLeaseRow :exec
INSERT OR IGNORE INTO run_lease (id) VALUES (1);

-- name: AcquireRunLease :execrows
-- Takes the single-row lease if free or expired (call EnsureRunLeaseRow first).
UPDATE run_lease SET holder = sqlc.arg(holder), expires_at = sqlc.arg(expires_at)
WHERE id = 1 AND (holder IS NULL OR expires_at IS NULL OR expires_at <= sqlc.arg(now));

-- name: ReleaseRunLease :exec
UPDATE run_lease SET holder = NULL, expires_at = NULL WHERE id = 1 AND holder = ?;

-- name: InsertWebSession :exec
INSERT INTO web_sessions (id, created_at, expires_at) VALUES (?, ?, ?);

-- name: GetWebSession :one
SELECT * FROM web_sessions WHERE id = ? AND expires_at > ?;

-- name: DeleteWebSession :exec
DELETE FROM web_sessions WHERE id = ?;

-- name: DeleteExpiredWebSessions :exec
DELETE FROM web_sessions WHERE expires_at <= ?;

-- name: GetBackoff :one
SELECT * FROM backoffs WHERE bank_account_id = ?;

-- name: UpsertBackoff :exec
INSERT INTO backoffs (bank_account_id, until, reason) VALUES (?, ?, ?)
ON CONFLICT (bank_account_id) DO UPDATE SET until = excluded.until, reason = excluded.reason;

-- name: DeleteBackoff :exec
DELETE FROM backoffs WHERE bank_account_id = ?;

-- name: DeleteRunsBefore :exec
DELETE FROM runs WHERE started_at < ?;

-- name: DeleteOrphanCoverage :exec
DELETE FROM fetch_coverage WHERE run_id NOT IN (SELECT id FROM runs);

-- name: DeleteAPICallsBefore :exec
DELETE FROM api_calls WHERE at < ?;

-- name: DeleteAcknowledgedIssuesBefore :exec
DELETE FROM issues WHERE acknowledged_at IS NOT NULL AND acknowledged_at < ?;

-- name: MarkNotificationSent :execrows
INSERT OR IGNORE INTO notifications_sent (dedupe_key, sent_at) VALUES (?, ?);

-- name: UnmarkNotificationSent :exec
DELETE FROM notifications_sent WHERE dedupe_key = ?;

-- name: DeleteNotificationsBefore :exec
DELETE FROM notifications_sent WHERE sent_at < ?;

-- name: CountIssuesSince :one
SELECT COUNT(*) FROM issues WHERE created_at >= ?;

-- name: RenewRunLease :execrows
UPDATE run_lease SET expires_at = ? WHERE id = 1 AND holder = ?;
