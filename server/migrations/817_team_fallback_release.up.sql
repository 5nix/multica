-- Existing attempts have no grant and cannot be replayed after an upgrade.
ALTER TABLE team_task_fallback
    ADD COLUMN release_runtime_id uuid,
    ADD COLUMN release_dispatched_at timestamptz;
