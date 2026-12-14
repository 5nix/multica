-- name: GetTeamTemplateReview :one
SELECT * FROM team_template_review WHERE workspace_id = $1 AND agent_id = $2;

-- name: RecordTeamTemplateReview :exec
-- Serialize decisions under the source agent lock. Keep withdrawn versions
-- so that a stale approval cannot replace a later withdrawal.
INSERT INTO team_template_review (workspace_id, agent_id, version, reviewed_by, reviewed_at, fingerprint)
VALUES ($1, $2, 1, $3, clock_timestamp(), $4)
ON CONFLICT (workspace_id, agent_id) DO UPDATE SET
    version = team_template_review.version + 1, reviewed_by = EXCLUDED.reviewed_by,
    reviewed_at = EXCLUDED.reviewed_at, fingerprint = EXCLUDED.fingerprint;
