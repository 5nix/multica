CREATE TABLE IF NOT EXISTS team_runtime_login (
    workspace_id uuid NOT NULL,
    runtime_id uuid NOT NULL,
    owner_id uuid NOT NULL,
    provider text NOT NULL,
    generation bigint NOT NULL CHECK (generation > 0),
    observed_at timestamptz NOT NULL,
    expired boolean NOT NULL,
    PRIMARY KEY (workspace_id, runtime_id)
);
