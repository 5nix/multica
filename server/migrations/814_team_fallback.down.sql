DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM agent_task_queue WHERE context ? 'team_fallback'
               AND status IN ('queued','deferred','dispatched','running','waiting_local_directory')) THEN
        RAISE EXCEPTION 'Drain outstanding routed tasks before rollback';
    END IF;
END $$;
DROP FUNCTION IF EXISTS team_fallback_permits(uuid,uuid,uuid);
DROP FUNCTION IF EXISTS team_fallback_authorized(uuid,uuid,uuid,boolean);
DROP TABLE IF EXISTS team_task_fallback;
DROP TABLE IF EXISTS team_agent_fallback;
