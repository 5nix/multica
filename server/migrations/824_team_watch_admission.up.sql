-- Deleting a watch cannot conflict with the first grant if no row exists yet.
-- Serialize that gap only. Native changes share the lock with one another.
-- Admission is one short standalone statement and never waits for a writer.
-- Bound lock use for bulk workspace cleanup. A stripe collision can only
-- make a new admission retry. It never changes which watches are retired.
CREATE FUNCTION fence_team_watch_admission() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF NOT pg_try_advisory_xact_lock(hashtext('team-watch'), hashtext(NEW.resource_id::text) & 2047) THEN
        RAISE EXCEPTION 'authority is changing' USING ERRCODE = '55P03';
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER team_watch_admission BEFORE INSERT ON team_personal_watch
FOR EACH ROW EXECUTE FUNCTION fence_team_watch_admission();

CREATE OR REPLACE FUNCTION invalidate_team_personal_watch() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    resource uuid;
    source text := TG_TABLE_NAME;
    subject uuid;
    ws uuid;
BEGIN
    IF TG_TABLE_NAME = 'member' THEN
        ws := OLD.workspace_id;
        resource := OLD.user_id;
    ELSIF TG_TABLE_NAME = 'project_member' THEN
        ws := OLD.workspace_id;
        resource := OLD.project_id;
        source := 'project';
        subject := OLD.user_id;
    ELSIF TG_TABLE_NAME = 'agent_invocation_target' THEN
        resource := OLD.agent_id;
        source := 'agent';
        SELECT workspace_id INTO ws FROM agent WHERE id = resource;
    ELSIF TG_TABLE_NAME = 'channel_chat_session_binding' THEN
        resource := NEW.chat_session_id;
        source := 'chat_session';
        SELECT workspace_id INTO ws FROM chat_session WHERE id = resource;
    ELSIF TG_TABLE_NAME = 'team_agent_fallback' THEN
        ws := OLD.workspace_id;
        resource := OLD.agent_id;
        source := 'agent';
    ELSE
        ws := OLD.workspace_id;
        resource := OLD.id;
    END IF;
    IF ws IS NULL OR resource IS NULL THEN
        RETURN NULL;
    END IF;
    PERFORM pg_advisory_xact_lock_shared(hashtext('team-watch'), hashtext(resource::text) & 2047);
    DELETE FROM team_personal_watch w
     WHERE w.workspace_id = ws AND w.resource_id = resource AND w.kind = source
       AND (subject IS NULL OR w.subject_id = subject);
    RETURN NULL;
END;
$$;
