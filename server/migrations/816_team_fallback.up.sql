CREATE TABLE team_agent_fallback (
    workspace_id uuid NOT NULL,
    agent_id uuid NOT NULL,
    version bigint NOT NULL CHECK (version > 0),
    rows jsonb NOT NULL CHECK (jsonb_typeof(rows) = 'array' AND jsonb_array_length(rows) > 0),
    PRIMARY KEY (workspace_id, agent_id)
);

-- Queue rows carry only a marker. Candidates and their order stay server-side.
CREATE TABLE team_task_fallback (
    task_id uuid PRIMARY KEY,
    workspace_id uuid NOT NULL,
    agent_id uuid NOT NULL,
    owner_id uuid NOT NULL,
    root_task_id uuid NOT NULL,
    version bigint NOT NULL,
    candidates jsonb NOT NULL CHECK (jsonb_typeof(candidates) = 'array'),
    row_index integer NOT NULL CHECK (row_index >= 0 AND row_index < jsonb_array_length(candidates)),
    retries integer NOT NULL CHECK (retries BETWEEN 0 AND 2),
    waiting boolean NOT NULL,
    reason text NOT NULL
);

-- A task keeps its original order, but a removed target or revoked grant is
-- never authorized by the snapshot, even when it points at the current default.
CREATE OR REPLACE FUNCTION team_fallback_authorized(task uuid, agent_key uuid, runtime_key uuid, ready boolean)
RETURNS boolean LANGUAGE sql STABLE AS $$
    SELECT EXISTS (
        SELECT 1 FROM team_task_fallback f
        JOIN agent a ON a.id=f.agent_id AND a.workspace_id=f.workspace_id AND a.owner_id=f.owner_id
        JOIN team_agent_fallback c ON c.workspace_id=f.workspace_id AND c.agent_id=f.agent_id
        JOIN agent_runtime r ON r.id=runtime_key AND r.workspace_id=f.workspace_id
        JOIN member m ON m.workspace_id=f.workspace_id AND m.user_id=f.owner_id
        WHERE f.task_id=task AND f.agent_id=agent_key AND (NOT ready OR (NOT f.waiting AND r.status='online'))
          AND a.archived_at IS NULL AND m.role IN ('owner','admin','member')
          AND c.version >= f.version
          AND c.rows->0->>'runtime_id'=a.runtime_id::text
          AND c.rows->0->>'model'=COALESCE(a.model,'')
          AND c.rows->0->>'thinking_level'=COALESCE(a.thinking_level,'')
          AND f.candidates->f.row_index->>'runtime_id'=runtime_key::text
          AND r.owner_id::text=f.candidates->f.row_index->>'runtime_owner'
          AND r.provider=f.candidates->f.row_index->>'provider'
          AND c.rows @> jsonb_build_array((f.candidates->f.row_index) - 'runtime_owner' - 'provider')
          AND r.owner_id IS NOT NULL
          AND (r.owner_id=f.owner_id OR r.visibility='public'
               OR (r.visibility='private' AND f.owner_id=ANY(r.shared_with)))
    )
$$;

CREATE OR REPLACE FUNCTION team_fallback_permits(task uuid, agent_key uuid, runtime_key uuid)
RETURNS boolean LANGUAGE sql STABLE AS $$
    SELECT team_fallback_authorized(task, agent_key, runtime_key, true)
$$;
