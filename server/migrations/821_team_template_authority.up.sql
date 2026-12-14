-- Role, runtime and skill changes can bypass the agent update path. Retire
-- the previous decision in the same transaction, even on older applications.
CREATE OR REPLACE FUNCTION retire_team_template_authority()
RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    previous_agent uuid;
    next_agent uuid;
BEGIN
    IF TG_TABLE_NAME = 'member' THEN
        UPDATE team_template_review AS r
        SET version = r.version + 1, fingerprint = ''
        FROM agent AS a
        WHERE r.workspace_id = OLD.workspace_id AND a.workspace_id = r.workspace_id
          AND r.agent_id = a.id AND r.fingerprint <> ''
          AND (r.reviewed_by = OLD.user_id OR a.owner_id = OLD.user_id);
    ELSIF TG_TABLE_NAME = 'agent_runtime' THEN
        UPDATE team_template_review AS r
        SET version = r.version + 1, fingerprint = ''
        FROM agent AS a
        WHERE r.workspace_id = OLD.workspace_id AND a.workspace_id = r.workspace_id
          AND r.agent_id = a.id AND r.fingerprint <> ''
          AND (a.runtime_id = OLD.id OR EXISTS (
            SELECT 1 FROM team_agent_fallback AS f
            WHERE f.workspace_id = r.workspace_id AND f.agent_id = r.agent_id
              AND f.rows @> jsonb_build_array(jsonb_build_object('runtime_id', OLD.id))
          ));
    ELSIF TG_TABLE_NAME = 'agent' THEN
        DELETE FROM team_template_review
        WHERE workspace_id = OLD.workspace_id AND agent_id = OLD.id;
    ELSE
        IF TG_OP <> 'INSERT' THEN previous_agent := OLD.agent_id; END IF;
        IF TG_OP <> 'DELETE' THEN next_agent := NEW.agent_id; END IF;
        UPDATE team_template_review AS r
        SET version = r.version + 1, fingerprint = ''
        FROM agent AS a
        WHERE a.id IN (previous_agent, next_agent) AND r.workspace_id = a.workspace_id
          AND r.agent_id = a.id AND r.fingerprint <> '';
    END IF;
    RETURN NULL;
END;
$$;

CREATE TRIGGER team_template_member_removed AFTER DELETE ON member
FOR EACH ROW EXECUTE FUNCTION retire_team_template_authority();
CREATE TRIGGER team_template_member_changed AFTER UPDATE OF role, user_id, workspace_id ON member
FOR EACH ROW WHEN ((OLD.role, OLD.user_id, OLD.workspace_id) IS DISTINCT FROM
                   (NEW.role, NEW.user_id, NEW.workspace_id))
EXECUTE FUNCTION retire_team_template_authority();

CREATE TRIGGER team_template_runtime_removed AFTER DELETE ON agent_runtime
FOR EACH ROW EXECUTE FUNCTION retire_team_template_authority();
CREATE TRIGGER team_template_runtime_changed
AFTER UPDATE OF visibility, shared_with, workspace_id, owner_id, daemon_id, profile_id, provider ON agent_runtime
FOR EACH ROW WHEN ((OLD.visibility, OLD.shared_with, OLD.workspace_id, OLD.owner_id, OLD.daemon_id, OLD.profile_id, OLD.provider)
  IS DISTINCT FROM (NEW.visibility, NEW.shared_with, NEW.workspace_id, NEW.owner_id, NEW.daemon_id, NEW.profile_id, NEW.provider))
EXECUTE FUNCTION retire_team_template_authority();

CREATE TRIGGER team_template_skills AFTER INSERT OR UPDATE OR DELETE ON agent_skill
FOR EACH ROW EXECUTE FUNCTION retire_team_template_authority();
CREATE TRIGGER team_template_invocation AFTER INSERT OR UPDATE OR DELETE ON agent_invocation_target
FOR EACH ROW EXECUTE FUNCTION retire_team_template_authority();
CREATE TRIGGER team_template_candidates AFTER INSERT OR UPDATE OR DELETE ON team_agent_fallback
FOR EACH ROW EXECUTE FUNCTION retire_team_template_authority();
CREATE TRIGGER team_template_source_removed AFTER DELETE ON agent
FOR EACH ROW EXECUTE FUNCTION retire_team_template_authority();

-- Native partial updates list all columns even when only the name changed.
DROP TRIGGER IF EXISTS team_template_source_changed ON agent;
CREATE TRIGGER team_template_source_changed
AFTER UPDATE OF workspace_id, owner_id, instructions, permission_mode, archived_at,
    runtime_mode, runtime_id, runtime_config, max_concurrent_tasks, model,
    thinking_level, service_tier, custom_env, custom_env_sealed, custom_args,
    custom_args_sealed, mcp_config, mcp_config_sealed, composio_toolkit_allowlist,
    disabled_runtime_skills
ON agent FOR EACH ROW
WHEN ((OLD.workspace_id, OLD.owner_id, OLD.instructions, OLD.permission_mode, OLD.archived_at,
       OLD.runtime_mode, OLD.runtime_id, OLD.runtime_config, OLD.max_concurrent_tasks, OLD.model,
       OLD.thinking_level, OLD.service_tier, OLD.custom_env, OLD.custom_env_sealed, OLD.custom_args,
       OLD.custom_args_sealed, OLD.mcp_config, OLD.mcp_config_sealed, OLD.composio_toolkit_allowlist,
       OLD.disabled_runtime_skills)
 IS DISTINCT FROM
      (NEW.workspace_id, NEW.owner_id, NEW.instructions, NEW.permission_mode, NEW.archived_at,
       NEW.runtime_mode, NEW.runtime_id, NEW.runtime_config, NEW.max_concurrent_tasks, NEW.model,
       NEW.thinking_level, NEW.service_tier, NEW.custom_env, NEW.custom_env_sealed, NEW.custom_args,
       NEW.custom_args_sealed, NEW.mcp_config, NEW.mcp_config_sealed, NEW.composio_toolkit_allowlist,
       NEW.disabled_runtime_skills))
EXECUTE FUNCTION invalidate_team_template_review();
