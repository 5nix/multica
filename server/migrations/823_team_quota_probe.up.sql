-- One bounded snapshot per registered runtime. Never persist bearer tokens,
-- account details, native machine reports or history in this table.
CREATE TABLE IF NOT EXISTS team_quota_probe (
    workspace_id uuid NOT NULL,
    runtime_id uuid NOT NULL,
    owner_id uuid NOT NULL,
    generation bigint NOT NULL CHECK (generation > 0),
    binding_hash bytea NOT NULL CHECK (octet_length(binding_hash) = 32),
    samples jsonb NOT NULL CHECK (jsonb_typeof(samples) = 'array' AND jsonb_array_length(samples) <= 165),
    PRIMARY KEY (workspace_id, runtime_id)
);
