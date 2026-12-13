-- A status refresh changes updated_at on every claim. Only edits to the
-- execution source should invalidate an approval, even if later undone.
CREATE OR REPLACE FUNCTION invalidate_team_template_review()
RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    UPDATE team_template_review
    SET version = version + 1, fingerprint = ''
    WHERE workspace_id = OLD.workspace_id AND agent_id = OLD.id AND fingerprint <> '';
    RETURN NULL;
END;
$$;

DROP TRIGGER IF EXISTS team_template_source_changed ON agent;
CREATE TRIGGER team_template_source_changed
AFTER UPDATE OF workspace_id, owner_id, instructions, permission_mode, archived_at,
    runtime_mode, runtime_id, runtime_config, max_concurrent_tasks, model,
    thinking_level, service_tier, custom_env, custom_env_sealed, custom_args,
    custom_args_sealed, mcp_config, mcp_config_sealed, composio_toolkit_allowlist,
    disabled_runtime_skills
ON agent FOR EACH ROW
WHEN ((to_jsonb(OLD) - ARRAY['updated_at','status']) IS DISTINCT FROM
      (to_jsonb(NEW) - ARRAY['updated_at','status']))
EXECUTE FUNCTION invalidate_team_template_review();
