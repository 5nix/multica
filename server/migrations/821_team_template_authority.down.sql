DROP TRIGGER IF EXISTS team_template_member_removed ON member;
DROP TRIGGER IF EXISTS team_template_member_changed ON member;
DROP TRIGGER IF EXISTS team_template_runtime_removed ON agent_runtime;
DROP TRIGGER IF EXISTS team_template_runtime_changed ON agent_runtime;
DROP TRIGGER IF EXISTS team_template_skills ON agent_skill;
DROP TRIGGER IF EXISTS team_template_invocation ON agent_invocation_target;
DROP TRIGGER IF EXISTS team_template_candidates ON team_agent_fallback;
DROP TRIGGER IF EXISTS team_template_source_removed ON agent;
DROP FUNCTION IF EXISTS retire_team_template_authority();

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
