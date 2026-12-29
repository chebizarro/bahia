-- A run can have more than one result: a failed attempt followed by the
-- dispatcher's retry publishes two results for the same run. The canonical
-- store and GetLatestResultByRunEventID already take the latest; the unique
-- constraint from 000013 made the index reject every result after the first
-- (SQLSTATE 23505).
ALTER TABLE hiveci_workflow_results
  DROP CONSTRAINT IF EXISTS hiveci_workflow_results_run_event_id_key;
CREATE INDEX IF NOT EXISTS idx_hiveci_workflow_results_run
  ON hiveci_workflow_results(run_event_id, event_created_at DESC);
