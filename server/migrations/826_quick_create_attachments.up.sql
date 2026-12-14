-- Both the inbox and task history resolve the same eligible issue or
-- comment attachment. Unattached uploads have no project yet.
CREATE VIEW quick_create_attachment_scope AS
SELECT a.id, a.workspace_id, i.project_id
FROM attachment a
LEFT JOIN comment c ON a.issue_id IS NULL AND c.id = a.comment_id
LEFT JOIN issue i ON i.id = COALESCE(a.issue_id, c.issue_id) AND i.workspace_id = a.workspace_id
WHERE a.chat_session_id IS NULL AND a.chat_message_id IS NULL AND a.task_id IS NULL
  AND (i.id IS NOT NULL OR (a.issue_id IS NULL AND a.comment_id IS NULL));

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
    inputs jsonb;
BEGIN
    task_id := task_key::uuid;
    SELECT (q.context->>'project_id')::uuid, (q.context->>'parent_issue_id')::uuid, q.context
      INTO target, parent, inputs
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
        SELECT 1 FROM (
            SELECT unnest(ARRAY[target, parent_project]) AS id, false AS missing
            UNION ALL
            SELECT value::uuid, false FROM jsonb_array_elements_text(inputs->'attachment_project_ids')
            UNION ALL
            SELECT a.project_id, a.id IS NULL
            FROM jsonb_array_elements_text(inputs->'attachment_ids') f
            LEFT JOIN quick_create_attachment_scope a ON a.id = f.value::uuid AND a.workspace_id = ws
        ) scope
        LEFT JOIN project p ON p.id = scope.id AND p.workspace_id = ws
        WHERE scope.missing OR (scope.id IS NOT NULL AND (
            p.id IS NULL OR p.id = ANY(hidden)
            OR (p.visibility = 'private' AND NOT EXISTS (
                SELECT 1 FROM project_member pm WHERE pm.project_id = p.id AND pm.user_id = recipient
            ))
        ))
    );
EXCEPTION WHEN invalid_text_representation OR invalid_parameter_value THEN
    RETURN false;
END;
$$;
