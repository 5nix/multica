-- Only a trusted controller creates watches. A watch is a continuity check,
-- never a grant. Changes invalidate the old value in the same transaction
-- even when the caller restores the original settings before the next read.
CREATE TABLE team_personal_watch (
    workspace_id uuid NOT NULL,
    resource_id uuid NOT NULL,
    kind text NOT NULL,
    subject_id uuid NOT NULL,
    stamp uuid NOT NULL DEFAULT gen_random_uuid(),
    PRIMARY KEY (workspace_id, resource_id, kind, subject_id)
);

CREATE FUNCTION invalidate_team_personal_watch() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF TG_TABLE_NAME = 'member' THEN
        DELETE FROM team_personal_watch WHERE workspace_id = OLD.workspace_id
          AND resource_id = OLD.user_id AND kind = 'member';
    ELSIF TG_TABLE_NAME = 'project_member' THEN
        DELETE FROM team_personal_watch WHERE workspace_id = OLD.workspace_id
          AND resource_id = OLD.project_id AND kind = 'project' AND subject_id = OLD.user_id;
    ELSIF TG_TABLE_NAME = 'agent_invocation_target' THEN
        DELETE FROM team_personal_watch w USING agent a WHERE a.id = OLD.agent_id
          AND w.workspace_id = a.workspace_id AND w.resource_id = a.id AND w.kind = 'agent';
    ELSIF TG_TABLE_NAME = 'channel_chat_session_binding' THEN
        DELETE FROM team_personal_watch w USING chat_session c WHERE c.id = NEW.chat_session_id
          AND w.workspace_id = c.workspace_id AND w.resource_id = c.id AND w.kind = 'chat_session';
    ELSIF TG_TABLE_NAME = 'team_agent_fallback' THEN
        DELETE FROM team_personal_watch WHERE workspace_id = OLD.workspace_id
          AND resource_id = OLD.agent_id AND kind = 'agent';
    ELSE
        DELETE FROM team_personal_watch WHERE workspace_id = OLD.workspace_id
          AND resource_id = OLD.id AND kind = TG_TABLE_NAME;
    END IF;
    RETURN NULL;
END;
$$;

CREATE TRIGGER team_personal_invocation_removed AFTER DELETE OR UPDATE ON agent_invocation_target
FOR EACH ROW EXECUTE FUNCTION invalidate_team_personal_watch();
CREATE TRIGGER team_personal_channel_bound AFTER INSERT OR UPDATE OF chat_session_id ON channel_chat_session_binding
FOR EACH ROW EXECUTE FUNCTION invalidate_team_personal_watch();
CREATE TRIGGER team_personal_candidates_changed AFTER DELETE OR UPDATE ON team_agent_fallback
FOR EACH ROW EXECUTE FUNCTION invalidate_team_personal_watch();
CREATE TRIGGER team_personal_project_member_removed AFTER DELETE OR UPDATE OF workspace_id,project_id,user_id ON project_member
FOR EACH ROW EXECUTE FUNCTION invalidate_team_personal_watch();

CREATE TRIGGER team_personal_member_removed AFTER DELETE ON member
FOR EACH ROW EXECUTE FUNCTION invalidate_team_personal_watch();
CREATE TRIGGER team_personal_member_changed AFTER UPDATE OF workspace_id, user_id, role ON member
FOR EACH ROW WHEN ((OLD.workspace_id, OLD.user_id, OLD.role)
  IS DISTINCT FROM (NEW.workspace_id, NEW.user_id, NEW.role))
EXECUTE FUNCTION invalidate_team_personal_watch();

CREATE TRIGGER team_personal_agent_runtime_removed AFTER DELETE ON agent_runtime
FOR EACH ROW EXECUTE FUNCTION invalidate_team_personal_watch();
CREATE TRIGGER team_personal_agent_runtime_changed AFTER UPDATE OF workspace_id, owner_id, visibility, shared_with, daemon_id, provider, profile_id, status ON agent_runtime
FOR EACH ROW WHEN ((OLD.workspace_id, OLD.owner_id, OLD.visibility, OLD.shared_with, OLD.daemon_id, OLD.provider, OLD.profile_id, OLD.status)
  IS DISTINCT FROM (NEW.workspace_id, NEW.owner_id, NEW.visibility, NEW.shared_with, NEW.daemon_id, NEW.provider, NEW.profile_id, NEW.status))
EXECUTE FUNCTION invalidate_team_personal_watch();

CREATE TRIGGER team_personal_agent_removed AFTER DELETE ON agent
FOR EACH ROW EXECUTE FUNCTION invalidate_team_personal_watch();
CREATE TRIGGER team_personal_agent_changed AFTER UPDATE OF workspace_id, owner_id, runtime_id, archived_at, permission_mode ON agent
FOR EACH ROW WHEN ((OLD.workspace_id, OLD.owner_id, OLD.runtime_id, OLD.archived_at, OLD.permission_mode)
  IS DISTINCT FROM (NEW.workspace_id, NEW.owner_id, NEW.runtime_id, NEW.archived_at, NEW.permission_mode))
EXECUTE FUNCTION invalidate_team_personal_watch();

CREATE TRIGGER team_personal_chat_session_removed AFTER DELETE ON chat_session
FOR EACH ROW EXECUTE FUNCTION invalidate_team_personal_watch();
CREATE TRIGGER team_personal_chat_session_changed AFTER UPDATE OF workspace_id, agent_id, creator_id, status, project_id, is_agent_intro ON chat_session
FOR EACH ROW WHEN ((OLD.workspace_id, OLD.agent_id, OLD.creator_id, OLD.status, OLD.project_id, OLD.is_agent_intro)
  IS DISTINCT FROM (NEW.workspace_id, NEW.agent_id, NEW.creator_id, NEW.status, NEW.project_id, NEW.is_agent_intro))
EXECUTE FUNCTION invalidate_team_personal_watch();

CREATE TRIGGER team_personal_project_removed AFTER DELETE ON project
FOR EACH ROW EXECUTE FUNCTION invalidate_team_personal_watch();
CREATE TRIGGER team_personal_project_changed AFTER UPDATE OF workspace_id, visibility ON project
FOR EACH ROW WHEN ((OLD.workspace_id, OLD.visibility)
  IS DISTINCT FROM (NEW.workspace_id, NEW.visibility))
EXECUTE FUNCTION invalidate_team_personal_watch();
