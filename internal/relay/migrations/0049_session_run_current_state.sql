-- Authoritative current-session state for operations reporting. This remains
-- metadata-only: it records whether the latest run is active, suspended,
-- or no longer current.
ALTER TABLE session_runs
  ADD COLUMN state VARCHAR(16) NOT NULL DEFAULT 'ended' AFTER start_reason;

UPDATE session_runs
SET state = 'active'
WHERE ended_at IS NULL;

-- Recover suspended projections during rollout by correlating only lifecycle
-- metadata. sessions.running=0 with no ended_at is the durable suspended shape;
-- the latest run for that session becomes its single current marker.
UPDATE session_runs AS current_run
JOIN sessions AS current_session
  ON current_session.id = current_run.session_id
LEFT JOIN session_runs AS newer_run
  ON newer_run.session_id = current_run.session_id
 AND (
      newer_run.started_at > current_run.started_at
      OR (newer_run.started_at = current_run.started_at AND newer_run.run_id > current_run.run_id)
 )
SET current_run.state = 'suspended'
WHERE current_session.running = 0
  AND current_session.ended_at IS NULL
  AND current_run.ended_at IS NOT NULL
  AND newer_run.run_id IS NULL;

CREATE INDEX idx_session_runs_state_time ON session_runs (state, started_at);
