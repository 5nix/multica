-- A dropped or expired observation must not release an existing quota wait.
-- Keep the evidence private to the routed task and out of the agent settings.
ALTER TABLE team_task_fallback
    ADD COLUMN quota_wait jsonb NOT NULL DEFAULT '{}'::jsonb
    CHECK (jsonb_typeof(quota_wait) = 'object');
