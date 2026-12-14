DO $$
BEGIN
    LOCK TABLE autopilot_run IN ACCESS EXCLUSIVE MODE;
    IF EXISTS (SELECT 1 FROM autopilot_run WHERE issue_cancellation IS NOT NULL
               AND status IN ('issue_created', 'running')) THEN
        RAISE EXCEPTION 'Drain pending automation cancellations before rollback';
    END IF;
END $$;
DROP TRIGGER IF EXISTS record_autopilot_issue_cancellation ON issue;
DROP FUNCTION IF EXISTS record_autopilot_issue_cancellation();
ALTER TABLE autopilot_run DROP COLUMN IF EXISTS issue_cancellation;
