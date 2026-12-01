-- Note: do not mix positional "?" with sqlc.arg() in the middle of a parameter
-- list: sqlc v1.31 mis-numbers the following parameters for SQLite.

-- name: GetLedgerEntryByRecord :one
SELECT * FROM ledger_entries WHERE bank_account_id = ? AND record_id = ?;

-- name: GetLedgerEntryByAlias :one
SELECT e.* FROM ledger_aliases a JOIN ledger_entries e ON e.id = a.ledger_entry_id
WHERE a.bank_account_id = ? AND a.record_id = ?;

-- name: ListLedgerEntries :many
SELECT * FROM ledger_entries WHERE bank_account_id = ? ORDER BY tx_date, id;

-- name: ListUnresolvedEntries :many
SELECT * FROM ledger_entries
WHERE bank_account_id = ? AND state IN ('invalid', 'conflict', 'write_failed')
ORDER BY tx_date, id;

-- name: InsertLedgerEntry :one
INSERT INTO ledger_entries (bank_account_id, record_id, wf_activity_id, source_record_id, status, state,
  fingerprint, tx_date, amount, direction, counterparty_norm, first_seen_at, last_seen_at, record_json)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
RETURNING id;

-- name: UpdateLedgerEntry :exec
UPDATE ledger_entries SET wf_activity_id = ?, status = ?, state = ?, fingerprint = ?, tx_date = ?,
  amount = ?, direction = ?, counterparty_norm = ?, record_json = ?
WHERE id = ?;

-- name: TouchLedgerEntry :exec
UPDATE ledger_entries SET last_seen_at = ?, missed_complete_fetches = 0, kept_at = NULL WHERE id = ?;

-- name: InsertLedgerAlias :exec
INSERT INTO ledger_aliases (bank_account_id, record_id, ledger_entry_id) VALUES (?, ?, ?)
ON CONFLICT (bank_account_id, record_id) DO NOTHING;

-- name: InsertFetchCoverage :one
INSERT INTO fetch_coverage (bank_account_id, run_id, date_from, date_to, complete, pages, attended, error)
VALUES (?, ?, ?, ?, ?, ?, ?, ?)
RETURNING id;

-- name: InsertAPICall :exec
INSERT INTO api_calls (bank_account_id, at, kind, attended) VALUES (?, ?, ?, ?);

-- name: CountUnattendedCallsSince :one
SELECT COUNT(*) FROM api_calls WHERE bank_account_id = ? AND attended = 0 AND at > ?;

-- name: InsertIssue :one
INSERT INTO issues (kind, bank_account_id, ledger_entry_id, detail_json, created_at)
VALUES (?, ?, ?, ?, ?)
RETURNING id;

-- name: ListOpenIssues :many
SELECT * FROM issues WHERE acknowledged_at IS NULL ORDER BY created_at DESC;

-- name: AcknowledgeIssue :exec
UPDATE issues SET acknowledged_at = ? WHERE id = ?;

-- name: ListAliases :many
SELECT record_id, ledger_entry_id FROM ledger_aliases WHERE bank_account_id = ? ORDER BY record_id;

-- name: SetMissedFetches :exec
UPDATE ledger_entries SET missed_complete_fetches = ? WHERE id = ?;

-- name: OldestOpenPendingDate :one
SELECT MIN(tx_date) FROM ledger_entries
WHERE bank_account_id = ? AND status = 'PENDING' AND state IN ('written', 'confirmed') AND kept_at IS NULL;

-- name: GetLedgerEntry :one
SELECT * FROM ledger_entries WHERE id = ?;

-- name: DeleteLedgerEntry :exec
DELETE FROM ledger_entries WHERE id = ?;

-- name: GetIssue :one
SELECT * FROM issues WHERE id = ?;

-- name: AcknowledgeIssuesForEntry :exec
UPDATE issues SET acknowledged_at = ? WHERE ledger_entry_id = ? AND acknowledged_at IS NULL;

-- name: LastCompleteCoverage :one
SELECT CAST(COALESCE(MIN(date_from), '') AS TEXT) AS date_from, CAST(COALESCE(MAX(date_to), '') AS TEXT) AS date_to
FROM fetch_coverage WHERE bank_account_id = ? AND complete = 1;

-- name: OpenIssueExists :one
SELECT EXISTS (SELECT 1 FROM issues WHERE kind = ? AND bank_account_id = ? AND acknowledged_at IS NULL);

-- name: CountLedgerEntries :one
SELECT COUNT(*) FROM ledger_entries WHERE bank_account_id = ?;

-- name: DeleteAccountLedger :exec
DELETE FROM ledger_entries WHERE bank_account_id = ?;

-- name: DeleteAccountAliases :exec
DELETE FROM ledger_aliases WHERE bank_account_id = ?;

-- name: AcknowledgeAccountIssues :exec
UPDATE issues SET acknowledged_at = ? WHERE bank_account_id = ? AND acknowledged_at IS NULL;

-- name: RestoreLedgerEntry :exec
UPDATE ledger_entries SET state = 'written', wf_activity_id = ? WHERE id = ?;

-- name: SetKept :exec
UPDATE ledger_entries SET kept_at = ? WHERE id = ?;

-- name: OpenIssueExistsForEntry :one
SELECT EXISTS (SELECT 1 FROM issues WHERE kind = ? AND ledger_entry_id = ? AND acknowledged_at IS NULL);

-- name: EarliestBookedDate :one
SELECT MIN(tx_date) FROM ledger_entries
WHERE bank_account_id = ? AND status = 'POSTED' AND wf_activity_id IS NOT NULL;

-- name: ListTransferCandidates :many
SELECT l.id, l.bank_account_id, l.wf_activity_id, l.status, l.tx_date, l.amount, l.direction,
       l.first_seen_at, l.transfer_linked_at, l.record_json,
       m.wf_profile_id, m.wf_account_id, m.currency
FROM ledger_entries l JOIN mappings m ON m.bank_account_id = l.bank_account_id
WHERE m.enabled = 1 AND m.wf_account_type = 'CASH'
  AND l.status IN ('POSTED', 'PENDING') AND l.state IN ('written', 'confirmed')
  AND l.wf_activity_id IS NOT NULL AND l.tx_date >= ?
ORDER BY l.tx_date, l.id;

-- name: MarkTransferLinked :exec
UPDATE ledger_entries SET transfer_linked_at = ? WHERE id = ?;

-- name: ProfilesReadTo :many
-- For each Wealthfolio profile, the last day every enabled cash account in it
-- was completely read up to ('' if one never was).
SELECT CAST(COALESCE(m.wf_profile_id, '') AS TEXT) AS profile,
       CAST(MIN(COALESCE((SELECT MAX(f.date_to) FROM fetch_coverage f
                          WHERE f.bank_account_id = m.bank_account_id AND f.complete = 1), '')) AS TEXT) AS read_to
FROM mappings m
WHERE m.enabled = 1 AND m.wf_account_type = 'CASH'
GROUP BY COALESCE(m.wf_profile_id, '');

-- name: ListOpenAccountIssues :many
SELECT * FROM issues WHERE kind = ? AND bank_account_id = ? AND acknowledged_at IS NULL ORDER BY id;

-- name: IssueWithDetailExists :one
-- Whether an issue of this kind and detail was ever raised (open or hidden).
SELECT EXISTS (SELECT 1 FROM issues WHERE kind = ? AND detail_json = ?);
