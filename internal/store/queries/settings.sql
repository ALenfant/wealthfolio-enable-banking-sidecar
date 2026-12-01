-- name: ListSettings :many
SELECT key, value FROM settings ORDER BY key;

-- name: SetSetting :exec
INSERT INTO settings (key, value, updated_at) VALUES (?, ?, ?)
ON CONFLICT (key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at;

-- name: KeepFirstSetting :one
-- Stores the value unless the key already has one; returns the stored value.
INSERT INTO settings (key, value, updated_at) VALUES (?, ?, ?)
ON CONFLICT (key) DO UPDATE SET key = key
RETURNING value;

-- name: DeleteSetting :exec
DELETE FROM settings WHERE key = ?;

-- name: SetProfilePassword :exec
INSERT INTO wf_profile_passwords (profile_name, password, updated_at) VALUES (?, ?, ?)
ON CONFLICT (profile_name) DO UPDATE SET password = excluded.password, updated_at = excluded.updated_at;

-- name: DeleteProfilePassword :exec
DELETE FROM wf_profile_passwords WHERE profile_name = ?;

-- name: ListProfilePasswordNames :many
SELECT profile_name FROM wf_profile_passwords ORDER BY profile_name;

-- name: ListProfilePasswords :many
SELECT profile_name, password FROM wf_profile_passwords ORDER BY profile_name;
