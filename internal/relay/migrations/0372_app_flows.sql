-- Release flows and test environments: the flows an app keeps, their versions,
-- and runs with their steps and log. New tables only, so older relays ignore them.
CREATE TABLE IF NOT EXISTS app_flows (
  id CHAR(29) NOT NULL,
  owner VARCHAR(255) NOT NULL,
  app VARCHAR(64) NOT NULL,
  product_id VARCHAR(64) NOT NULL,
  product_name VARCHAR(255) NOT NULL,
  kind VARCHAR(16) NOT NULL,
  name VARCHAR(191) NOT NULL,
  version INT NOT NULL,
  created_at_ms BIGINT NOT NULL,
  updated_at_ms BIGINT NOT NULL,
  PRIMARY KEY (id),
  UNIQUE KEY uq_app_flow_name (owner,app,product_id,kind,name)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS app_flow_versions (
  flow_id CHAR(29) NOT NULL,
  version INT NOT NULL,
  digest CHAR(64) NOT NULL,
  definition MEDIUMTEXT NOT NULL,
  scripts MEDIUMTEXT NULL,
  note VARCHAR(1000) NOT NULL DEFAULT '',
  author TEXT NOT NULL,
  created_at_ms BIGINT NOT NULL,
  PRIMARY KEY (flow_id,version)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS app_flow_runs (
  id CHAR(29) NOT NULL,
  flow_id CHAR(29) NOT NULL,
  version INT NOT NULL,
  owner VARCHAR(255) NOT NULL,
  product_id VARCHAR(64) NOT NULL,
  kind VARCHAR(16) NOT NULL,
  version_label VARCHAR(64) NOT NULL DEFAULT '',
  plan MEDIUMTEXT NOT NULL,
  plan_digest CHAR(64) NOT NULL,
  state VARCHAR(24) NOT NULL,
  code VARCHAR(48) NOT NULL DEFAULT '',
  outcome VARCHAR(24) NOT NULL DEFAULT '',
  rev BIGINT NOT NULL DEFAULT 0,
  lease_owner VARCHAR(64) NOT NULL DEFAULT '',
  lease_until_ms BIGINT NULL,
  lease_epoch BIGINT NOT NULL DEFAULT 0,
  deadline_at_ms BIGINT NULL,
  pause_deadline_at_ms BIGINT NULL,
  release_at_ms BIGINT NULL,
  cap_minor BIGINT NOT NULL DEFAULT 0,
  reserved_minor BIGINT NOT NULL DEFAULT 0,
  currency CHAR(3) NOT NULL DEFAULT '',
  notify_session VARCHAR(255) NOT NULL DEFAULT '',
  decision_id VARCHAR(64) NOT NULL DEFAULT '',
  grant_id CHAR(29) NOT NULL DEFAULT '',
  confirmed_by VARCHAR(255) NOT NULL DEFAULT '',
  request_key VARCHAR(80) NULL,
  created_at_ms BIGINT NOT NULL,
  started_at_ms BIGINT NULL,
  finished_at_ms BIGINT NULL,
  -- One unfinished run per user, product and purpose. A run whose server may
  -- still exist stays in an unfinished state, so it keeps the slot.
  active_key VARCHAR(340) AS (IF(state IN ('succeeded','failed','undone','stopped','rejected','expired','stale'), NULL, CONCAT(owner,'|',product_id,'|',kind))) STORED,
  PRIMARY KEY (id),
  UNIQUE KEY uq_app_flow_run_active (active_key),
  UNIQUE KEY uq_app_flow_run_request (owner,request_key),
  KEY ix_app_flow_run_due (state,lease_until_ms),
  KEY ix_app_flow_run_owner (owner,created_at_ms),
  KEY ix_app_flow_run_flow (flow_id,created_at_ms)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS app_flow_run_steps (
  run_id CHAR(29) NOT NULL,
  step_group VARCHAR(8) NOT NULL,
  step_id VARCHAR(64) NOT NULL,
  state VARCHAR(16) NOT NULL,
  code VARCHAR(48) NOT NULL DEFAULT '',
  attempt INT NOT NULL DEFAULT 0,
  call_id CHAR(29) NOT NULL DEFAULT '',
  job_id VARCHAR(40) NOT NULL DEFAULT '',
  next_check_at_ms BIGINT NULL,
  output JSON NULL,
  created JSON NULL,
  started_at_ms BIGINT NULL,
  finished_at_ms BIGINT NULL,
  PRIMARY KEY (run_id,step_group,step_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS app_flow_run_events (
  run_id CHAR(29) NOT NULL,
  seq BIGINT NOT NULL,
  at_ms BIGINT NOT NULL,
  step_id VARCHAR(64) NOT NULL DEFAULT '',
  level VARCHAR(8) NOT NULL,
  text TEXT NOT NULL,
  PRIMARY KEY (run_id,seq)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;
