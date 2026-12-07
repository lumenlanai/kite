ALTER TABLE agent_tasks
  ADD COLUMN launch_client VARCHAR(64) NOT NULL DEFAULT '' AFTER origin,
  ADD COLUMN launch_request_hash CHAR(64) NOT NULL DEFAULT '',
  ADD COLUMN launch_pending BOOLEAN NOT NULL DEFAULT FALSE,
  ADD INDEX idx_agent_tasks_owner_client (owner, launch_client, created_at);

ALTER TABLE sessions ADD COLUMN auto_upgrade_resume_json JSON NULL;
