-- Workflow records use the task lock and write-key journal. Bounded telemetry
-- aggregates use only their own row locks and a separate capacity record.
CREATE TABLE IF NOT EXISTS agent_task_work_records (
  owner VARCHAR(160) NOT NULL,
  task_id VARCHAR(64) NOT NULL,
  kind VARCHAR(32) NOT NULL,
  id VARCHAR(64) NOT NULL,
  version INT NOT NULL,
  data_json JSON NOT NULL,
  created_at DATETIME(6) NOT NULL,
  updated_at DATETIME(6) NOT NULL,
  PRIMARY KEY (task_id, kind, id),
  KEY idx_action_work_owner (owner, task_id, kind)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;

-- Immutable association for a user decision about one intake.
ALTER TABLE agent_decisions ADD COLUMN intake_id VARCHAR(64) NOT NULL DEFAULT '';
