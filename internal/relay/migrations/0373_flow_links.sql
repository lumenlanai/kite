-- Grants that let agents start a flow, and the columns that tie an operation
-- call to the run that sends it. Older relays show these calls read only.
CREATE TABLE IF NOT EXISTS app_flow_grants (
  id CHAR(29) NOT NULL,
  owner VARCHAR(255) NOT NULL,
  flow_id CHAR(29) NOT NULL,
  flow_version INT NOT NULL,
  base_run_id CHAR(29) NOT NULL,
  pinned MEDIUMTEXT NOT NULL,
  versions VARCHAR(64) NOT NULL,
  last_version VARCHAR(64) NOT NULL DEFAULT '',
  max_runs INT NOT NULL,
  used_runs INT NOT NULL DEFAULT 0,
  cap_minor BIGINT NOT NULL,
  currency CHAR(3) NOT NULL,
  expires_at_ms BIGINT NOT NULL,
  revoked_at_ms BIGINT NULL,
  created_at_ms BIGINT NOT NULL,
  PRIMARY KEY (id),
  KEY ix_app_flow_grant_owner (owner,created_at_ms),
  KEY ix_app_flow_grant_flow (flow_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

-- Appending an enum value must not rebuild the table, so ask for it by name.
ALTER TABLE ops_calls MODIFY COLUMN via ENUM('session','web','external','team_member','internal','app','flow') NOT NULL, ALGORITHM=INSTANT;

ALTER TABLE ops_calls
  ADD COLUMN flow_run_id CHAR(29) NOT NULL DEFAULT '',
  ADD COLUMN flow_epoch BIGINT NOT NULL DEFAULT 0,
  ADD COLUMN flow_sent_at_ms BIGINT NULL,
  ADD COLUMN flow_created JSON NULL,
  ADD COLUMN flow_output JSON NULL,
  ADD INDEX ix_ops_call_flow (flow_run_id);
