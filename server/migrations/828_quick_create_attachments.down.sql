-- A failed or unconfirmed quick create has no issue to carry its access
-- scope. Resolve the original request, including its optional parent. A
-- replica must also honor the primary's hidden set after a revocation.
CREATE OR REPLACE FUNCTION quick_create_inbox_visible(ws uuid, recipient uuid, task_key text, hidden uuid[])
RETURNS boolean LANGUAGE plpgsql STABLE AS $$
DECLARE
    task_id uuid;
    target uuid;
    parent uuid;
    parent_project uuid;
BEGIN
    task_id := task_key::uuid;
    SELECT (q.context->>'project_id')::uuid, (q.context->>'parent_issue_id')::uuid
      INTO target, parent
      FROM agent_task_queue q
      JOIN agent a ON a.id = q.agent_id AND a.workspace_id = ws
      JOIN member m ON m.workspace_id = a.workspace_id AND m.user_id = recipient
                   AND m.role IN ('owner', 'admin', 'member')
     WHERE q.id = task_id AND q.context->>'workspace_id' = ws::text
       AND q.context->>'type' = 'quick_create'
       AND q.context->>'requester_id' = recipient::text;
    IF NOT FOUND THEN
        RETURN false;
    END IF;
    IF parent IS NOT NULL THEN
        SELECT i.project_id INTO parent_project FROM issue i WHERE i.id = parent AND i.workspace_id = ws;
        IF NOT FOUND THEN
            RETURN false;
        END IF;
    END IF;
    RETURN NOT EXISTS (
        SELECT 1 FROM unnest(ARRAY[target, parent_project]) AS scope(id)
        LEFT JOIN project p ON p.id = scope.id AND p.workspace_id = ws
        WHERE scope.id IS NOT NULL AND (
            p.id IS NULL OR p.id = ANY(hidden)
            OR (p.visibility = 'private' AND NOT EXISTS (
                SELECT 1 FROM project_member pm WHERE pm.project_id = p.id AND pm.user_id = recipient
            ))
        )
    );
EXCEPTION WHEN invalid_text_representation THEN
    RETURN false;
END;
$$;

DROP VIEW IF EXISTS quick_create_attachment_scope;
