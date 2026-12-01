-- Schema v15: the writer's state (wf_activity_state, schema v14) decides
-- whether the user touched an activity; the ledger's own baselines are no
-- longer read.
ALTER TABLE ledger_entries DROP COLUMN wf_updated_at;
ALTER TABLE mappings DROP COLUMN opening_wf_updated_at;
