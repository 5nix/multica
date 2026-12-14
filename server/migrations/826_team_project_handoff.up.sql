ALTER TABLE team_task_fallback
    ADD COLUMN release_project jsonb,
    ADD COLUMN project_handoff jsonb,
    ADD CONSTRAINT team_task_fallback_handoff_size CHECK (
        project_handoff IS NULL OR
        (jsonb_typeof(project_handoff) = 'object' AND octet_length(project_handoff::text) <= 524288)
    );
