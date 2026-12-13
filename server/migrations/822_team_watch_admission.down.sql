DROP TRIGGER IF EXISTS team_watch_admission ON team_personal_watch;
DROP FUNCTION IF EXISTS fence_team_watch_admission();

CREATE OR REPLACE FUNCTION invalidate_team_personal_watch() RETURNS trigger LANGUAGE plpgsql AS $$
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
