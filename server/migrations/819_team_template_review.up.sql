CREATE TABLE IF NOT EXISTS team_template_review (
    workspace_id uuid NOT NULL,
    agent_id uuid NOT NULL,
    version bigint NOT NULL CHECK (version > 0),
    reviewed_by uuid NOT NULL,
    reviewed_at timestamptz NOT NULL,
    fingerprint text NOT NULL CHECK (fingerprint = '' OR fingerprint ~ '^[a-f0-9]{64}$'),
    PRIMARY KEY (workspace_id, agent_id)
);
