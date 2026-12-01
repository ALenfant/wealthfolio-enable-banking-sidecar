-- Schema v9: the local request budget is gone, so a due weekly re-read always
-- runs; its "needs a Sync now" issues can no longer be resolved.
UPDATE issues SET acknowledged_at = strftime('%Y-%m-%dT%H:%M:%SZ', 'now')
WHERE kind = 'deep_read_due' AND acknowledged_at IS NULL;
