DO $$
BEGIN
    IF to_regclass('team_personal_watch') IS NOT NULL THEN
        LOCK TABLE team_personal_watch IN ACCESS EXCLUSIVE MODE;
        IF EXISTS (SELECT 1 FROM team_personal_watch WHERE kind = 'controller') THEN
            RAISE EXCEPTION 'Drain personal controllers before rollback';
        END IF;
    END IF;
END $$;
DROP TRIGGER IF EXISTS team_personal_invocation_removed ON agent_invocation_target;
DROP TRIGGER IF EXISTS team_personal_channel_bound ON channel_chat_session_binding;
DROP TRIGGER IF EXISTS team_personal_candidates_changed ON team_agent_fallback;
DROP TRIGGER IF EXISTS team_personal_project_member_removed ON project_member;
DROP TRIGGER IF EXISTS team_personal_member_removed ON member;
DROP TRIGGER IF EXISTS team_personal_member_changed ON member;
DROP TRIGGER IF EXISTS team_personal_agent_runtime_removed ON agent_runtime;
DROP TRIGGER IF EXISTS team_personal_agent_runtime_changed ON agent_runtime;
DROP TRIGGER IF EXISTS team_personal_agent_removed ON agent;
DROP TRIGGER IF EXISTS team_personal_agent_changed ON agent;
DROP TRIGGER IF EXISTS team_personal_chat_session_removed ON chat_session;
DROP TRIGGER IF EXISTS team_personal_chat_session_changed ON chat_session;
DROP TRIGGER IF EXISTS team_personal_project_removed ON project;
DROP TRIGGER IF EXISTS team_personal_project_changed ON project;
DROP FUNCTION IF EXISTS invalidate_team_personal_watch();
DROP TABLE IF EXISTS team_personal_watch;
