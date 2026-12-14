-- Preserve the first cancellation while the run is active. A task that
-- already finished wins over a subsequent issue cancellation. The service
-- resolves the dispatch chain, including retries and transfers, so a mention
-- or an earlier failed attempt cannot decide the run here.
ALTER TABLE autopilot_run ADD COLUMN issue_cancellation jsonb;

CREATE FUNCTION record_autopilot_issue_cancellation() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF NEW.status <> 'cancelled' AND NOT EXISTS (
        SELECT 1 FROM issue_status
        WHERE workspace_id = NEW.workspace_id AND key = NEW.status
          AND category = 'closed' AND NOT is_system
    ) THEN
        RETURN NEW;
    END IF;

    UPDATE autopilot_run ar
    SET issue_cancellation = jsonb_build_object(
        'status', NEW.status,
        'finished', ARRAY(
            SELECT id FROM agent_task_queue
            WHERE issue_id = NEW.id
              AND status IN ('completed', 'failed')
        )
    )
    FROM autopilot a
    WHERE ar.issue_id = NEW.id AND ar.autopilot_id = a.id
      AND a.id = NEW.origin_id AND a.workspace_id = NEW.workspace_id
      AND ar.status IN ('issue_created', 'running')
      AND ar.issue_cancellation IS NULL;
    RETURN NEW;
END $$;

CREATE TRIGGER record_autopilot_issue_cancellation
AFTER UPDATE OF status ON issue
FOR EACH ROW WHEN (NEW.origin_type = 'autopilot' AND OLD.status IS DISTINCT FROM NEW.status)
EXECUTE FUNCTION record_autopilot_issue_cancellation();

-- Older servers did not record cancellation order. Preserve the recovery
-- rule for attempts already terminal at upgrade. An attempt still in flight
-- cannot override a cancellation visible at upgrade.
UPDATE autopilot_run ar
SET issue_cancellation = jsonb_build_object(
    'status', i.status,
    'finished', ARRAY(
        SELECT t.id FROM agent_task_queue t
        WHERE t.issue_id = i.id AND t.status IN ('completed', 'failed')
    )
)
FROM issue i JOIN autopilot a ON a.id = i.origin_id AND a.workspace_id = i.workspace_id
WHERE ar.issue_id = i.id AND ar.autopilot_id = a.id AND i.origin_type = 'autopilot'
  AND ar.status IN ('issue_created', 'running')
  AND (i.status = 'cancelled' OR EXISTS (
      SELECT 1 FROM issue_status st
      WHERE st.workspace_id = i.workspace_id AND st.key = i.status
        AND st.category = 'closed' AND NOT st.is_system
  ));
