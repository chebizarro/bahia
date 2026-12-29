DROP INDEX IF EXISTS idx_hiveci_workflow_results_run;
-- The unique constraint is not restored: rows with a shared run_event_id may exist.
