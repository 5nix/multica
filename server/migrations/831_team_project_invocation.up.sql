-- A later grant authorizes new work, never a dispatch whose access was withdrawn.
ALTER TABLE team_task_fallback
    ADD COLUMN invocation_revoked boolean NOT NULL DEFAULT false;
