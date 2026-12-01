-- name: UpsertEBApp :exec
INSERT INTO eb_apps (app_id, owner) VALUES (?, ?)
ON CONFLICT (app_id) DO UPDATE SET owner = excluded.owner;

-- name: SetEBAppValidation :exec
UPDATE eb_apps SET validated_at = ?, last_error = ?, name = COALESCE(?, name), environment = COALESCE(?, environment) WHERE app_id = ?;

-- name: ListEBApps :many
-- Never selects the private key: use GetEBAppKey.
SELECT app_id, owner, validated_at, last_error, name, environment, created_at,
       private_key_pem IS NOT NULL AS has_key
FROM eb_apps ORDER BY owner;

-- name: InsertEBApp :exec
INSERT INTO eb_apps (app_id, owner, private_key_pem, created_at) VALUES (?, ?, ?, ?);

-- name: GetEBAppKey :one
SELECT private_key_pem FROM eb_apps WHERE app_id = ?;

-- name: SetEBAppKey :exec
UPDATE eb_apps SET private_key_pem = ?, validated_at = NULL, last_error = NULL WHERE app_id = ?;

-- name: DeleteEBApp :exec
DELETE FROM eb_apps WHERE app_id = ?;

-- name: CountActiveSessionsForApp :one
SELECT COUNT(*) FROM eb_sessions WHERE app_id = ? AND status = 'AUTHORIZED';

-- name: InsertAuthState :exec
INSERT INTO auth_states (state, app_id, aspsp_name, aspsp_country, psu_type, valid_until, created_at, expires_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?);

-- name: ConsumeAuthState :one
-- Marks a state as used, only if unused and unexpired; returns it.
UPDATE auth_states SET used_at = sqlc.arg(now)
WHERE state = sqlc.arg(state) AND used_at IS NULL AND expires_at > sqlc.arg(now)
RETURNING *;

-- name: DeleteExpiredAuthStates :exec
DELETE FROM auth_states WHERE expires_at <= ?;

-- name: UpsertSession :exec
INSERT INTO eb_sessions (session_id, app_id, aspsp_name, aspsp_country, status, valid_until, authorized_at)
VALUES (?, ?, ?, ?, ?, ?, ?)
ON CONFLICT (session_id) DO UPDATE SET status = excluded.status, valid_until = excluded.valid_until;

-- name: SetSessionStatus :exec
UPDATE eb_sessions SET status = ?, last_checked_at = ?, last_error = ?, closed_at = ? WHERE session_id = ?;

-- name: GetSession :one
SELECT * FROM eb_sessions WHERE session_id = ?;

-- name: ListSessions :many
SELECT * FROM eb_sessions ORDER BY app_id, aspsp_name, authorized_at DESC;

-- name: UpsertBankAccount :one
INSERT INTO bank_accounts (identification_hash, currency, display_name, iban_masked, cash_account_type, product, identification_hashes)
VALUES (?, ?, ?, ?, ?, ?, ?)
ON CONFLICT (identification_hash, currency) DO UPDATE SET
  display_name = excluded.display_name, iban_masked = excluded.iban_masked,
  cash_account_type = excluded.cash_account_type, product = excluded.product,
  identification_hashes = COALESCE(excluded.identification_hashes, bank_accounts.identification_hashes)
RETURNING id;

-- name: GetBankAccount :one
SELECT * FROM bank_accounts WHERE id = ?;

-- name: ListBankAccounts :many
SELECT * FROM bank_accounts ORDER BY display_name, id;

-- name: UpsertBankAccountSource :exec
INSERT INTO bank_account_sources (bank_account_id, session_id, account_uid, psu_status)
VALUES (?, ?, ?, ?)
ON CONFLICT (bank_account_id, session_id) DO UPDATE SET account_uid = excluded.account_uid, psu_status = excluded.psu_status;

-- name: ListSourcesForAccount :many
-- Healthiest first: authorised sessions with the latest validity.
SELECT s.session_id, s.app_id, s.aspsp_name, s.aspsp_country, s.status, s.valid_until, src.account_uid
FROM bank_account_sources src JOIN eb_sessions s ON s.session_id = src.session_id
WHERE src.bank_account_id = ?
ORDER BY (s.status = 'AUTHORIZED') DESC, s.valid_until DESC;

-- name: SetLedgerAccount :exec
UPDATE bank_accounts SET ledger_wf_account_id = ? WHERE id = ?;

-- name: ListAccountsForSession :many
SELECT bank_account_id FROM bank_account_sources WHERE session_id = ? ORDER BY bank_account_id;

-- name: GetBankAccountByAlias :one
SELECT bank_account_id FROM bank_account_aliases WHERE identification_hash = ? AND currency = ?;

-- name: InsertBankAccountAlias :exec
INSERT INTO bank_account_aliases (identification_hash, currency, bank_account_id) VALUES (?, ?, ?)
ON CONFLICT (identification_hash, currency) DO UPDATE SET bank_account_id = excluded.bank_account_id;

-- name: ListBankAccountsOwningLedger :many
SELECT * FROM bank_accounts WHERE ledger_wf_account_id = ? ORDER BY id;

-- name: ListSourcesOfAccount :many
SELECT * FROM bank_account_sources WHERE bank_account_id = ?;

-- name: DeleteBankAccount :exec
DELETE FROM bank_accounts WHERE id = ?;
