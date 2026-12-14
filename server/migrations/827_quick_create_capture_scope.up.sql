-- Frozen copies belong to their source-context lifecycle. Older tasks
-- may have mistaken a pending copy for an unattached upload.
CREATE OR REPLACE VIEW quick_create_attachment_scope AS
SELECT a.id, a.workspace_id, i.project_id
FROM attachment a
LEFT JOIN comment c ON a.issue_id IS NULL AND c.id = a.comment_id
LEFT JOIN issue i ON i.id = COALESCE(a.issue_id, c.issue_id) AND i.workspace_id = a.workspace_id
WHERE a.source_context_id IS NULL
  AND a.chat_session_id IS NULL AND a.chat_message_id IS NULL AND a.task_id IS NULL
  AND (i.id IS NOT NULL OR (a.issue_id IS NULL AND a.comment_id IS NULL));
